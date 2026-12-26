// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cas

import (
	"os"

	"golang.org/x/sys/unix"
)

// cloneOrLinkFile performs a zero-copy Linux FICLONE ioctl (XFS/Btrfs), falling back
// to hardlink and byte copy when unsupported or across filesystems.
func cloneOrLinkFile(src, dst string) (CopyMethod, error) {
	srcFile, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer srcFile.Close()

	dstFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}

	cloneErr := unix.IoctlFileClone(int(dstFile.Fd()), int(srcFile.Fd()))
	closeErr := dstFile.Close()
	if cloneErr == nil && closeErr == nil {
		return CopyMethodFICLONE, nil
	}
	_ = os.Remove(dst)
	return hardlinkOrCopy(src, dst)
}
