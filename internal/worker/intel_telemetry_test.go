// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestParseXeMemRegionsBattlemageArcProB50(t *testing.T) {
	// Exact 2-region layout observed on Intel Arc Pro B50 (16303 MiB VRAM, 39 MiB used).
	raw := make([]byte, 8+2*drmXeMemRegionSize)
	binary.LittleEndian.PutUint32(raw[0:4], 2)

	// Region 0: SYSMEM (class=0) — must be ignored for discrete VRAM.
	off0 := 8
	binary.LittleEndian.PutUint16(raw[off0:off0+2], 0)
	binary.LittleEndian.PutUint64(raw[off0+8:off0+16], 63712*1024*1024)

	// Region 1: VRAM (class=1) — 16303 MiB total, 39 MiB used.
	off1 := 8 + drmXeMemRegionSize
	binary.LittleEndian.PutUint16(raw[off1:off1+2], drmXeMemRegionClassVRAM)
	binary.LittleEndian.PutUint16(raw[off1+2:off1+4], 1)
	binary.LittleEndian.PutUint64(raw[off1+8:off1+16], 16303*1024*1024)
	binary.LittleEndian.PutUint64(raw[off1+16:off1+24], 39*1024*1024)

	total, used, ok := parseXeMemRegions(raw)
	if !ok {
		t.Fatal("parseXeMemRegions returned ok=false")
	}
	if total != 16303*1024*1024 || used != 39*1024*1024 {
		t.Fatalf("total=%d used=%d, want %d/%d", total, used, int64(16303*1024*1024), int64(39*1024*1024))
	}

	// SYSMEM-only payload (e.g. integrated Arrow Lake GPU) must return ok=false.
	igpu := make([]byte, 8+drmXeMemRegionSize)
	binary.LittleEndian.PutUint32(igpu[0:4], 1)
	binary.LittleEndian.PutUint16(igpu[8:10], 0)
	binary.LittleEndian.PutUint64(igpu[16:24], 63712*1024*1024)
	if _, _, ok := parseXeMemRegions(igpu); ok {
		t.Fatal("expected SYSMEM-only Xe payload to be skipped")
	}
}

func TestQueryLinuxIntelGPUArcProB50AndSkipIGPU(t *testing.T) {
	tmp := t.TempDir()
	drmRoot := filepath.Join(tmp, "drm")
	driRoot := filepath.Join(tmp, "dri")
	if err := os.MkdirAll(filepath.Join(driRoot, "by-path"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Arrow Lake iGPU (0x8086:0x7d67) — no discrete VRAM region, must be skipped.
	igpuDev := filepath.Join(drmRoot, "card0", "device")
	if err := os.MkdirAll(igpuDev, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(igpuDev, "vendor"), []byte("0x8086\n"), 0o600)
	_ = os.WriteFile(filepath.Join(igpuDev, "device"), []byte("0x7d67\n"), 0o600)
	_ = os.WriteFile(filepath.Join(igpuDev, "uevent"), []byte("DRIVER=xe\nPCI_SLOT_NAME=0000:00:02.0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(driRoot, "by-path", "pci-0000:00:02.0-render"), nil, 0o600)

	// Discrete Intel Arc Pro B50 (0x8086:0xe212) on xe driver.
	b50Dev := filepath.Join(drmRoot, "card1", "device")
	hwmon := filepath.Join(b50Dev, "hwmon", "hwmon3")
	if err := os.MkdirAll(hwmon, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(b50Dev, "vendor"), []byte("0x8086\n"), 0o600)
	_ = os.WriteFile(filepath.Join(b50Dev, "device"), []byte("0xe212\n"), 0o600)
	_ = os.WriteFile(filepath.Join(b50Dev, "uevent"), []byte("DRIVER=xe\nPCI_SLOT_NAME=0000:05:00.0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "temp2_label"), []byte("pkg\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "temp2_input"), []byte("29000\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "temp3_label"), []byte("vram\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "temp3_input"), []byte("30000\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "power1_cap"), []byte("70000000\n"), 0o600)
	b50Render := filepath.Join(driRoot, "by-path", "pci-0000:05:00.0-render")
	_ = os.WriteFile(b50Render, nil, 0o600)

	// Legacy i915 discrete Arc with lmem_total_bytes sysfs fallback.
	a60Dev := filepath.Join(drmRoot, "card2", "device")
	if err := os.MkdirAll(a60Dev, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(a60Dev, "vendor"), []byte("0x8086\n"), 0o600)
	_ = os.WriteFile(filepath.Join(a60Dev, "device"), []byte("0x56b1\n"), 0o600)
	_ = os.WriteFile(filepath.Join(a60Dev, "uevent"), []byte("DRIVER=i915\nPCI_SLOT_NAME=0000:06:00.0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(a60Dev, "lmem_total_bytes"), []byte("12884901888\n"), 0o600)
	_ = os.WriteFile(filepath.Join(a60Dev, "lmem_used_bytes"), []byte("536870912\n"), 0o600)

	// Non-Intel GPU must be ignored by Intel probe.
	nvDev := filepath.Join(drmRoot, "card3", "device")
	if err := os.MkdirAll(nvDev, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(nvDev, "vendor"), []byte("0x10de\n"), 0o600)
	_ = os.WriteFile(filepath.Join(nvDev, "uevent"), []byte("DRIVER=nvidia\nPCI_SLOT_NAME=0000:02:00.0\n"), 0o600)

	reports := queryLinuxIntelGPUWith(drmRoot, driRoot, func(renderNode string) (int64, int64, bool) {
		if renderNode == b50Render {
			return 16303 * 1024 * 1024, 39 * 1024 * 1024, true
		}
		return 0, 0, false
	})
	if len(reports) != 2 {
		t.Fatalf("got %d Intel reports, want 2: %+v", len(reports), reports)
	}

	b50 := reports[0]
	if b50.Device.UUID != "INTEL-DRM-0000:05:00.0" || b50.Device.Name != "Intel Arc Pro B50" {
		t.Fatalf("unexpected B50 identity: %+v", b50.Device)
	}
	if b50.Device.Vendor != "INTEL" || b50.Device.Backend != "ONEAPI" || b50.Device.DriverVersion != "xe" {
		t.Fatalf("vendor/backend/driver = %s/%s/%s, want INTEL/ONEAPI/xe", b50.Device.Vendor, b50.Device.Backend, b50.Device.DriverVersion)
	}
	if b50.Device.TotalVRAMMB != 16303 || b50.Device.FreeVRAMMB != 16264 || !b50.FreeVRAMMeasured {
		t.Fatalf("VRAM = %d/%d (measured=%v), want 16264/16303", b50.Device.FreeVRAMMB, b50.Device.TotalVRAMMB, b50.FreeVRAMMeasured)
	}
	if b50.Device.TemperatureC != 29.0 || b50.Device.PowerLimitW != 70.0 {
		t.Fatalf("hwmon = temp %.1f cap %.1fW", b50.Device.TemperatureC, b50.Device.PowerLimitW)
	}

	a60 := reports[1]
	if a60.Device.UUID != "INTEL-DRM-0000:06:00.0" || a60.Device.Name != "Intel Arc Pro A60" || a60.Device.TotalVRAMMB != 12288 || a60.Device.FreeVRAMMB != 11776 {
		t.Fatalf("unexpected i915 fallback report: %+v", a60.Device)
	}

	// Verify primaryBackend, selectedUUIDs, and admissionBudget for INTEL/ONEAPI.
	noBackend := b50.Device
	noBackend.Backend = ""
	if got := primaryBackend(protocol.NodeCapabilities{GPUDevices: []protocol.GPUDeviceInfo{noBackend}}); got != "ONEAPI" {
		t.Fatalf("primaryBackend(INTEL) = %q, want ONEAPI", got)
	}
	caps := protocol.NodeCapabilities{GPUDevices: []protocol.GPUDeviceInfo{b50.Device}}
	if ids := selectedUUIDs(caps, "ONEAPI"); len(ids) != 0 {
		t.Fatalf("selectedUUIDs returned %v for single synthetic INTEL-DRM UUID, want empty", ids)
	}
	second := a60.Device
	second.Enabled = false
	partialCaps := protocol.NodeCapabilities{GPUDevices: []protocol.GPUDeviceInfo{b50.Device, second}}
	if ids := selectedUUIDs(partialCaps, "ONEAPI"); len(ids) != 1 || ids[0] != b50.Device.UUID {
		t.Fatalf("selectedUUIDs partial disable = %v, want [%s]", ids, b50.Device.UUID)
	}
	budget := admissionBudget(caps, OwnerPolicyConfig{VRAMReservedUserMB: 2048}, map[string]int64{b50.Device.UUID: b50.Device.FreeVRAMMB})
	if budget != 14255 {
		t.Fatalf("admissionBudget = %d MB, want 14255 MB", budget)
	}
}
