// SPDX-License-Identifier: Apache-2.0
//go:build !windows

package main

func inspectWDDMTdrDelay() DoctorCheck {
	return DoctorCheck{
		Name:     "windows_wddm_tdr",
		Category: "wddm",
		Status:   "INFO",
		Summary:  "WDDM TdrDelay check applies to Windows only",
	}
}
