// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package cas

// cloneOrCopyFile uses an independent copy on platforms without CoW clone syscalls.
func cloneOrCopyFile(src, dst string) (CopyMethod, error) {
	return copyFileAtomic(src, dst)
}
