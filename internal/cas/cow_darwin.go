// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package cas

import "golang.org/x/sys/unix"

// cloneOrLinkFile performs a zero-copy APFS Clonefile on macOS, falling back to
// hardlink and byte copy across volumes or non-CoW filesystems.
func cloneOrLinkFile(src, dst string) (CopyMethod, error) {
	if err := unix.Clonefile(src, dst, 0); err == nil {
		return CopyMethodClonefile, nil
	}
	return hardlinkOrCopy(src, dst)
}
