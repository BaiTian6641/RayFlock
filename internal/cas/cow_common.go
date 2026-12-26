// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// CopyMethod describes the filesystem strategy used to materialize a file into a sandbox.
type CopyMethod string

const (
	CopyMethodClonefile CopyMethod = "clonefile"
	CopyMethodFICLONE   CopyMethod = "ficlone"
	CopyMethodHardlink  CopyMethod = "hardlink"
	CopyMethodCopy      CopyMethod = "copy"
)

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

func hardlinkOrCopy(src, dst string) (CopyMethod, error) {
	if err := os.Link(src, dst); err == nil {
		return CopyMethodHardlink, nil
	}
	if err := copyFile(src, dst); err != nil {
		return "", err
	}
	return CopyMethodCopy, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	dstDir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dstDir, ".rf-copy-*")
	if err != nil {
		return fmt.Errorf("create copy temp in %s: %w", dstDir, err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	bp := copyBufPool.Get().(*[]byte)
	_, copyErr := io.CopyBuffer(tmp, in, *bp)
	copyBufPool.Put(bp)
	if copyErr != nil {
		return fmt.Errorf("copy %s -> %s: %w", src, dst, copyErr)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("chmod copy temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		tmp = nil
		return fmt.Errorf("close copy temp: %w", err)
	}
	tmp = nil

	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(dst)
		if retryErr := os.Rename(tmpPath, dst); retryErr != nil {
			return fmt.Errorf("install copied file %s: %w", dst, retryErr)
		}
	}
	keep = true
	return nil
}
