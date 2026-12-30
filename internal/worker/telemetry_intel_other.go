// SPDX-License-Identifier: Apache-2.0
//go:build !linux

package worker

func queryXeVRAM(string) (int64, int64, bool) {
	return 0, 0, false
}
