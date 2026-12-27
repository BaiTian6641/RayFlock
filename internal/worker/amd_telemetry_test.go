// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestQueryLinuxAMDGPUSysfsStrixHalo(t *testing.T) {
	tmp := t.TempDir()
	kfd := filepath.Join(tmp, "kfd")
	if err := os.WriteFile(kfd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	drmRoot := filepath.Join(tmp, "drm")

	// Connector entry and Intel iGPU should be ignored.
	if err := os.MkdirAll(filepath.Join(drmRoot, "card1-DP-1", "device"), 0o755); err != nil {
		t.Fatal(err)
	}
	intelDev := filepath.Join(drmRoot, "card0", "device")
	if err := os.MkdirAll(intelDev, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(intelDev, "vendor"), []byte("0x8086\n"), 0o600)
	_ = os.WriteFile(filepath.Join(intelDev, "mem_info_vram_total"), []byte("1073741824\n"), 0o600)

	// AMD Strix Halo 64 GB VRAM device.
	amdDev := filepath.Join(drmRoot, "card1", "device")
	hwmon := filepath.Join(amdDev, "hwmon", "hwmon7")
	if err := os.MkdirAll(hwmon, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(amdDev, "vendor"), []byte("0x1002\n"), 0o600)
	_ = os.WriteFile(filepath.Join(amdDev, "mem_info_vram_total"), []byte("68719476736\n"), 0o600)
	_ = os.WriteFile(filepath.Join(amdDev, "mem_info_vram_used"), []byte("1725067264\n"), 0o600)
	_ = os.WriteFile(filepath.Join(amdDev, "uevent"), []byte("DRIVER=amdgpu\nPCI_SLOT_NAME=0000:c3:00.0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "temp1_input"), []byte("36000\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "power1_average"), []byte("9186000\n"), 0o600)
	_ = os.WriteFile(filepath.Join(hwmon, "power1_cap"), []byte("55000000\n"), 0o600)

	reports := queryLinuxAMDGPU(drmRoot, kfd)
	if len(reports) != 1 {
		t.Fatalf("got %d AMD reports, want 1", len(reports))
	}
	r := reports[0]
	if r.Device.UUID != "AMD-DRM-0000:c3:00.0" {
		t.Fatalf("UUID = %q, want AMD-DRM-0000:c3:00.0", r.Device.UUID)
	}
	if r.Device.Vendor != "AMD" || r.Device.Backend != "HIP" {
		t.Fatalf("vendor/backend = %s/%s, want AMD/HIP", r.Device.Vendor, r.Device.Backend)
	}
	if r.Device.TotalVRAMMB != 65536 || r.Device.FreeVRAMMB != 63890 || !r.FreeVRAMMeasured {
		t.Fatalf("VRAM = %d/%d (measured=%v), want 63890/65536 (measured=true)", r.Device.FreeVRAMMB, r.Device.TotalVRAMMB, r.FreeVRAMMeasured)
	}
	if r.Device.TemperatureC != 36.0 || r.Device.PowerDrawW != 9.186 || r.Device.PowerLimitW != 55.0 {
		t.Fatalf("hwmon = temp %.1f power %.3f/%.1f", r.Device.TemperatureC, r.Device.PowerDrawW, r.Device.PowerLimitW)
	}

	caps := protocol.NodeCapabilities{GPUDevices: []protocol.GPUDeviceInfo{r.Device}}
	if ids := selectedUUIDs(caps, "HIP"); len(ids) != 0 {
		t.Fatalf("selectedUUIDs returned %v for synthetic AMD-DRM UUID, want empty", ids)
	}
	// Multi-GPU AMD host with partial disable must preserve the enabled synthetic PCI slot UUID.
	second := r.Device
	second.UUID = "AMD-DRM-0000:c4:00.0"
	second.Enabled = false
	partialCaps := protocol.NodeCapabilities{GPUDevices: []protocol.GPUDeviceInfo{r.Device, second}}
	if ids := selectedUUIDs(partialCaps, "HIP"); len(ids) != 1 || ids[0] != r.Device.UUID {
		t.Fatalf("selectedUUIDs partial disable = %v, want [%s]", ids, r.Device.UUID)
	}
	budget := admissionBudget(caps, OwnerPolicyConfig{VRAMReservedUserMB: 4096}, map[string]int64{r.Device.UUID: r.Device.FreeVRAMMB})
	if budget != 61440 {
		t.Fatalf("admissionBudget = %d MB, want 61440 MB", budget)
	}

	// Missing /dev/kfd must not advertise HIP.
	if none := queryLinuxAMDGPU(drmRoot, filepath.Join(tmp, "missing-kfd")); len(none) != 0 {
		t.Fatalf("expected 0 reports without /dev/kfd, got %d", len(none))
	}
}
