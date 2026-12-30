// SPDX-License-Identifier: Apache-2.0
//go:build linux

package worker

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// Linux _IOWR('d', 0x40 + 0x00, struct drm_xe_device_query) (sizeof == 40).
	drmIoctlXeDeviceQuery       = 0xc0286440
	drmXeDeviceQueryMemRegions  = 1
	maxXeMemRegionsResponseSize = 64 * 1024
)

type drmXeDeviceQuery struct {
	extensions uint64
	query      uint32
	size       uint32
	data       uint64
	reserved   [2]uint64
}

// queryXeVRAM queries discrete VRAM capacity and usage from an Intel Xe DRM
// render node without CGO via DRM_IOCTL_XE_DEVICE_QUERY.
func queryXeVRAM(renderNodePath string) (totalBytes, usedBytes int64, ok bool) {
	fd, err := unix.Open(renderNodePath, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		fd, err = unix.Open(renderNodePath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return 0, 0, false
		}
	}
	defer func() { _ = unix.Close(fd) }()

	q := drmXeDeviceQuery{query: drmXeDeviceQueryMemRegions}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), drmIoctlXeDeviceQuery, uintptr(unsafe.Pointer(&q))); errno != 0 {
		return 0, 0, false
	}
	if q.size < 8 || q.size > maxXeMemRegionsResponseSize {
		return 0, 0, false
	}

	buf := make([]byte, q.size)
	var pinner runtime.Pinner
	pinner.Pin(&buf[0])
	defer pinner.Unpin()
	q.data = uint64(uintptr(unsafe.Pointer(&buf[0])))

	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), drmIoctlXeDeviceQuery, uintptr(unsafe.Pointer(&q))); errno != 0 {
		return 0, 0, false
	}
	runtime.KeepAlive(buf)
	return parseXeMemRegions(buf)
}
