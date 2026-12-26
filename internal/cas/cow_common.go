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
	CopyMethodCopy      CopyMethod = "copy"
)

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

func copyFileAtomic(src, dst string) (CopyMethod, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("open source %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	err = writeFileAtomic(dst, func(w io.Writer) error {
		bp := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bp)
		_, err := io.CopyBuffer(w, in, *bp)
		return err
	})
	if err != nil {
		return "", err
	}
	return CopyMethodCopy, nil
}

// Publish only after the copy and any content verification have succeeded.
func writeFileAtomic(dst string, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".rf-copy-*")
	if err != nil {
		return err
	}
	path := tmp.Name()
	defer func() { _ = os.Remove(path) }()
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(path, dst)
}
