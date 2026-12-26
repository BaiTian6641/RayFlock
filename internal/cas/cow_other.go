// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package cas

// cloneOrLinkFile uses hardlink with copy fallback on platforms without CoW clone syscalls.
func cloneOrLinkFile(src, dst string) (CopyMethod, error) {
	return hardlinkOrCopy(src, dst)
}
