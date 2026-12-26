// SPDX-License-Identifier: Apache-2.0
//go:build windows

package main

import (
	"fmt"

	"golang.org/x/sys/windows/registry"
)

func inspectWDDMTdrDelay() DoctorCheck {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\GraphicsDrivers`, registry.QUERY_VALUE)
	if err != nil {
		return DoctorCheck{
			Name:        "windows_wddm_tdr",
			Category:    "wddm",
			Status:      "INFO",
			Summary:     "Could not read WDDM TdrDelay registry key (default Windows timeout is 2s)",
			Remediation: "For heavy Cycles kernels on Windows, consider setting HKLM\\SYSTEM\\CurrentControlSet\\Control\\GraphicsDrivers\\TdrDelay (DWORD) to 60",
		}
	}
	defer k.Close()

	val, _, err := k.GetIntegerValue("TdrDelay")
	if err != nil {
		return DoctorCheck{
			Name:        "windows_wddm_tdr",
			Category:    "wddm",
			Status:      "WARN",
			Summary:     "WDDM TdrDelay not set (Windows default 2s can trigger GPU_DEVICE_LOST on long Cycles kernels)",
			Remediation: "Optional: set TdrDelay DWORD = 60 in HKLM\\SYSTEM\\CurrentControlSet\\Control\\GraphicsDrivers and reboot",
		}
	}
	if val < 10 {
		return DoctorCheck{
			Name:        "windows_wddm_tdr",
			Category:    "wddm",
			Status:      "WARN",
			Summary:     fmt.Sprintf("WDDM TdrDelay=%ds (<10s may interrupt complex Cycles shaders)", val),
			Remediation: "Recommend setting TdrDelay >= 60s for workstation rendering",
		}
	}
	return DoctorCheck{
		Name:     "windows_wddm_tdr",
		Category: "wddm",
		Status:   "PASS",
		Summary:  fmt.Sprintf("WDDM TdrDelay=%ds configured", val),
	}
}
