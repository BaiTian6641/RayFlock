// SPDX-License-Identifier: Apache-2.0
//go:build !windows && !darwin

package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func startUnixPlatformHelpers(_ int, _ ProcessSupervisionOpts) (func() error, error) {
	return nil, nil
}

// DetectHostSystemInfo reads Linux /proc/meminfo, detects /dev/nvidia* and
// /dev/dri/renderD* device nodes, and identifies Docker/systemd session type.
func DetectHostSystemInfo(ctx context.Context, userReserveMB int64) HostSystemInfo {
	host, _ := os.Hostname()
	totalMB, _, pressure := readLinuxProcMeminfo()

	nvidiaDevs, _ := filepath.Glob("/dev/nvidia*")
	driDevs, _ := filepath.Glob("/dev/dri/renderD*")

	sessionType := detectLinuxSessionType()
	budget := totalMB - userReserveMB
	if budget < 0 {
		budget = 0
	}

	return HostSystemInfo{
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		Hostname:          host,
		SessionType:       sessionType,
		UnifiedMemory:     false,
		SystemRAMMB:       totalMB,
		AdmissionBudgetMB: budget,
		UMAPressure:       pressure,
		IdleSeconds:       ReadUserIdleSeconds(ctx),
		OnBattery:         IsOnBattery(ctx),
		HasNvidiaDev:      len(nvidiaDevs) > 0,
		HasDRIRender:      len(driDevs) > 0,
		CPUCores:          runtime.NumCPU(),
	}
}

func readLinuxProcMeminfo() (totalMB int64, availMB int64, pressure UMAPressure) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, UMAPressureNormal
	}
	return parseLinuxMeminfo(string(raw))
}

func detectLinuxSessionType() string {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "docker"
	}
	if cg, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		s := strings.ToLower(string(cg))
		if strings.Contains(s, "docker") || strings.Contains(s, "containerd") || strings.Contains(s, "kubepods") {
			return "docker"
		}
	}
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return "interactive"
	}
	if os.Getenv("INVOCATION_ID") != "" {
		return "headless_systemd"
	}
	return "headless"
}

// ReadUMAPressure derives memory pressure from Linux /proc/meminfo.
func ReadUMAPressure(_ context.Context) UMAPressure {
	_, _, pressure := readLinuxProcMeminfo()
	return pressure
}

// ReadUserIdleSeconds reports desktop inactivity or IdleUnsupported.
func ReadUserIdleSeconds(ctx context.Context) int {
	x11, wayland := os.Getenv("DISPLAY") != "", os.Getenv("WAYLAND_DISPLAY") != ""
	if !x11 && !wayland {
		return IdleUnsupported
	}
	return desktopIdleSeconds(ctx, defaultCommandRunner, x11, wayland, os.Getenv("XDG_SESSION_ID"), time.Now())
}

// IsOnBattery inspects Linux /sys/class/power_supply/*/status for discharging batteries.
func IsOnBattery(_ context.Context) bool {
	matches, _ := filepath.Glob("/sys/class/power_supply/BAT*/status")
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(string(b)), "Discharging") {
			return true
		}
	}
	return false
}
