// SPDX-License-Identifier: Apache-2.0
package tray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

// TrayMode represents the workstation owner's top-level Worker scheduling mode.
type TrayMode string

const (
	ModeActive   TrayMode = "active"
	ModeIdleOnly TrayMode = "idle_only"
	ModeDrain    TrayMode = "drain"
	ModePaused   TrayMode = "paused"
)

const (
	// SlotsPerDay is 48 half-hour slots covering 00:00..23:59.
	SlotsPerDay = 48

	DefaultIdleThresholdSec   = 120
	DefaultVRAMReservedUserMB = 2048
	DefaultThermalLimitC      = 88.0
)

// ScheduleDays defines the canonical 7-day keys for the 7x24 half-hour ScheduleGrid.
var ScheduleDays = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

// TrayPolicy is the authoritative, locally persisted owner policy stored in tray_policy.json (mode 0600).
// Owner local policy ALWAYS overrides Manager directives.
type TrayPolicy struct {
	SchemaVersion      int                   `json:"schema_version"`
	Mode               TrayMode              `json:"mode"`
	IdleThresholdSec   int                   `json:"idle_threshold_sec"`
	ScheduleGrid       protocol.ScheduleGrid `json:"schedule_grid"`
	GPUEnabled         map[string]bool       `json:"gpu_enabled"`
	VRAMReservedUserMB int64                 `json:"vram_reserved_user_mb"`
	CPUThreadLimit     int                   `json:"cpu_thread_limit"`
	PauseOnBattery     bool                  `json:"pause_on_battery"`
	ThermalLimitC      float64               `json:"thermal_limit_c"`
	AllowAutoexec      bool                  `json:"allow_autoexec"`
	SharedMounts       map[string]string     `json:"shared_mounts,omitempty"`
	UpdatedAt          time.Time             `json:"updated_at"`
}

// DefaultScheduleGrid returns a full 7x48 ScheduleGrid with every half-hour slot enabled.
func DefaultScheduleGrid() protocol.ScheduleGrid {
	grid := make(protocol.ScheduleGrid, len(ScheduleDays))
	for _, day := range ScheduleDays {
		slots := make([]bool, SlotsPerDay)
		for i := range slots {
			slots[i] = true
		}
		grid[day] = slots
	}
	return grid
}

func defaultHostMode() TrayMode {
	if runtime.GOOS == "linux" {
		return defaultModeForSession(worker.DetectHostSystemInfo(context.Background(), 0).SessionType)
	}
	return ModeIdleOnly
}

func defaultModeForSession(session string) TrayMode {
	switch session {
	case "headless_systemd", "docker", "headless":
		return ModeActive
	default:
		return ModeIdleOnly
	}
}

// DefaultPolicy returns the safe owner-first default TrayPolicy:
// scheduled on headless Linux, idle_only on desktops, 7x24 grid enabled, 2048 MB VRAM reserve, pause on battery enabled,
// 88°C thermal ceiling, and allow_autoexec strictly false.
func DefaultPolicy() TrayPolicy {
	return TrayPolicy{
		SchemaVersion:      1,
		Mode:               defaultHostMode(),
		IdleThresholdSec:   DefaultIdleThresholdSec,
		ScheduleGrid:       DefaultScheduleGrid(),
		GPUEnabled:         map[string]bool{},
		VRAMReservedUserMB: DefaultVRAMReservedUserMB,
		CPUThreadLimit:     0, // 0 = auto (all available cores)
		PauseOnBattery:     true,
		ThermalLimitC:      DefaultThermalLimitC,
		AllowAutoexec:      false,
		SharedMounts:       map[string]string{},
		UpdatedAt:          time.Now().UTC(),
	}
}

// Normalize fills default schema values and ensures non-nil maps/grids.
func (p *TrayPolicy) Normalize() {
	if p.SchemaVersion == 0 {
		p.SchemaVersion = 1
	}
	if p.Mode == "" {
		p.Mode = defaultHostMode()
	}
	if p.IdleThresholdSec <= 0 {
		p.IdleThresholdSec = DefaultIdleThresholdSec
	}
	if len(p.ScheduleGrid) == 0 {
		p.ScheduleGrid = DefaultScheduleGrid()
	} else {
		for _, day := range ScheduleDays {
			if _, ok := p.ScheduleGrid[day]; !ok {
				slots := make([]bool, SlotsPerDay)
				for i := range slots {
					slots[i] = true
				}
				p.ScheduleGrid[day] = slots
			}
		}
	}
	if p.GPUEnabled == nil {
		p.GPUEnabled = map[string]bool{}
	}
	if p.ThermalLimitC <= 0 {
		p.ThermalLimitC = DefaultThermalLimitC
	}
	if p.SharedMounts == nil {
		p.SharedMounts = map[string]string{}
	}
}

// Validate checks mode, schedule grid dimensions, numeric bounds, and thermal ceiling.
func (p TrayPolicy) Validate() error {
	switch p.Mode {
	case ModeActive, ModeIdleOnly, ModeDrain, ModePaused:
	default:
		return fmt.Errorf("invalid tray mode %q (want active, idle_only, drain, or paused)", p.Mode)
	}
	if p.IdleThresholdSec < 1 || p.IdleThresholdSec > 86400 {
		return fmt.Errorf("idle_threshold_sec %d out of range [1, 86400]", p.IdleThresholdSec)
	}
	if p.VRAMReservedUserMB < 0 {
		return fmt.Errorf("vram_reserved_user_mb %d cannot be negative", p.VRAMReservedUserMB)
	}
	if p.CPUThreadLimit < 0 {
		return fmt.Errorf("cpu_thread_limit %d cannot be negative", p.CPUThreadLimit)
	}
	if p.ThermalLimitC < 40 || p.ThermalLimitC > 110 {
		return fmt.Errorf("thermal_limit_c %.1f out of range [40, 110]", p.ThermalLimitC)
	}
	if err := ValidateScheduleGrid(p.ScheduleGrid); err != nil {
		return err
	}
	return nil
}

// ValidateScheduleGrid validates that grid contains valid day keys ("mon".."sun")
// and each configured day has exactly 48 half-hour slots.
func ValidateScheduleGrid(grid protocol.ScheduleGrid) error {
	if len(grid) == 0 {
		return nil
	}
	allowedDays := map[string]bool{
		"mon": true, "tue": true, "wed": true, "thu": true,
		"fri": true, "sat": true, "sun": true,
	}
	for day, slots := range grid {
		if !allowedDays[day] {
			return fmt.Errorf("invalid schedule day key %q", day)
		}
		if len(slots) != SlotsPerDay {
			return fmt.Errorf("schedule day %q has %d slots, want %d", day, len(slots), SlotsPerDay)
		}
	}
	return nil
}

// HasScheduleRestrictions reports whether any half-hour slot in the 7x24 grid is disabled.
func HasScheduleRestrictions(grid protocol.ScheduleGrid) bool {
	if len(grid) == 0 {
		return false
	}
	for _, day := range ScheduleDays {
		slots, ok := grid[day]
		if !ok {
			return true
		}
		for _, allowed := range slots {
			if !allowed {
				return true
			}
		}
	}
	return false
}

// Clone returns a deep copy of TrayPolicy.
func (p TrayPolicy) Clone() TrayPolicy {
	cp := p
	cp.ScheduleGrid = cloneScheduleGrid(p.ScheduleGrid)
	cp.GPUEnabled = cloneBoolMap(p.GPUEnabled)
	cp.SharedMounts = cloneStringMap(p.SharedMounts)
	return cp
}

// EffectiveLocalOverrideMode maps TrayMode to worker.LocalPolicyEngine's LocalOverrideMode string.
func (p TrayPolicy) EffectiveLocalOverrideMode() string {
	switch p.Mode {
	case ModePaused:
		return "force_paused"
	case ModeDrain:
		return "drain"
	case ModeIdleOnly:
		return "idle_only"
	case ModeActive:
		if HasScheduleRestrictions(p.ScheduleGrid) {
			return "none"
		}
		return "force_active"
	default:
		return "idle_only"
	}
}

// EnabledGPUUUIDList returns the sorted list of enabled GPU UUIDs across knownGPUs and GPUEnabled map.
func (p TrayPolicy) EnabledGPUUUIDList(knownGPUs []protocol.GPUDeviceInfo) []string {
	seen := make(map[string]bool)
	var enabled []string
	if len(p.GPUEnabled) > 0 || len(knownGPUs) > 0 {
		enabled = []string{}
	}
	for _, g := range knownGPUs {
		if g.UUID == "" {
			continue
		}
		seen[g.UUID] = true
		if allow, explicit := p.GPUEnabled[g.UUID]; explicit {
			if allow {
				enabled = append(enabled, g.UUID)
			}
		} else if g.Enabled {
			enabled = append(enabled, g.UUID)
		}
	}
	for uuid, allow := range p.GPUEnabled {
		if seen[uuid] || uuid == "" {
			continue
		}
		if allow {
			enabled = append(enabled, uuid)
		}
	}
	sort.Strings(enabled)
	return enabled
}

// ToOwnerPolicyConfig converts TrayPolicy to worker.OwnerPolicyConfig for initializing worker.LocalPolicyEngine.
func (p TrayPolicy) ToOwnerPolicyConfig(knownGPUs []protocol.GPUDeviceInfo) worker.OwnerPolicyConfig {
	return worker.OwnerPolicyConfig{
		LocalOverrideMode:  p.EffectiveLocalOverrideMode(),
		ScheduleGrid:       cloneScheduleGrid(p.ScheduleGrid),
		IdleThresholdSec:   p.IdleThresholdSec,
		PauseOnBattery:     p.PauseOnBattery,
		MaxGPUTempC:        p.ThermalLimitC,
		VRAMReservedUserMB: p.VRAMReservedUserMB,
		CPUThreadLimit:     p.CPUThreadLimit,
		AllowAutoexec:      p.AllowAutoexec,
		EnabledGPUUUIDs:    p.EnabledGPUUUIDList(knownGPUs),
		EnabledGPUUUIDsSet: len(p.GPUEnabled) > 0 || len(knownGPUs) > 0,
		SharedMounts:       cloneStringMap(p.SharedMounts),
	}
}

// ToProtocolPolicy converts TrayPolicy into a wire-level protocol.WorkerPolicy for Manager sync.
func (p TrayPolicy) ToProtocolPolicy(status protocol.WorkerStatus, knownGPUs []protocol.GPUDeviceInfo) protocol.WorkerPolicy {
	vram := p.VRAMReservedUserMB
	cpu := p.CPUThreadLimit
	autoexec := p.AllowAutoexec
	return protocol.WorkerPolicy{
		Status:             status,
		ScheduleGrid:       cloneScheduleGrid(p.ScheduleGrid),
		LocalOverrideMode:  p.EffectiveLocalOverrideMode(),
		VRAMReservedUserMB: &vram,
		CPUThreadLimit:     &cpu,
		AllowAutoexec:      &autoexec,
		EnabledGPUUUIDs:    p.EnabledGPUUUIDList(knownGPUs),
		SharedMounts:       cloneStringMap(p.SharedMounts),
	}
}

// DefaultPolicyPath returns the canonical per-user path for tray_policy.json.
func DefaultPolicyPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "rayflock", "tray_policy.json")
}

// LoadPolicyFile loads and validates tray_policy.json. If the file does not exist,
// DefaultPolicy() is returned with existed=false and nil error.
func LoadPolicyFile(path string) (TrayPolicy, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultPolicy(), false, nil
		}
		return TrayPolicy{}, false, fmt.Errorf("read tray policy %q: %w", path, err)
	}
	p := DefaultPolicy()
	if err := json.Unmarshal(raw, &p); err != nil {
		return TrayPolicy{}, true, fmt.Errorf("decode tray policy %q: %w", path, err)
	}
	p.Normalize()
	if err := p.Validate(); err != nil {
		return TrayPolicy{}, true, fmt.Errorf("validate tray policy %q: %w", path, err)
	}
	return p, true, nil
}

// SavePolicyFile atomically persists TrayPolicy to path with strict 0600 permissions.
func SavePolicyFile(path string, p TrayPolicy) error {
	p.Normalize()
	if err := p.Validate(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create policy dir %q: %w", dir, err)
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tray policy: %w", err)
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(dir, ".tray_policy_*.tmp")
	if err != nil {
		return fmt.Errorf("create temp policy file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp policy file: %w", err)
		}
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp policy file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp policy file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp policy file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename tray policy %q: %w", path, err)
	}
	cleanupTmp = false
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o600)
	}
	return nil
}

func cloneScheduleGrid(src protocol.ScheduleGrid) protocol.ScheduleGrid {
	if src == nil {
		return nil
	}
	dst := make(protocol.ScheduleGrid, len(src))
	for k, slots := range src {
		cp := make([]bool, len(slots))
		copy(cp, slots)
		dst[k] = cp
	}
	return dst
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
