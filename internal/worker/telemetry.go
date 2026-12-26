// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// OptiXFirstCompileTimeout grants a 10-minute grace window for cold OptiX kernel
// compilation on first run (critical for NVIDIA Blackwell sm_120 PTX JIT).
const OptiXFirstCompileTimeout = 10 * time.Minute

// GPUHealthStatus classifies GPU telemetry health for admission and diagnostics.
type GPUHealthStatus string

const (
	GPUHealthHealthy        GPUHealthStatus = "healthy"
	GPUHealthDriverWarning  GPUHealthStatus = "driver_warning"
	GPUHealthDriverBlocked  GPUHealthStatus = "driver_blocked"
	GPUHealthThermalWarning GPUHealthStatus = "thermal_warning"
	GPUHealthECCFault       GPUHealthStatus = "ecc_fault"
)

// GPUHealthReport pairs wire-level GPUDeviceInfo with Blackwell/ECC/thermal health diagnostics.
type GPUHealthReport struct {
	Device                    protocol.GPUDeviceInfo `json:"device"`
	Status                    GPUHealthStatus        `json:"status"`
	IsBlackwell               bool                   `json:"is_blackwell"`
	DriverMajor               int                    `json:"driver_major"`
	SwPowerCapHealthyEnvelope bool                   `json:"sw_power_cap_healthy_envelope"`
	FreeVRAMMeasured          bool                   `json:"free_vram_measured,omitempty"`
	Advisories                []string               `json:"advisories,omitempty"`
}

// CommandRunner executes an external command and returns stdout bytes (injectable for tests).
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// TelemetryCollector queries GPU hardware health without requiring CGO and manages
// persistent OPTIX_CACHE_PATH and serialized OptiX kernel warmup.
type TelemetryCollector struct {
	runner        CommandRunner
	optixCacheDir string
	warmupTimeout time.Duration

	warmupSem   chan struct{}
	mu          sync.Mutex
	optixWarmed bool
}

// TelemetryConfig configures a TelemetryCollector.
type TelemetryConfig struct {
	OptiXCacheDir string
	WarmupTimeout time.Duration
	Runner        CommandRunner
}

// NewTelemetryCollector creates a CGO-free GPU telemetry & OptiX cache manager.
func NewTelemetryCollector(cfg TelemetryConfig) *TelemetryCollector {
	runner := cfg.Runner
	if runner == nil {
		runner = defaultCommandRunner
	}
	timeout := cfg.WarmupTimeout
	if timeout <= 0 {
		timeout = OptiXFirstCompileTimeout
	}
	return &TelemetryCollector{
		runner:        runner,
		optixCacheDir: cfg.OptiXCacheDir,
		warmupTimeout: timeout,
		warmupSem:     make(chan struct{}, 1),
	}
}

// EnsureOptiXCacheDir creates and returns the persistent OPTIX_CACHE_PATH directory.
func (t *TelemetryCollector) EnsureOptiXCacheDir() (string, error) {
	t.mu.Lock()
	dir := t.optixCacheDir
	t.mu.Unlock()

	if dir == "" {
		if envDir := strings.TrimSpace(os.Getenv("OPTIX_CACHE_PATH")); envDir != "" {
			dir = envDir
		} else {
			base, err := os.UserCacheDir()
			if err != nil || base == "" {
				base = os.TempDir()
			}
			dir = filepath.Join(base, "rayflock", "optix_cache")
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create OPTIX_CACHE_PATH %q: %w", dir, err)
	}
	t.mu.Lock()
	t.optixCacheDir = dir
	t.mu.Unlock()
	return dir, nil
}

// IsOptiXWarmed reports whether initial OptiX kernel warmup has completed on this node.
func (t *TelemetryCollector) IsOptiXWarmed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.optixWarmed
}

// WithOptiXWarmupLock serializes initial OptiX kernel compilation across concurrent
// tasks and grants a 10-minute first-compile grace timeout. After the first compile
// succeeds, subsequent calls bypass the serialization lock.
func (t *TelemetryCollector) WithOptiXWarmupLock(ctx context.Context, fn func(ctx context.Context) error) error {
	if t.IsOptiXWarmed() {
		return fn(ctx)
	}

	// Context-aware lock acquisition.
	select {
	case t.warmupSem <- struct{}{}:
		defer func() { <-t.warmupSem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// Re-check after acquiring lock in case a prior caller just warmed the cache.
	if t.IsOptiXWarmed() {
		return fn(ctx)
	}

	warmCtx := ctx
	var cancel context.CancelFunc
	if deadline, hasDeadline := ctx.Deadline(); !hasDeadline || time.Until(deadline) < t.warmupTimeout {
		// Grant up to warmupTimeout if caller has no deadline (caller cancel still propagates).
		if !hasDeadline {
			warmCtx, cancel = context.WithTimeout(ctx, t.warmupTimeout)
			defer cancel()
		}
	}

	err := fn(warmCtx)
	if err == nil {
		t.mu.Lock()
		t.optixWarmed = true
		t.mu.Unlock()
	}
	return err
}

var nvidiaFullFields = []string{
	"name",
	"uuid",
	"driver_version",
	"memory.total",
	"memory.free",
	"power.draw",
	"power.limit",
	"clocks_event_reasons.sw_power_cap",
	"clocks_event_reasons.hw_thermal_slowdown",
	"ecc.errors.uncorrected.aggregate.total",
	"temperature.gpu",
	"compute_cap",
}

var nvidiaMinimalFields = []string{
	"name",
	"uuid",
	"driver_version",
	"memory.total",
	"memory.free",
	"power.limit",
	"temperature.gpu",
}

// QueryGPUs probes NVIDIA GPUs via nvidia-smi (zero CGO, cross-OS) and falls back
// to Apple Silicon Metal synthesis on darwin/arm64 when NVIDIA GPUs are not present.
func (t *TelemetryCollector) QueryGPUs(ctx context.Context) ([]GPUHealthReport, error) {
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	reports, err := t.queryNvidiaSMI(qctx)
	if err == nil && len(reports) > 0 {
		return reports, nil
	}

	// Apple Silicon UMA Metal device synthesis on macOS arm64.
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		host := DetectHostSystemInfo(ctx, 0)
		dev := protocol.GPUDeviceInfo{
			UUID:        "APPLE-METAL-UMA-0",
			Name:        "Apple Silicon Integrated GPU (Metal)",
			Vendor:      "Apple",
			Backend:     "METAL",
			TotalVRAMMB: host.AdmissionBudgetMB,
			FreeVRAMMB:  host.AdmissionBudgetMB,
			Enabled:     true,
		}
		return []GPUHealthReport{{
			Device:     dev,
			Status:     GPUHealthHealthy,
			Advisories: []string{"Apple Silicon UMA Metal GPU using conservative 70% working-set budget"},
		}}, nil
	}

	// Linux AMD ROCm/HIP GPU telemetry via amdgpu DRM sysfs (zero CGO).
	if runtime.GOOS == "linux" {
		if amdReports := queryLinuxAMDGPU("/sys/class/drm", "/dev/kfd"); len(amdReports) > 0 {
			return amdReports, nil
		}
	}

	return nil, err
}

var drmCardNameRe = regexp.MustCompile(`^card[0-9]+$`)

func queryLinuxAMDGPU(drmRoot, kfdPath string) []GPUHealthReport {
	if _, err := os.Stat(kfdPath); err != nil {
		return nil
	}
	cards, err := filepath.Glob(filepath.Join(drmRoot, "card*"))
	if err != nil {
		return nil
	}
	var reports []GPUHealthReport
	for _, cardDir := range cards {
		base := filepath.Base(cardDir)
		if !drmCardNameRe.MatchString(base) {
			continue
		}
		devDir := filepath.Join(cardDir, "device")
		vendorBytes, err := os.ReadFile(filepath.Join(devDir, "vendor"))
		if err != nil || !strings.EqualFold(strings.TrimSpace(string(vendorBytes)), "0x1002") {
			continue
		}
		totalBytes, ok := readSysfsInt64(filepath.Join(devDir, "mem_info_vram_total"))
		if !ok || totalBytes <= 0 {
			continue
		}
		totalMB := totalBytes / (1024 * 1024)
		freeMB := totalMB
		freeMeasured := false
		if usedBytes, ok := readSysfsInt64(filepath.Join(devDir, "mem_info_vram_used")); ok && usedBytes >= 0 {
			freeBytes := max(int64(0), totalBytes-usedBytes)
			freeMB = freeBytes / (1024 * 1024)
			freeMeasured = true
		}

		slot := base
		if ueventBytes, err := os.ReadFile(filepath.Join(devDir, "uevent")); err == nil {
			for _, line := range strings.Split(string(ueventBytes), "\n") {
				if val, found := strings.CutPrefix(strings.TrimSpace(line), "PCI_SLOT_NAME="); found && val != "" {
					slot = val
					break
				}
			}
		}

		name := "AMD Radeon Graphics (" + slot + ")"
		if prodBytes, err := os.ReadFile(filepath.Join(devDir, "product_name")); err == nil {
			if p := strings.TrimSpace(string(prodBytes)); p != "" {
				name = p
			}
		}

		var tempC, powerDrawW, powerLimitW float64
		if hwmons, err := filepath.Glob(filepath.Join(devDir, "hwmon", "hwmon*")); err == nil && len(hwmons) > 0 {
			hw := hwmons[0]
			if milliC, ok := readSysfsInt64(filepath.Join(hw, "temp1_input")); ok && milliC > 0 {
				tempC = float64(milliC) / 1000.0
			}
			if microW, ok := readSysfsInt64(filepath.Join(hw, "power1_average")); ok && microW >= 0 {
				powerDrawW = float64(microW) / 1e6
			}
			if microCap, ok := readSysfsInt64(filepath.Join(hw, "power1_cap")); ok && microCap > 0 {
				powerLimitW = float64(microCap) / 1e6
			}
		}

		status := GPUHealthHealthy
		var advisories []string
		if tempC >= 95.0 {
			status = GPUHealthThermalWarning
			advisories = append(advisories, fmt.Sprintf("AMD GPU temperature elevated (%.1f°C)", tempC))
		}
		dev := protocol.GPUDeviceInfo{
			UUID:         "AMD-DRM-" + slot,
			Name:         name,
			Vendor:       "AMD",
			Backend:      "HIP",
			TotalVRAMMB:  totalMB,
			FreeVRAMMB:   freeMB,
			TemperatureC: tempC,
			PowerDrawW:   powerDrawW,
			PowerLimitW:  powerLimitW,
			Enabled:      true,
		}
		reports = append(reports, GPUHealthReport{
			Device:           dev,
			Status:           status,
			FreeVRAMMeasured: freeMeasured,
			Advisories:       advisories,
		})
	}
	return reports
}

func readSysfsInt64(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (t *TelemetryCollector) queryNvidiaSMI(ctx context.Context) ([]GPUHealthReport, error) {
	out, err := t.runner(ctx, "nvidia-smi",
		"--query-gpu="+strings.Join(nvidiaFullFields, ","),
		"--format=csv,noheader,nounits",
	)
	fields := nvidiaFullFields
	if err != nil {
		// Fallback for older drivers missing newer clocks_event_reasons / compute_cap columns.
		out, err = t.runner(ctx, "nvidia-smi",
			"--query-gpu="+strings.Join(nvidiaMinimalFields, ","),
			"--format=csv,noheader,nounits",
		)
		if err != nil {
			return nil, err
		}
		fields = nvidiaMinimalFields
	}
	return ParseNvidiaSMICSV(string(out), fields), nil
}

// ParseNvidiaSMICSV parses nvidia-smi CSV output and evaluates RTX PRO 4000 Blackwell SFF
// 70W SwPowerCap envelope, HwThermalSlowdown, ECC uncorrected errors, and driver gates.
func ParseNvidiaSMICSV(csvText string, fields []string) []GPUHealthReport {
	var reports []GPUHealthReport
	for _, rawLine := range strings.Split(strings.TrimSpace(csvText), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		row := make(map[string]string, len(fields))
		for i, f := range fields {
			if i < len(parts) {
				row[f] = strings.TrimSpace(parts[i])
			}
		}

		name := row["name"]
		if name == "" {
			continue
		}
		driver := row["driver_version"]
		driverMajor := parseLeadingInt(driver)
		computeCap := normalizeComputeCap(row["compute_cap"])
		isBlackwell := isBlackwellGPU(name, computeCap)

		totalVRAM := parseFloatAsInt64(row["memory.total"])
		freeVRAM, freeVRAMMeasured := parseFloatAsInt64OK(row["memory.free"])
		powerDraw := parseFloatSafe(row["power.draw"])
		powerLimit := parseFloatSafe(row["power.limit"])
		tempC := parseFloatSafe(row["temperature.gpu"])
		swPowerCap := strings.EqualFold(row["clocks_event_reasons.sw_power_cap"], "active")
		hwThermal := strings.EqualFold(row["clocks_event_reasons.hw_thermal_slowdown"], "active")
		eccUncorrected := parseInt64Safe(row["ecc.errors.uncorrected.aggregate.total"])

		dev := protocol.GPUDeviceInfo{
			UUID:                 row["uuid"],
			Name:                 name,
			Vendor:               "NVIDIA",
			Backend:              "OPTIX",
			TotalVRAMMB:          totalVRAM,
			FreeVRAMMB:           freeVRAM,
			DriverVersion:        driver,
			ComputeCapability:    computeCap,
			PowerLimitW:          powerLimit,
			PowerDrawW:           powerDraw,
			TemperatureC:         tempC,
			SwPowerCapActive:     swPowerCap,
			HwThermalSlowdown:    hwThermal,
			ECCUncorrectedErrors: eccUncorrected,
			Enabled:              true,
		}

		status := GPUHealthHealthy
		var advisories []string
		swPowerCapHealthy := false

		// 70W SwPowerCap on RTX PRO 4000 Blackwell SFF is expected, normal healthy operation.
		if swPowerCap {
			if isBlackwell || (powerLimit > 0 && powerLimit <= 75.0) {
				swPowerCapHealthy = true
				advisories = append(advisories, "INFO: SwPowerCap active — healthy normal envelope for 70W SFF workstation GPU")
			} else {
				advisories = append(advisories, "INFO: SwPowerCap active within configured power limit")
			}
		}

		if isBlackwell && driverMajor > 0 {
			switch {
			case driverMajor < 570:
				status = GPUHealthDriverBlocked
				dev.Enabled = false
				advisories = append(advisories, fmt.Sprintf("FAIL: Driver %s < R570 (Blackwell sm_120 requires R570+, Blender 5.3.1 CUDA 13 requires R580+)", driver))
			case driverMajor < 580:
				if status == GPUHealthHealthy {
					status = GPUHealthDriverWarning
				}
				advisories = append(advisories, fmt.Sprintf("WARN: Driver %s < R580 (OK for Blender 4.5/5.2; upgrade to R580+ for Blender 5.3.1 CUDA 13)", driver))
			default:
				advisories = append(advisories, fmt.Sprintf("OK: Driver %s satisfies R580+ CUDA 13 / Blackwell gate", driver))
			}
		}

		if hwThermal {
			if status != GPUHealthECCFault && status != GPUHealthDriverBlocked {
				status = GPUHealthThermalWarning
			}
			advisories = append(advisories, "WARN: HwThermalSlowdown active — thermal throttling detected")
		}

		if eccUncorrected > 0 {
			status = GPUHealthECCFault
			dev.Enabled = false
			advisories = append(advisories, fmt.Sprintf("FAIL: Uncorrected ECC errors detected (%d) — GPU disabled for safety", eccUncorrected))
		}

		reports = append(reports, GPUHealthReport{
			Device:                    dev,
			Status:                    status,
			IsBlackwell:               isBlackwell,
			DriverMajor:               driverMajor,
			SwPowerCapHealthyEnvelope: swPowerCapHealthy,
			FreeVRAMMeasured:          freeVRAMMeasured,
			Advisories:                advisories,
		})
	}
	return reports
}

// IsBlackwellBlockedBlenderVersion enforces the Blackwell hard gate:
// skip Blender 5.3.0 (#166913/#166795) and reject Blender < 4.4.0 (e.g. stock 4.2 LTS).
func IsBlackwellBlockedBlenderVersion(version string) (bool, string) {
	maj, min, patch, ok := parseSemverTriple(version)
	if !ok {
		return false, ""
	}
	if maj == 5 && min == 3 && patch == 0 {
		return true, "Blender 5.3.0 is blocked on Blackwell (sm_120) due to #166913/#166795; use 5.3.1+ or 5.2 LTS"
	}
	if maj < 4 || (maj == 4 && min < 4) {
		return true, fmt.Sprintf("Blender %d.%d.%d does not support Blackwell sm_120 Cycles OptiX; use 4.5 LTS, 5.2 LTS, or 5.3.1+", maj, min, patch)
	}
	return false, ""
}

func isBlackwellGPU(name, computeCap string) bool {
	low := strings.ToLower(name)
	if strings.Contains(low, "blackwell") || strings.Contains(low, "rtx 50") || strings.Contains(low, "rtx pro 4000") || strings.Contains(low, "rtx pro 6000") {
		return true
	}
	return strings.HasPrefix(computeCap, "sm_120") || computeCap == "12.0"
}

func normalizeComputeCap(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "n/a") || strings.HasPrefix(s, "[") {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "sm_") {
		return strings.ToLower(s)
	}
	if parts := strings.Split(s, "."); len(parts) == 2 {
		return "sm_" + parts[0] + parts[1]
	}
	return s
}

var semverRe = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)

func parseSemverTriple(v string) (int, int, int, bool) {
	m := semverRe.FindStringSubmatch(v)
	if len(m) < 3 {
		return 0, 0, 0, false
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	patch := 0
	if len(m) >= 4 && m[3] != "" {
		patch, _ = strconv.Atoi(m[3])
	}
	return maj, min, patch, true
}

func parseLeadingInt(s string) int {
	m := regexp.MustCompile(`^(\d+)`).FindStringSubmatch(strings.TrimSpace(s))
	if len(m) < 2 {
		return 0
	}
	v, _ := strconv.Atoi(m[1])
	return v
}

func parseFloatSafe(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "n/a") || strings.HasPrefix(s, "[") {
		return 0
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func parseFloatAsInt64(s string) int64 {
	v, _ := parseFloatAsInt64OK(s)
	return v
}

func parseFloatAsInt64OK(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "n/a") || strings.HasPrefix(s, "[") {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return int64(v), true
}

func parseInt64Safe(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "n/a") || strings.HasPrefix(s, "[") {
		return 0
	}
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}
