// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/BaiTian6641/RayFlock/internal/worker"
)

// DoctorCheck represents a single readiness check in `rayflock doctor`.
type DoctorCheck struct {
	Name        string `json:"name"`
	Category    string `json:"category"` // host, gpu, blackwell, wddm, uma, vulkan, blender, optix, manager
	Status      string `json:"status"`   // PASS, INFO, WARN, FAIL
	Summary     string `json:"summary"`
	Remediation string `json:"remediation,omitempty"`
}

// DoctorBlenderInfo summarizes the discovered local Blender binary and version gate outcome.
type DoctorBlenderInfo struct {
	BinaryPath    string `json:"binary_path,omitempty"`
	Version       string `json:"version,omitempty"`
	BlackwellGate string `json:"blackwell_gate"`
}

// DoctorReport is the structured JSON payload emitted by `rayflock doctor --json`.
type DoctorReport struct {
	Timestamp     time.Time                `json:"timestamp"`
	OverallStatus string                   `json:"overall_status"` // PASS, WARN, FAIL
	Host          worker.HostSystemInfo    `json:"host"`
	GPUs          []worker.GPUHealthReport `json:"gpus"`
	Blender       DoctorBlenderInfo        `json:"blender"`
	Checks        []DoctorCheck            `json:"checks"`
	BundlePath    string                   `json:"bundle_path,omitempty"`
}

type doctorOptions struct {
	BlenderBinary        string
	CheckBlenderVersion  string
	SimulateBlackwell    bool
	SimulatedNvidiaCSV   string
	BundleOutPath        string
	Conn                 clientConnOpts
}

func newDoctorCmd() *cobra.Command {
	var opts doctorOptions
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose local host, GPU/Blackwell/WDDM/UMA/Vulkan/Blender readiness and optionally download Manager diagnostics bundle",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			report, err := runDoctor(ctx, opts)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), report)
			}
			printDoctorReport(cmd.OutOrStdout(), report)
			return nil
		},
	}

	addConnFlags(cmd, &opts.Conn)
	cmd.Flags().StringVar(&opts.BlenderBinary, "blender", "", "Path to Blender executable to inspect")
	cmd.Flags().StringVar(&opts.CheckBlenderVersion, "check-blender-version", "", "Evaluate Blender version compatibility gate against an explicit version string (e.g. 5.3.0, 4.2.5, 5.3.1)")
	cmd.Flags().BoolVar(&opts.SimulateBlackwell, "simulate-blackwell", false, "Force Blackwell sm_120 gate checks even on non-Blackwell hosts")
	cmd.Flags().StringVar(&opts.BundleOutPath, "bundle-out", "", "Download redacted Manager /api/v1/diagnostics/bundle to this .tar.gz path")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output structured diagnostics report as JSON")
	return cmd
}

func runDoctor(ctx context.Context, opts doctorOptions) (DoctorReport, error) {
	host := worker.DetectHostSystemInfo(ctx, 2048)
	report := DoctorReport{
		Timestamp: time.Now().UTC(),
		Host:      host,
	}

	// 1. Host & OS Session checks.
	report.Checks = append(report.Checks, DoctorCheck{
		Name:     "host_platform",
		Category: "host",
		Status:   "PASS",
		Summary:  fmt.Sprintf("%s/%s · %d CPU cores · %d MB RAM · session=%s", host.OS, host.Arch, host.CPUCores, host.SystemRAMMB, host.SessionType),
	})

	if host.OS == "windows" {
		if host.IsSession0 {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        "windows_session0",
				Category:    "host",
				Status:      "WARN",
				Summary:     "Running in Windows Session 0 service context — EEVEE/Vulkan will be masked to Cycles-only",
				Remediation: "Run RayFlock Worker via User-Session Tray Agent (Session 1+) for full EEVEE & idle detection",
			})
		} else {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "windows_session",
				Category: "host",
				Status:   "PASS",
				Summary:  fmt.Sprintf("Interactive Windows user session (Session %d) supports Cycles + EEVEE + GetLastInputInfo", host.SessionID),
			})
		}
		report.Checks = append(report.Checks, inspectWDDMTdrDelay())
	}

	if host.OS == "darwin" {
		umaStatus := "PASS"
		umaRem := ""
		switch host.UMAPressure {
		case worker.UMAPressureWarn:
			umaStatus = "WARN"
			umaRem = "Close memory-heavy local apps or raise vram_reserved_user_mb"
		case worker.UMAPressureCritical:
			umaStatus = "FAIL"
			umaRem = "Apple Silicon UMA memory pressure critical — circuit breaker will pause tasks"
		}
		report.Checks = append(report.Checks, DoctorCheck{
			Name:        "macos_uma_budget",
			Category:    "uma",
			Status:      umaStatus,
			Summary:     fmt.Sprintf("UnifiedMemory=%v · AdmissionBudget=%d MB (70%% conservative) · Pressure=%s", host.UnifiedMemory, host.AdmissionBudgetMB, host.UMAPressure),
			Remediation: umaRem,
		})
		if _, err := os.Stat("/usr/bin/caffeinate"); err == nil {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "macos_sleep_assertion",
				Category: "host",
				Status:   "PASS",
				Summary:  "/usr/bin/caffeinate available for lease-scoped sleep prevention (-i -s -w)",
			})
		}
	}

	if host.OS == "linux" {
		if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        "linux_headless_display",
				Category:    "vulkan",
				Status:      "INFO",
				Summary:     "DISPLAY/WAYLAND_DISPLAY set in current shell; Worker subprocess supervisor will scrub them automatically",
			})
		} else {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "linux_headless_display",
				Category: "vulkan",
				Status:   "PASS",
				Summary:  "Headless environment clean (DISPLAY and WAYLAND_DISPLAY unset)",
			})
		}

		vkDisable := os.Getenv("VK_LOADER_DRIVERS_DISABLE")
		if strings.Contains(vkDisable, "lavapipe") && strings.Contains(vkDisable, "swrast") {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "linux_vulkan_sw_guard",
				Category: "vulkan",
				Status:   "PASS",
				Summary:  "VK_LOADER_DRIVERS_DISABLE already blocks software rasterizers (" + vkDisable + ")",
			})
		} else {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        "linux_vulkan_sw_guard",
				Category:    "vulkan",
				Status:      "INFO",
				Summary:     "Worker will inject VK_LOADER_DRIVERS_DISABLE=" + worker.LinuxVulkanDisableSWDrivers + " and enforce exit 78 on software rasterizer",
			})
		}

		if host.SessionType == "docker" {
			caps := os.Getenv("NVIDIA_DRIVER_CAPABILITIES")
			if strings.Contains(caps, "compute") && strings.Contains(caps, "utility") && strings.Contains(caps, "graphics") {
				report.Checks = append(report.Checks, DoctorCheck{
					Name:     "docker_nvidia_capabilities",
					Category: "vulkan",
					Status:   "PASS",
					Summary:  "NVIDIA_DRIVER_CAPABILITIES=" + caps,
				})
			} else {
				report.Checks = append(report.Checks, DoctorCheck{
					Name:        "docker_nvidia_capabilities",
					Category:    "vulkan",
					Status:      "WARN",
					Summary:     fmt.Sprintf("Docker NVIDIA_DRIVER_CAPABILITIES=%q missing compute,utility,graphics", caps),
					Remediation: "Set NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics for Cycles + EEVEE Vulkan",
				})
			}
		}
	}

	// 2. GPU & Blackwell / ECC / SwPowerCap / Thermal telemetry checks.
	tel := worker.NewTelemetryCollector(worker.TelemetryConfig{})
	var gpuReports []worker.GPUHealthReport
	if opts.SimulatedNvidiaCSV != "" {
		gpuReports = worker.ParseNvidiaSMICSV(opts.SimulatedNvidiaCSV, []string{
			"name", "uuid", "driver_version", "memory.total", "memory.free",
			"power.draw", "power.limit", "clocks_event_reasons.sw_power_cap",
			"clocks_event_reasons.hw_thermal_slowdown",
			"ecc.errors.uncorrected.aggregate.total", "temperature.gpu", "compute_cap",
		})
	} else {
		gpuReports, _ = tel.QueryGPUs(ctx)
	}
	report.GPUs = gpuReports

	hasBlackwell := opts.SimulateBlackwell
	hasNvidia := false
	if len(gpuReports) == 0 {
		report.Checks = append(report.Checks, DoctorCheck{
			Name:        "gpu_discovery",
			Category:    "gpu",
			Status:      "WARN",
			Summary:     "No NVIDIA (nvidia-smi), AMD (ROCm/DRM), Intel Arc (Xe/DRM), or Apple Silicon Metal GPU detected on host",
			Remediation: "Install NVIDIA R580+ drivers (Blackwell), AMD ROCm/amdgpu, Intel Xe + oneapi-level-zero, or run on Apple Silicon",
		})
	}
	for i, gr := range gpuReports {
		if gr.IsBlackwell {
			hasBlackwell = true
		}
		if strings.EqualFold(gr.Device.Vendor, "NVIDIA") {
			hasNvidia = true
		}
		prefix := fmt.Sprintf("gpu_%d", i)

		switch gr.Status {
		case worker.GPUHealthHealthy:
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     prefix + "_health",
				Category: "gpu",
				Status:   "PASS",
				Summary:  fmt.Sprintf("%s (%s, %d MB VRAM, driver=%s, %.0f°C)", gr.Device.Name, gr.Device.Backend, gr.Device.TotalVRAMMB, gr.Device.DriverVersion, gr.Device.TemperatureC),
			})
		case worker.GPUHealthDriverWarning:
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        prefix + "_driver",
				Category:    "blackwell",
				Status:      "WARN",
				Summary:     fmt.Sprintf("%s driver %s < R580 (OK for Blender 4.5/5.2; R580+ required for Blender 5.3.1 CUDA 13)", gr.Device.Name, gr.Device.DriverVersion),
				Remediation: "Upgrade NVIDIA driver to R580+ for Blender 5.3.1 CUDA 13 support",
			})
		case worker.GPUHealthDriverBlocked:
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        prefix + "_driver",
				Category:    "blackwell",
				Status:      "FAIL",
				Summary:     fmt.Sprintf("%s driver %s < R570 — Blackwell sm_120 blocked", gr.Device.Name, gr.Device.DriverVersion),
				Remediation: "Upgrade NVIDIA driver to R580+ (minimum R570)",
			})
		case worker.GPUHealthThermalWarning:
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        prefix + "_thermal",
				Category:    "gpu",
				Status:      "WARN",
				Summary:     fmt.Sprintf("%s HwThermalSlowdown active (%.1f°C)", gr.Device.Name, gr.Device.TemperatureC),
				Remediation: "Check workstation airflow/cooling; thermal throttling active",
			})
		case worker.GPUHealthECCFault:
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        prefix + "_ecc",
				Category:    "blackwell",
				Status:      "FAIL",
				Summary:     fmt.Sprintf("%s reported %d uncorrected ECC errors — GPU disabled", gr.Device.Name, gr.Device.ECCUncorrectedErrors),
				Remediation: "Reset/drain node and inspect GPU VRAM ECC health immediately",
			})
		}

		// Explicitly classify 70W SwPowerCap on Blackwell SFF as healthy PASS envelope (NOT a warning!).
		if gr.Device.SwPowerCapActive {
			summary := fmt.Sprintf("%s SwPowerCap active (%.1fW / %.1fW) — healthy normal power envelope", gr.Device.Name, gr.Device.PowerDrawW, gr.Device.PowerLimitW)
			if gr.SwPowerCapHealthyEnvelope {
				summary = fmt.Sprintf("%s 70W SFF SwPowerCap active (%.1fW / %.1fW) — healthy normal Blackwell envelope", gr.Device.Name, gr.Device.PowerDrawW, gr.Device.PowerLimitW)
			}
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     prefix + "_sw_power_cap",
				Category: "blackwell",
				Status:   "PASS",
				Summary:  summary,
			})
		}
	}

	// 3. OptiX persistent cache directory readiness.
	if hasNvidia || hasBlackwell {
		if cacheDir, err := tel.EnsureOptiXCacheDir(); err == nil {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "optix_cache",
				Category: "optix",
				Status:   "PASS",
				Summary:  "Persistent OPTIX_CACHE_PATH writable: " + cacheDir,
			})
		} else {
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        "optix_cache",
				Category:    "optix",
				Status:      "WARN",
				Summary:     "Unable to prepare OPTIX_CACHE_PATH: " + err.Error(),
				Remediation: "Ensure cache directory is writable to avoid repeated 10-min Blackwell PTX JIT compiles",
			})
		}
	}

	// 4. Blender binary & Blackwell hard version gate (5.3.0 & 4.2 blocked on Blackwell!).
	blenderBin := opts.BlenderBinary
	blenderVer := strings.TrimSpace(opts.CheckBlenderVersion)
	if blenderVer == "" {
		if blenderBin == "" {
			blenderBin = discoverLocalBlenderBinary()
		}
		if blenderBin != "" {
			blenderVer = queryBlenderVersion(ctx, blenderBin)
		}
	}
	report.Blender.BinaryPath = blenderBin
	report.Blender.Version = blenderVer

	if blenderVer == "" {
		report.Blender.BlackwellGate = "not_checked"
		report.Checks = append(report.Checks, DoctorCheck{
			Name:        "blender_binary",
			Category:    "blender",
			Status:      "WARN",
			Summary:     "Blender executable not found in PATH or standard install locations",
			Remediation: "Install Blender 5.3.1+, 5.2 LTS, or 4.5 LTS and pass --blender <path>",
		})
	} else {
		blocked, reason := worker.IsBlackwellBlockedBlenderVersion(blenderVer)
		if blocked && hasBlackwell {
			report.Blender.BlackwellGate = "BLOCKED: " + reason
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        "blender_blackwell_gate",
				Category:    "blackwell",
				Status:      "FAIL",
				Summary:     fmt.Sprintf("Blender %s BLOCKED on Blackwell sm_120: %s", blenderVer, reason),
				Remediation: "Install Blender 5.3.1+, 5.2 LTS, or 4.5 LTS (skip 5.3.0 #166913/#166795 and 4.2 LTS on Blackwell)",
			})
		} else if blocked {
			report.Blender.BlackwellGate = "WARN_IF_BLACKWELL: " + reason
			report.Checks = append(report.Checks, DoctorCheck{
				Name:        "blender_version",
				Category:    "blender",
				Status:      "WARN",
				Summary:     fmt.Sprintf("Blender %s detected (note: blocked on Blackwell GPUs — %s)", blenderVer, reason),
				Remediation: "Use Blender 5.3.1+, 5.2 LTS, or 4.5 LTS across heterogeneous Blackwell clusters",
			})
		} else {
			report.Blender.BlackwellGate = "PASS"
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "blender_version",
				Category: "blender",
				Status:   "PASS",
				Summary:  fmt.Sprintf("Blender %s passes Blackwell/RayFlock compatibility gate (%s)", blenderVer, blenderBin),
			})
		}
	}

	// 5. Optional Manager health & redacted diagnostics bundle download (.tar.gz).
	hasManager := strings.TrimSpace(opts.Conn.ManagerURL) != "" || strings.TrimSpace(os.Getenv("RAYFLOCK_MANAGER")) != ""
	if opts.BundleOutPath != "" || hasManager {
		baseURL, tlsFP, merr := opts.Conn.resolveManagerURL(ctx)
		if merr != nil {
			if opts.BundleOutPath != "" {
				return report, fmt.Errorf("download diagnostics bundle: %w", merr)
			}
			report.Checks = append(report.Checks, DoctorCheck{
				Name:     "manager_reachability",
				Category: "manager",
				Status:   "WARN",
				Summary:  "Manager not resolved: " + merr.Error(),
			})
		} else {
			hc, err := opts.Conn.httpClient(baseURL, tlsFP, 60*time.Second)
			if err != nil {
				return report, err
			}
			tok := opts.Conn.resolveToken()
			if _, _, herr := doJSONRequest(ctx, hc, baseURL, tok, http.MethodGet, "/api/v1/health", nil, nil); herr != nil {
				report.Checks = append(report.Checks, DoctorCheck{
					Name:        "manager_reachability",
					Category:    "manager",
					Status:      "FAIL",
					Summary:     fmt.Sprintf("Manager %s health check failed: %v", baseURL, herr),
					Remediation: "Verify Manager is running, firewall allows port 8443, and TLS fingerprint matches",
				})
				if opts.BundleOutPath != "" {
					return report, fmt.Errorf("manager unreachable for bundle download: %w", herr)
				}
			} else {
				report.Checks = append(report.Checks, DoctorCheck{
					Name:     "manager_reachability",
					Category: "manager",
					Status:   "PASS",
					Summary:  fmt.Sprintf("Manager %s /api/v1/health reachable", baseURL),
				})
				if opts.BundleOutPath != "" {
					if err := downloadDiagnosticsBundle(ctx, hc, baseURL, tok, opts.BundleOutPath); err != nil {
						return report, fmt.Errorf("download diagnostics bundle: %w", err)
					}
					report.BundlePath = opts.BundleOutPath
					report.Checks = append(report.Checks, DoctorCheck{
						Name:     "diagnostics_bundle",
						Category: "manager",
						Status:   "PASS",
						Summary:  "Downloaded redacted Manager diagnostics bundle -> " + opts.BundleOutPath,
					})
				}
			}
		}
	}

	report.OverallStatus = computeOverallDoctorStatus(report.Checks)
	return report, nil
}

func computeOverallDoctorStatus(checks []DoctorCheck) string {
	overall := "PASS"
	for _, c := range checks {
		if c.Status == "FAIL" {
			return "FAIL"
		}
		if c.Status == "WARN" {
			overall = "WARN"
		}
	}
	return overall
}

func downloadDiagnosticsBundle(ctx context.Context, hc *http.Client, baseURL, token, destPath string) error {
	u := strings.TrimRight(baseURL, "/") + "/api/v1/diagnostics/bundle"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	f, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(f, resp.Body)
	return err
}

func discoverLocalBlenderBinary() string {
	if p, err := exec.LookPath("blender"); err == nil {
		return p
	}
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{
			"/Applications/Blender.app/Contents/MacOS/Blender",
			filepath.Join(os.Getenv("HOME"), "Applications", "Blender.app", "Contents", "MacOS", "Blender"),
		}
	case "windows":
		candidates = []string{
			`C:\Program Files\Blender Foundation\Blender 5.3\blender.exe`,
			`C:\Program Files\Blender Foundation\Blender 5.2\blender.exe`,
			`C:\Program Files\Blender Foundation\Blender 4.5\blender.exe`,
		}
	default:
		candidates = []string{"/usr/local/bin/blender", "/usr/bin/blender", "/snap/bin/blender"}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

var blenderVersionRe = regexp.MustCompile(`Blender\s+(\d+\.\d+(?:\.\d+)?)`)

func queryBlenderVersion(ctx context.Context, binary string) string {
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(qctx, binary, "--version").Output()
	if err != nil {
		return ""
	}
	if m := blenderVersionRe.FindStringSubmatch(string(out)); len(m) >= 2 {
		return m[1]
	}
	return ""
}

func printDoctorReport(w io.Writer, r DoctorReport) {
	_, _ = fmt.Fprintf(w, "RayFlock Doctor — Overall: %s\n", r.OverallStatus)
	_, _ = fmt.Fprintf(w, "Host: %s (%s/%s, %d cores, %d MB RAM, session=%s)\n\n",
		r.Host.Hostname, r.Host.OS, r.Host.Arch, r.Host.CPUCores, r.Host.SystemRAMMB, r.Host.SessionType)
	for _, c := range r.Checks {
		_, _ = fmt.Fprintf(w, "  [%-4s] %-26s %s\n", c.Status, c.Name, c.Summary)
		if c.Remediation != "" {
			_, _ = fmt.Fprintf(w, "         -> %s\n", c.Remediation)
		}
	}
	if r.BundlePath != "" {
		_, _ = fmt.Fprintf(w, "\nDiagnostics bundle saved to: %s\n", r.BundlePath)
	}
}
