// SPDX-License-Identifier: Apache-2.0
//go:build !windows

package main

import "fmt"

func main() {
	fmt.Println("rayflock-controller-win is a Windows native Win32 GUI application (build with GOOS=windows GOARCH=amd64 CGO_ENABLED=0).")
}
