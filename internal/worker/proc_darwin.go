// SPDX-License-Identifier: Apache-2.0
//go:build darwin

package worker

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// SleepAssertion holds a scoped macOS /usr/bin/caffeinate -i -s -w <pid> process
// that prevents idle/system sleep strictly for the lifetime of an active render lease.
type SleepAssertion struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	stopped bool
}

// StartSleepAssertion launches `/usr/bin/caffeinate -i -s -w <targetPID>`.
// Because `-w <pid>` binds the assertion to targetPID, macOS automatically releases
// the assertion even if RayFlock crashes unexpectedly.
func StartSleepAssertion(targetPID int) (*SleepAssertion, error) {
	if targetPID <= 0 {
		return &SleepAssertion{stopped: true}, nil
	}
	const caffeinateBin = "/usr/bin/caffeinate"
	if _, err := os.Stat(caffeinateBin); err != nil {
		return &SleepAssertion{stopped: true}, nil
	}
	cmd := exec.Command(caffeinateBin, "-i", "-s", "-w", strconv.Itoa(targetPID))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &SleepAssertion{cmd: cmd}, nil
}

// Stop releases the sleep assertion and reaps the caffeinate helper process.
func (s *SleepAssertion) Stop() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.stopped || s.cmd == nil {
		s.stopped = true
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	cmd := s.cmd
	s.cmd = nil
	s.mu.Unlock()

	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
	return nil
}

func startUnixPlatformHelpers(pid int, opts ProcessSupervisionOpts) (func() error, error) {
	if !opts.PreventSleep {
		return nil, nil
	}
	assertion, err := StartSleepAssertion(pid)
	if err != nil {
		// Non-fatal: do not fail render execution if caffeinate cannot spawn.
		return nil, nil
	}
	return assertion.Stop, nil
}

// DetectHostSystemInfo gathers macOS Apple Silicon / Intel memory, UMA budget,
// session type, idle time, and battery state without CGO.
func DetectHostSystemInfo(ctx context.Context, userReserveMB int64) HostSystemInfo {
	host, _ := os.Hostname()
	totalBytes := readDarwinTotalRAMBytes()
	totalRAMMB := totalBytes / (1024 * 1024)
	unified := runtime.GOARCH == "arm64"
	if !unified {
		if brand, err := unix.Sysctl("machdep.cpu.brand_string"); err == nil && strings.Contains(strings.ToLower(brand), "apple") {
			unified = true
		}
	}

	sessionType := "interactive"
	if os.Getenv("XPC_SERVICE_NAME") != "" && os.Getenv("XPC_SERVICE_NAME") != "0" {
		sessionType = "aqua_launchagent"
	}

	budget := conservativeUMABudgetMB(totalRAMMB, userReserveMB)
	return HostSystemInfo{
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		Hostname:          host,
		SessionType:       sessionType,
		UnifiedMemory:     unified,
		SystemRAMMB:       totalRAMMB,
		AdmissionBudgetMB: budget,
		UMAPressure:       ReadUMAPressure(ctx),
		IdleSeconds:       ReadUserIdleSeconds(ctx),
		OnBattery:         IsOnBattery(ctx),
		CPUCores:          runtime.NumCPU(),
	}
}

func readDarwinTotalRAMBytes() int64 {
	if v, err := unix.SysctlUint64("hw.memsize"); err == nil && v > 0 {
		return int64(v)
	}
	return 0
}

// ReadUMAPressure queries macOS kern.memorystatus_vm_pressure_level and falls back
// to vm_stat to provide the Apple Silicon UMA memory pressure circuit breaker.
func ReadUMAPressure(ctx context.Context) UMAPressure {
	if lvl, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil && lvl > 0 {
		return parseDarwinMemoryPressure(strconv.FormatUint(uint64(lvl), 10), "", readDarwinTotalRAMBytes())
	}

	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/usr/bin/vm_stat").Output()
	if err != nil {
		return UMAPressureNormal
	}
	return parseDarwinMemoryPressure("", string(out), readDarwinTotalRAMBytes())
}

// ReadUserIdleSeconds reads macOS HIDIdleTime via ioreg (nanoseconds -> seconds).
func ReadUserIdleSeconds(ctx context.Context) int {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/usr/sbin/ioreg", "-c", "IOHIDSystem").Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "HIDIdleTime") {
			parts := strings.Split(line, "=")
			if len(parts) == 2 {
				valStr := strings.TrimSpace(parts[1])
				if ns, err := strconv.ParseInt(valStr, 10, 64); err == nil && ns >= 0 {
					return int(ns / 1_000_000_000)
				}
			}
		}
	}
	return 0
}

// IsOnBattery inspects macOS power source state via pmset.
func IsOnBattery(ctx context.Context) bool {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/usr/bin/pmset", "-g", "batt").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "Battery Power")
}
