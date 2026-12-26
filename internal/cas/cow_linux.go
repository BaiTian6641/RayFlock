// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cas

import (
	"os"

	"golang.org/x/sys/unix"
)

// cloneOrCopyFile performs a zero-copy Linux FICLONE ioctl (XFS/Btrfs), falling back
// to an independent copy when unsupported or across filesystems.
func cloneOrCopyFile(src, dst string) (CopyMethod, error) {
	srcFile, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = srcFile.Close() }()

	dstFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if os.IsExist(err) {
		// Keep a prior sandbox copy intact until its replacement is ready.
		return copyFileAtomic(src, dst)
	}
	if err != nil {
		return "", err
	}

	cloneErr := unix.IoctlFileClone(int(dstFile.Fd()), int(srcFile.Fd()))
	closeErr := dstFile.Close()
	if cloneErr == nil && closeErr == nil {
		return CopyMethodFICLONE, nil
	}
	_ = os.Remove(dst)
	return copyFileAtomic(src, dst)
}
