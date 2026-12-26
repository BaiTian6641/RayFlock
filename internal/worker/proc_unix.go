// SPDX-License-Identifier: Apache-2.0
//go:build unix

package worker

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func configureCmdPlatform(cmd *exec.Cmd, _ ProcessSupervisionOpts) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Put child into its own process group (pgid == child pid) so termination
	// signals reliably sweep all spawned grandchildren without orphan leaks.
	cmd.SysProcAttr.Setpgid = true
}

func afterStartPlatform(sp *SupervisedProcess, opts ProcessSupervisionOpts) (func() error, func(time.Duration) error, error) {
	pid := sp.pid
	helperCleanup, err := startUnixPlatformHelpers(pid, opts)
	if err != nil {
		return nil, nil, err
	}

	killFn := func(grace time.Duration) error {
		if pid <= 0 {
			return nil
		}
		// Immediate hard kill requested (e.g. post-wait sweep or zero grace).
		if grace <= 0 {
			err := syscall.Kill(-pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}

		// Graceful SIGTERM to entire process group (-pgid).
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
		}

		timer := time.NewTimer(grace)
		defer timer.Stop()

		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-sp.done:
				// Process leader reaped; still sweep pgid with SIGKILL in case
				// a detached grandchild in the same process group lingered.
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				return nil
			case <-timer.C:
				// Grace period elapsed: hard SIGKILL entire process group.
				err := syscall.Kill(-pid, syscall.SIGKILL)
				if errors.Is(err, syscall.ESRCH) {
					return nil
				}
				return err
			case <-ticker.C:
				if !IsProcessGroupAlive(pid) {
					return nil
				}
			}
		}
	}

	return helperCleanup, killFn, nil
}

// IsProcessGroupAlive returns true if at least one process in process group pgid still exists.
func IsProcessGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// IsProcessAlive returns true if pid currently exists in the OS process table.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
