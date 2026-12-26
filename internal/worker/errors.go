// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// ExitCodeSoftwareRasterizer is the mandatory hard-gate exit code emitted by
// blender/runtime/*.py when gpu.platform.renderer_get() detects a CPU/software
// rasterizer (llvmpipe, lavapipe, softpipe, Microsoft Basic Render Driver).
const ExitCodeSoftwareRasterizer = 78

// TaskExecError wraps an execution failure with RayFlock's structured ErrorClass
// and strike policy metadata.
type TaskExecError struct {
	Class          protocol.ErrorClass
	Detail         string
	ObservedVRAMMB int64
	NoStrike       bool
	Cause          error
}

func (e *TaskExecError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s", e.Class, e.Detail)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", e.Class, e.Cause)
	}
	return string(e.Class)
}

func (e *TaskExecError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ClassifyExecError maps subprocess exit status, context cancellation, stderr
// diagnostics, owner yield state, and UMA memory pressure onto protocol.ErrorClass.
func ClassifyExecError(
	ctxErr error,
	exitCode int,
	stderr string,
	killedBySignal string,
	userYield bool,
	umaPressure UMAPressure,
) (protocol.ErrorClass, string) {
	if userYield {
		return protocol.ErrClassUserYield, "task yielded immediately to local workstation owner policy"
	}

	low := strings.ToLower(stderr)

	// Hard software-rasterizer gate (exit 78 or explicit renderer guard string).
	if exitCode == ExitCodeSoftwareRasterizer ||
		strings.Contains(low, "rayflock_sw_rasterizer") ||
		strings.Contains(low, "software rasterizer detected") ||
		strings.Contains(low, "lavapipe") ||
		strings.Contains(low, "llvmpipe") ||
		strings.Contains(low, "softpipe") ||
		strings.Contains(low, "microsoft basic render driver") {
		return protocol.ErrClassSWRasterizer, firstNonEmptyDetail(stderr, "software rasterizer detected (exit 78)")
	}

	// Uncorrectable GPU ECC errors must be isolated immediately.
	if strings.Contains(low, "ecc_uncorrectable") ||
		strings.Contains(low, "uncorrected ecc") ||
		strings.Contains(low, "cuda_error_ecc_uncorrectable") ||
		strings.Contains(low, "nvml_error_ecc") {
		return protocol.ErrClassECCError, firstNonEmptyDetail(stderr, "uncorrected GPU ECC error")
	}

	// CUDA illegal address / misaligned memory access.
	if strings.Contains(low, "illegal memory access") ||
		strings.Contains(low, "cuda_error_illegal_address") ||
		strings.Contains(low, "illegal instruction") ||
		strings.Contains(low, "misaligned address") {
		return protocol.ErrClassCUDAIllegalAddr, firstNonEmptyDetail(stderr, "CUDA illegal memory access")
	}

	// GPU device lost / TDR reset / hung command buffer.
	if strings.Contains(low, "vk_error_device_lost") ||
		strings.Contains(low, "device lost") ||
		strings.Contains(low, "optix_error_device_lost") ||
		strings.Contains(low, "cuda_error_launch_failed") ||
		strings.Contains(low, "cuda_error_launch_timeout") ||
		strings.Contains(low, "metal command buffer failed") ||
		strings.Contains(low, "gpu hung") ||
		strings.Contains(low, "tdr timeout") {
		return protocol.ErrClassGPUDeviceLost, firstNonEmptyDetail(stderr, "GPU device lost or TDR timeout")
	}

	// GPU out-of-memory across CUDA, OptiX, Metal, Vulkan, HIP, oneAPI.
	if isGPUOOMStderr(low) {
		return protocol.ErrClassGPUOOM, firstNonEmptyDetail(stderr, "GPU out of memory")
	}

	// Apple Silicon UMA / host memory pressure circuit breaker.
	if umaPressure == UMAPressureCritical {
		return protocol.ErrClassUMAPressure, firstNonEmptyDetail(stderr, "critical unified memory pressure")
	}

	// Host RAM OOM (Linux OOM killer SIGKILL / exit 137 when not canceled by us, or allocator errors).
	if (ctxErr == nil && (exitCode == 137 || strings.EqualFold(killedBySignal, "SIGKILL") || strings.EqualFold(killedBySignal, "killed"))) ||
		strings.Contains(low, "std::bad_alloc") ||
		strings.Contains(low, "out of host memory") ||
		strings.Contains(low, "oom-killer") ||
		strings.Contains(low, "cannot allocate memory") ||
		strings.Contains(low, "memoryerror") {
		return protocol.ErrClassRAMOOM, firstNonEmptyDetail(stderr, "host RAM out of memory (SIGKILL/bad_alloc)")
	}

	if errors.Is(ctxErr, context.Canceled) {
		return protocol.ErrClassCanceled, "task canceled by context"
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return protocol.ErrClassTransient, "task execution deadline exceeded"
	}

	// Deterministic scene/input errors that should not burn worker strikes blindly.
	if strings.Contains(low, "not a blend file") ||
		strings.Contains(low, "cannot open file") ||
		strings.Contains(low, "missing dna block") ||
		strings.Contains(low, "invalid manifest") ||
		strings.Contains(low, "syntaxerror") ||
		strings.Contains(low, "modulenotfounderror") {
		return protocol.ErrClassFatal, firstNonEmptyDetail(stderr, fmt.Sprintf("fatal blender error (exit %d)", exitCode))
	}

	return protocol.ErrClassTransient, firstNonEmptyDetail(stderr, fmt.Sprintf("blender exited with code %d", exitCode))
}

func isGPUOOMStderr(low string) bool {
	if strings.Contains(low, "cuda_error_out_of_memory") ||
		strings.Contains(low, "optix_error_cuda_out_of_memory") ||
		strings.Contains(low, "vk_error_out_of_device_memory") ||
		strings.Contains(low, "system is out of gpu") ||
		strings.Contains(low, "out of gpu memory") ||
		strings.Contains(low, "out of video memory") ||
		strings.Contains(low, "hip_error_out_of_memory") {
		return true
	}
	if strings.Contains(low, "out of memory") || strings.Contains(low, "failed to allocate") {
		for _, kw := range []string{"cuda", "optix", "metal", "vulkan", "hip", "oneapi", "gpu", "cycles", "vram", "cumemalloc", "device memory"} {
			if strings.Contains(low, kw) {
				return true
			}
		}
	}
	return false
}

func firstNonEmptyDetail(stderr, fallback string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			if len(line) > 512 {
				return line[:512]
			}
			return line
		}
	}
	return fallback
}
