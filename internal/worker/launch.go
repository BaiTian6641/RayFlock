// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Launch-only options missing from the frozen finalize and warm executor DTOs.
// Keep them scoped to one invocation, never the parent process environment.
type launchOptions struct {
	EnvOverrides   map[string]string
	verifyAutoexec func() bool
	policy         OwnerPolicyConfig
}
type launchKey struct{}

func withLaunchOptions(ctx context.Context, opts launchOptions) context.Context {
	return context.WithValue(ctx, launchKey{}, opts)
}

func launchOptionsFrom(ctx context.Context) launchOptions {
	opts, _ := ctx.Value(launchKey{}).(launchOptions)
	return opts
}

func requireBlendFile(path string) error {
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return &TaskExecError{Class: protocol.ErrClassFatal, Detail: fmt.Sprintf("missing or invalid blend file %q", path), Cause: err}
	}
	return nil
}

func clearResult(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func readResult(path string, fallback []byte, dst any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && len(fallback) > 0 {
		data, err = fallback, nil
	}
	var status struct {
		OK          *bool  `json:"ok"`
		ErrorClass  string `json:"error_class"`
		ErrorDetail string `json:"error_detail"`
	}
	if err == nil {
		err = json.Unmarshal(data, &status)
	}
	if err == nil && ((status.OK != nil && !*status.OK) || status.ErrorClass != "") {
		err = fmt.Errorf("render reported failure %s: %s", status.ErrorClass, status.ErrorDetail)
	}
	if err == nil {
		err = json.Unmarshal(data, dst)
	}
	if err != nil {
		return &TaskExecError{Class: protocol.ErrClassFatal, Detail: fmt.Sprintf("invalid %s: %v", filepath.Base(path), err), Cause: err}
	}
	return nil
}

// Test both the resolved file and resolved roots, including symlinks in any
// parent component. filepath.IsLocal rejects sibling prefixes and other drives.
func resolvedFile(path string, roots ...string) (string, error) {
	if path == "" {
		return "", errors.New("empty file path")
	}
	evaluated, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	real, err := filepath.Abs(evaluated)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("empty or non-regular file %q", path)
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		base, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		base, err = filepath.EvalSymlinks(base)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(base, real); err == nil && rel != "." && filepath.IsLocal(rel) {
			return real, nil
		}
	}
	return "", fmt.Errorf("%w: %q outside allowed directories", protocol.ErrInvalidPath, path)
}

func verifyOutput(path string, roots ...string) error {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return &TaskExecError{Class: protocol.ErrClassFatal, Detail: fmt.Sprintf("missing or non-regular render output %q", path), Cause: err}
	}
	if _, err := resolvedFile(path, roots...); err != nil {
		return &TaskExecError{Class: protocol.ErrClassFatal, Detail: err.Error(), Cause: err}
	}
	return nil
}
