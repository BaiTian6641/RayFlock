// SPDX-License-Identifier: Apache-2.0
//go:build windows

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// Win32 SetProcessInformation class & EcoQoS throttling flags.
	processPowerThrottling               = 4
	processPowerThrottlingCurrentVersion = 1
	processPowerThrottlingExecutionSpeed = 0x1
)

type processPowerThrottlingState struct {
	Version     uint32
	ControlMask uint32
	StateMask   uint32
}

type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

type memoryStatusEx struct {
	dwLength                uint32
	dwMemoryLoad            uint32
	ullTotalPhys            uint64
	ullAvailPhys            uint64
	ullTotalPageFile        uint64
	ullAvailPageFile        uint64
	ullTotalVirtual         uint64
	ullAvailVirtual         uint64
	ullAvailExtendedVirtual uint64
}

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

var (
	modKernel32              = windows.NewLazySystemDLL("kernel32.dll")
	modUser32                = windows.NewLazySystemDLL("user32.dll")
	procSetProcessInfo       = modKernel32.NewProc("SetProcessInformation")
	procProcessIDToSessionID = modKernel32.NewProc("ProcessIdToSessionId")
	procGetTickCount         = modKernel32.NewProc("GetTickCount")
	procGlobalMemoryStatusEx = modKernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemPowerStatus = modKernel32.NewProc("GetSystemPowerStatus")
	procGetLastInputInfo     = modUser32.NewProc("GetLastInputInfo")
)

func configureCmdPlatform(cmd *exec.Cmd, _ ProcessSupervisionOpts) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Isolate child in a new process group and hide flashing console windows when launched from Tray.
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

func afterStartPlatform(sp *SupervisedProcess, opts ProcessSupervisionOpts) (func() error, func(time.Duration) error, error) {
	pid := uint32(sp.pid)

	// 1. Create a Win32 Job Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so
	// child blender.exe and all descendants are guaranteed terminated on job close or crash.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("CreateJobObject: %w", err)
	}

	var limitInfo windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limitInfo.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limitInfo)),
		uint32(unsafe.Sizeof(limitInfo)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}

	access := uint32(windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.PROCESS_SET_INFORMATION | windows.PROCESS_QUERY_LIMITED_INFORMATION)
	procHandle, err := windows.OpenProcess(access, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, nil, fmt.Errorf("OpenProcess(%d): %w", pid, err)
	}
	defer windows.CloseHandle(procHandle)

	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		_ = windows.CloseHandle(job)
		return nil, nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}

	// 2. Explicitly disable Windows 11 EcoQoS (Efficiency Mode throttling) on child blender.exe.
	if opts.DisableEcoQoS {
		_ = disableWindowsEcoQoSHandle(procHandle)
	}

	guard := &jobHandleGuard{job: job}
	killFn := func(grace time.Duration) error {
		if grace > 0 {
			// Give a brief grace window if the process is already winding down before hard terminating job.
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-sp.done:
				return nil
			case <-timer.C:
			}
		}
		return guard.terminate()
	}

	return guard.close, killFn, nil
}

// The grace timer must run outside the lock. A simultaneous Wait can close the
// handle while it runs, so re-check it under the lock at each syscall.
type jobHandleGuard struct {
	mu  sync.Mutex
	job windows.Handle
}

func (g *jobHandleGuard) terminate() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return nil
	}
	return windows.TerminateJobObject(g.job, 1)
}

func (g *jobHandleGuard) close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return nil
	}
	h := g.job
	g.job = 0
	return windows.CloseHandle(h)
}

// DisableWindowsEcoQoS disables Windows 11 EcoQoS execution-speed throttling on the given PID.
func DisableWindowsEcoQoS(pid uint32) error {
	h, err := windows.OpenProcess(windows.PROCESS_SET_INFORMATION, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return disableWindowsEcoQoSHandle(h)
}

func disableWindowsEcoQoSHandle(handle windows.Handle) error {
	if err := procSetProcessInfo.Find(); err != nil {
		return err
	}
	state := processPowerThrottlingState{
		Version:     processPowerThrottlingCurrentVersion,
		ControlMask: processPowerThrottlingExecutionSpeed,
		StateMask:   0, // 0 = explicitly disable EcoQoS throttling
	}
	r1, _, callErr := procSetProcessInfo.Call(
		uintptr(handle),
		uintptr(processPowerThrottling),
		uintptr(unsafe.Pointer(&state)),
		unsafe.Sizeof(state),
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return callErr
		}
		return fmt.Errorf("SetProcessInformation(ProcessPowerThrottling) failed")
	}
	return nil
}

// CurrentWindowsSessionID returns the Win32 Terminal Services Session ID of the current process.
// Session 0 indicates a non-interactive Windows Service (EEVEE/Vulkan masked to Cycles-only).
func CurrentWindowsSessionID() (uint32, error) {
	if err := procProcessIDToSessionID.Find(); err != nil {
		return 1, err
	}
	pid := windows.GetCurrentProcessId()
	var sessionID uint32
	r1, _, callErr := procProcessIDToSessionID.Call(uintptr(pid), uintptr(unsafe.Pointer(&sessionID)))
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return 1, callErr
		}
		return 1, fmt.Errorf("ProcessIdToSessionId failed")
	}
	return sessionID, nil
}

// DetectHostSystemInfo gathers Windows Session ID (Session 0 detection), RAM, idle time, and battery state.
func DetectHostSystemInfo(ctx context.Context, userReserveMB int64) HostSystemInfo {
	host, _ := os.Hostname()
	sessionID, err := CurrentWindowsSessionID()
	isSession0 := err == nil && sessionID == 0
	sessionType := "interactive"
	if isSession0 {
		sessionType = "service_session0"
	}

	totalRAMMB, pressure := readWindowsMemoryInfo()
	budget := totalRAMMB - userReserveMB
	if budget < 0 {
		budget = 0
	}

	return HostSystemInfo{
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		Hostname:          host,
		SessionType:       sessionType,
		SessionID:         sessionID,
		IsSession0:        isSession0,
		UnifiedMemory:     false,
		SystemRAMMB:       totalRAMMB,
		AdmissionBudgetMB: budget,
		UMAPressure:       pressure,
		IdleSeconds:       ReadUserIdleSeconds(ctx),
		OnBattery:         IsOnBattery(ctx),
		CPUCores:          runtime.NumCPU(),
	}
}

func readWindowsMemoryInfo() (totalMB int64, pressure UMAPressure) {
	pressure = UMAPressureNormal
	if err := procGlobalMemoryStatusEx.Find(); err != nil {
		return 0, pressure
	}
	var ms memoryStatusEx
	ms.dwLength = uint32(unsafe.Sizeof(ms))
	r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms)))
	if r1 == 0 || ms.ullTotalPhys == 0 {
		return 0, pressure
	}
	totalMB = int64(ms.ullTotalPhys / (1024 * 1024))
	availPct := float64(ms.ullAvailPhys) / float64(ms.ullTotalPhys)
	switch {
	case availPct < 0.10:
		pressure = UMAPressureCritical
	case availPct < 0.20:
		pressure = UMAPressureWarn
	}
	return totalMB, pressure
}

// ReadUMAPressure checks host physical memory headroom on Windows.
func ReadUMAPressure(_ context.Context) UMAPressure {
	_, pressure := readWindowsMemoryInfo()
	return pressure
}

// ReadUserIdleSeconds queries Win32 GetLastInputInfo() + GetTickCount() to measure
// workstation user idle time in seconds (for Idle-Only Tray policy).
func ReadUserIdleSeconds(_ context.Context) int {
	if err := procGetLastInputInfo.Find(); err != nil {
		return 0
	}
	if err := procGetTickCount.Find(); err != nil {
		return 0
	}
	var lii lastInputInfo
	lii.cbSize = uint32(unsafe.Sizeof(lii))
	r1, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&lii)))
	if r1 == 0 {
		return 0
	}
	tickNow, _, _ := procGetTickCount.Call()
	// Unsigned 32-bit subtraction safely handles the 49.7-day GetTickCount wraparound.
	elapsedMS := uint32(tickNow) - lii.dwTime
	return int(elapsedMS / 1000)
}

// IsOnBattery inspects Win32 GetSystemPowerStatus (ACLineStatus == 0 means running on battery).
func IsOnBattery(_ context.Context) bool {
	if err := procGetSystemPowerStatus.Find(); err != nil {
		return false
	}
	var ps systemPowerStatus
	r1, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&ps)))
	if r1 == 0 {
		return false
	}
	return ps.ACLineStatus == 0
}

// IsProcessAlive checks whether a Windows PID is still active via GetExitCodeProcess.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const stillActive = 259
	return code == stillActive
}

// IsProcessGroupAlive falls back to checking the group leader PID on Windows (Job Object tracks children).
func IsProcessGroupAlive(pgid int) bool {
	return IsProcessAlive(pgid)
}
