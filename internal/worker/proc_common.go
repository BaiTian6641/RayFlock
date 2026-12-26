// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// UMAPressure represents host unified memory pressure levels.
type UMAPressure string

const (
	UMAPressureNormal   UMAPressure = "normal"
	UMAPressureWarn     UMAPressure = "warn"
	UMAPressureCritical UMAPressure = "critical"
)

const (
	defaultGraceTimeout = 3 * time.Second
	// LinuxVulkanDisableSWDrivers prevents Mesa software Vulkan drivers from silently claiming GPU readiness.
	LinuxVulkanDisableSWDrivers = "*lavapipe*,*lvp*,*swrast*"
)

// HostSystemInfo captures cross-OS host session, memory, device, and idle state.
type HostSystemInfo struct {
	OS                string
	Arch              string
	Hostname          string
	SessionType       string
	SessionID         uint32
	IsSession0        bool
	UnifiedMemory     bool
	SystemRAMMB       int64
	AdmissionBudgetMB int64
	UMAPressure       UMAPressure
	IdleSeconds       int
	OnBattery         bool
	HasNvidiaDev      bool
	HasDRIRender      bool
	CPUCores          int
}

// ErrImmediateYield cancels a running render without the normal shutdown grace period.
var ErrImmediateYield = errors.New("owner requested immediate yield")

// ProcessSupervisionOpts configures OS-level supervision for a child subprocess.
type ProcessSupervisionOpts struct {
	GraceTimeout   time.Duration
	DisableEcoQoS  bool
	PreventSleep   bool
	ScrubPythonEnv bool
	ExtraEnv       map[string]string
}

// SupervisedProcess wraps an *exec.Cmd with cross-OS process-group / Job Object
// termination and scoped platform assertions (e.g. macOS caffeinate, Win11 EcoQoS disable).
type SupervisedProcess struct {
	Cmd *exec.Cmd

	mu         sync.Mutex
	pid        int
	terminated bool
	reaped     bool
	cleanupFn  func() error
	killFn     func(grace time.Duration) error
	waitOnce   sync.Once
	waitErr    error
	done       chan struct{}
}

// StartSupervisedCommand starts cmd with OS-specific isolation and supervision:
// - Unix: Setpgid=true, SIGTERM -> grace -> SIGKILL to -pgid; Linux DISPLAY/Vulkan scrub; macOS caffeinate.
// - Windows: Win32 Job Object (KILL_ON_JOB_CLOSE) + Win11 EcoQoS disable.
func StartSupervisedCommand(ctx context.Context, cmd *exec.Cmd, opts ProcessSupervisionOpts) (*SupervisedProcess, error) {
	if opts.GraceTimeout <= 0 {
		opts.GraceTimeout = defaultGraceTimeout
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	baseEnv := cmd.Env
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	if opts.ScrubPythonEnv {
		cmd.Env = ScrubChildEnv(baseEnv, opts.ExtraEnv)
	} else if len(opts.ExtraEnv) > 0 {
		cmd.Env = mergeEnv(baseEnv, opts.ExtraEnv)
	}

	configureCmdPlatform(cmd, opts)

	// OptiX warmup or an EXR merge may have outlived the original grant.
	// Abort on revocation: both argv and the serialized scene spec opt in.
	if ctx != nil && slices.Contains(cmd.Args, "--enable-autoexec") {
		if verify := launchOptionsFrom(ctx).verifyAutoexec; verify != nil && !verify() {
			return nil, errors.New("autoexec grant revoked before Blender launch")
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	sp := &SupervisedProcess{
		Cmd:  cmd,
		pid:  cmd.Process.Pid,
		done: make(chan struct{}),
	}

	cleanupFn, killFn, err := afterStartPlatform(sp, opts)
	if err != nil {
		// Best-effort cleanup if post-start supervision fails.
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		close(sp.done)
		return nil, fmt.Errorf("platform process supervision failed: %w", err)
	}
	sp.cleanupFn = cleanupFn
	sp.killFn = killFn

	// Watch context cancellation to trigger graceful -> hard process-tree termination.
	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				if errors.Is(context.Cause(ctx), ErrImmediateYield) {
					_ = sp.KillNow()
				} else {
					_ = sp.Terminate(opts.GraceTimeout)
				}
			case <-sp.done:
			}
		}()
	}

	return sp, nil
}

// PID returns the OS process ID of the supervised child process.
func (p *SupervisedProcess) PID() int {
	if p == nil {
		return 0
	}
	return p.pid
}

// Wait waits for the supervised process to exit and cleans up platform handles.
// Callers using StdoutPipe/StderrPipe MUST finish reading those pipes before calling Wait.
func (p *SupervisedProcess) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.Cmd.Wait()
		p.mu.Lock()
		p.reaped = true
		wasTerminated := p.terminated
		killFn := p.killFn
		cleanup := p.cleanupFn
		p.cleanupFn = nil
		p.mu.Unlock()

		// Belt-and-suspenders sweep: if terminated, ensure no orphan grandchildren remain.
		if wasTerminated && killFn != nil {
			_ = killFn(0)
		}
		if cleanup != nil {
			_ = cleanup()
		}
		close(p.done)
	})
	return p.waitErr
}

// KillNow stops the process group or Windows Job Object immediately.
func (p *SupervisedProcess) KillNow() error { return p.Terminate(0) }

// Terminate gracefully stops the entire process tree, escalating to hard kill after grace.
func (p *SupervisedProcess) Terminate(grace time.Duration) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.reaped {
		p.mu.Unlock()
		return nil
	}
	p.terminated = true
	killFn := p.killFn
	p.mu.Unlock()

	if killFn != nil {
		return killFn(grace)
	}
	if p.Cmd != nil && p.Cmd.Process != nil {
		return p.Cmd.Process.Kill()
	}
	return nil
}

// Close releases any platform supervision handles (Job Objects, sleep assertions).
func (p *SupervisedProcess) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	cleanup := p.cleanupFn
	p.cleanupFn = nil
	p.mu.Unlock()
	if cleanup != nil {
		return cleanup()
	}
	return nil
}

// Done returns a channel closed once Wait has reaped the child and cleaned up.
func (p *SupervisedProcess) Done() <-chan struct{} {
	return p.done
}

// ScrubChildEnv scrubs Python injection environment variables and applies OS-specific
// headless rendering guards (e.g., Linux DISPLAY/WAYLAND_DISPLAY unset and Vulkan
// software rasterizer disable).
func ScrubChildEnv(base []string, extra map[string]string) []string {
	return ScrubEnvForOS(runtime.GOOS, base, extra)
}

// ScrubEnvForOS implements ScrubChildEnv parameterized by target GOOS for deterministic testing.
func ScrubEnvForOS(goos string, base []string, extra map[string]string) []string {
	scrubKeys := map[string]bool{
		"PYTHONPATH":           true,
		"PYTHONHOME":           true,
		"PYTHONSTARTUP":        true,
		"BLENDER_USER_SCRIPTS": true,
	}
	if goos == "linux" {
		scrubKeys["DISPLAY"] = true
		scrubKeys["WAYLAND_DISPLAY"] = true
	}

	filtered := make([]string, 0, len(base)+len(extra)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if scrubKeys[strings.ToUpper(k)] {
			continue
		}
		filtered = append(filtered, entry)
	}

	mergedExtra := make(map[string]string, len(extra)+1)
	if goos == "linux" {
		mergedExtra["VK_LOADER_DRIVERS_DISABLE"] = LinuxVulkanDisableSWDrivers
	}
	for k, v := range extra {
		mergedExtra[k] = v
	}
	return mergeEnv(filtered, mergedExtra)
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	extraUpper := make(map[string]string, len(extra))
	for k := range extra {
		extraUpper[strings.ToUpper(k)] = k
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replaced := extraUpper[strings.ToUpper(k)]; replaced {
			continue
		}
		out = append(out, entry)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// parseDarwinMemoryPressure converts macOS kern.memorystatus_vm_pressure_level
// (1=normal, 2=warn, 4=critical) or vm_stat fallback into UMAPressure.
func parseDarwinMemoryPressure(sysctlLevel string, vmStatOut string, totalRAMBytes int64) UMAPressure {
	lvlStr := strings.TrimSpace(sysctlLevel)
	if lvl, err := strconv.Atoi(lvlStr); err == nil {
		switch {
		case lvl >= 4:
			return UMAPressureCritical
		case lvl >= 2:
			return UMAPressureWarn
		case lvl >= 1:
			return UMAPressureNormal
		}
	}
	// Fallback to vm_stat free + speculative + inactive + purgeable ratio.
	if totalRAMBytes <= 0 || strings.TrimSpace(vmStatOut) == "" {
		return UMAPressureNormal
	}
	var pageSize int64 = 16384 // Apple Silicon default 16 KiB pages
	var availPages int64
	for _, line := range strings.Split(vmStatOut, "\n") {
		trim := strings.TrimSpace(line)
		if strings.Contains(trim, "page size of") {
			fields := strings.Fields(trim)
			for i, f := range fields {
				if f == "of" && i+1 < len(fields) {
					if ps, err := strconv.ParseInt(fields[i+1], 10, 64); err == nil && ps > 0 {
						pageSize = ps
					}
				}
			}
			continue
		}
		if strings.HasPrefix(trim, "Pages free:") ||
			strings.HasPrefix(trim, "Pages inactive:") ||
			strings.HasPrefix(trim, "Pages speculative:") ||
			strings.HasPrefix(trim, "Pages purgeable:") {
			parts := strings.SplitN(trim, ":", 2)
			if len(parts) == 2 {
				valStr := strings.TrimRight(strings.TrimSpace(parts[1]), ".")
				if pages, err := strconv.ParseInt(valStr, 10, 64); err == nil {
					availPages += pages
				}
			}
		}
	}
	availBytes := availPages * pageSize
	availPct := float64(availBytes) / float64(totalRAMBytes)
	switch {
	case availPct < 0.10:
		return UMAPressureCritical
	case availPct < 0.20:
		return UMAPressureWarn
	default:
		return UMAPressureNormal
	}
}

// parseLinuxMeminfo extracts MemTotal (MB), MemAvailable (MB), and derived memory pressure.
func parseLinuxMeminfo(content string) (totalMB int64, availMB int64, pressure UMAPressure) {
	var totalKB, availKB, freeKB, buffersKB, cachedKB int64
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB = val
		case "MemAvailable:":
			availKB = val
		case "MemFree:":
			freeKB = val
		case "Buffers:":
			buffersKB = val
		case "Cached:":
			cachedKB = val
		}
	}
	if availKB == 0 && (freeKB > 0 || cachedKB > 0) {
		availKB = freeKB + buffersKB + cachedKB
	}
	totalMB = totalKB / 1024
	availMB = availKB / 1024
	pressure = UMAPressureNormal
	if totalKB > 0 {
		availPct := float64(availKB) / float64(totalKB)
		switch {
		case availPct < 0.10:
			pressure = UMAPressureCritical
		case availPct < 0.20:
			pressure = UMAPressureWarn
		}
	}
	return totalMB, availMB, pressure
}

// conservativeUMABudgetMB calculates the Apple Silicon / UMA conservative working-set
// admission budget (~70% of total RAM minus user reserve).
func conservativeUMABudgetMB(totalRAMMB int64, userReserveMB int64) int64 {
	if totalRAMMB <= 0 {
		return 0
	}
	recommended := (totalRAMMB * 70) / 100
	budget := recommended - userReserveMB
	if budget < 0 {
		return 0
	}
	return budget
}
