// SPDX-License-Identifier: Apache-2.0
package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

func TestPolicyPersistenceAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tray_policy.json")

	// Missing file loads safe defaults: idle_only + allow_autoexec=false.
	def, existed, err := LoadPolicyFile(path)
	if err != nil {
		t.Fatalf("LoadPolicyFile missing: %v", err)
	}
	if existed {
		t.Fatalf("expected existed=false for missing file")
	}
	if def.Mode != defaultHostMode() {
		t.Fatalf("default mode = %q, want %q", def.Mode, defaultHostMode())
	}
	if def.AllowAutoexec {
		t.Fatalf("default AllowAutoexec must be false")
	}
	if len(def.ScheduleGrid) != 7 || len(def.ScheduleGrid["mon"]) != SlotsPerDay {
		t.Fatalf("expected 7x48 default schedule grid")
	}

	// Customize and persist.
	def.Mode = ModeActive
	def.VRAMReservedUserMB = 4096
	def.CPUThreadLimit = 12
	def.ThermalLimitC = 82.0
	def.PauseOnBattery = false
	def.AllowAutoexec = true
	def.GPUEnabled["GPU-blackwell-0"] = true
	def.GPUEnabled["GPU-igpu-1"] = false
	def.ScheduleGrid["fri"][20] = false

	if err := SavePolicyFile(path, def); err != nil {
		t.Fatalf("SavePolicyFile: %v", err)
	}

	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat persisted policy: %v", err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("tray_policy.json permissions = %04o, want 0600", perm)
		}
	}

	reloaded, existed, err := LoadPolicyFile(path)
	if err != nil {
		t.Fatalf("reload LoadPolicyFile: %v", err)
	}
	if !existed {
		t.Fatalf("expected existed=true after save")
	}
	if reloaded.Mode != ModeActive || reloaded.VRAMReservedUserMB != 4096 || reloaded.CPUThreadLimit != 12 {
		t.Fatalf("reloaded fields mismatch: %+v", reloaded)
	}
	if reloaded.ThermalLimitC != 82.0 || reloaded.PauseOnBattery != false || !reloaded.AllowAutoexec {
		t.Fatalf("reloaded safety flags mismatch: %+v", reloaded)
	}
	if reloaded.ScheduleGrid["fri"][20] {
		t.Fatalf("expected fri slot 20 to persist as false")
	}
	if reloaded.GPUEnabled["GPU-igpu-1"] != false || reloaded.GPUEnabled["GPU-blackwell-0"] != true {
		t.Fatalf("reloaded GPUEnabled mismatch: %+v", reloaded.GPUEnabled)
	}

	// Invalid policy cases must be rejected.
	bad := DefaultPolicy()
	bad.Mode = "bogus"
	if err := bad.Validate(); err == nil {
		t.Errorf("expected invalid mode error")
	}
	bad = DefaultPolicy()
	bad.ScheduleGrid["mon"] = make([]bool, 10)
	if err := bad.Validate(); err == nil {
		t.Errorf("expected invalid schedule slot count error")
	}
	bad = DefaultPolicy()
	bad.VRAMReservedUserMB = -1
	if err := bad.Validate(); err == nil {
		t.Errorf("expected negative VRAM error")
	}
}

func TestOwnerPolicyAlwaysOverridesManager(t *testing.T) {
	ctx := context.Background()
	policyPath := filepath.Join(t.TempDir(), "tray_policy.json")

	engine := worker.NewLocalPolicyEngine(worker.OwnerPolicyConfig{})
	ctrl, err := NewTrayController(TrayControllerConfig{
		WorkerID:     "wrk-owner-1",
		PolicyPath:   policyPath,
		PolicyEngine: engine,
		KnownGPUs: []protocol.GPUDeviceInfo{
			{UUID: "GPU-1", Name: "RTX PRO 4000 Blackwell", Enabled: true},
			{UUID: "GPU-2", Name: "Secondary GPU", Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("NewTrayController: %v", err)
	}

	// Owner sets strict local policy: paused, VRAM reserve 6144 MB, CPU threads 6, GPU-2 off, autoexec off.
	vram := int64(6144)
	cpu := 6
	autoexecOff := false
	paused := ModePaused
	if _, err := ctrl.UpdatePolicy(ctx, TrayPolicyPatch{
		Mode:               &paused,
		VRAMReservedUserMB: &vram,
		CPUThreadLimit:     &cpu,
		AllowAutoexec:      &autoexecOff,
		GPUEnabled:         map[string]bool{"GPU-1": true, "GPU-2": false},
	}); err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}

	// Manager attempts to override with active mode, autoexec=true, 0 VRAM reserve, 64 threads.
	zeroVRAM := int64(0)
	maxCPU := 64
	enableAutoexec := true
	applied := ctrl.ApplyManagerPolicy(protocol.WorkerPolicy{
		Status:             protocol.WorkerReady,
		LocalOverrideMode:  "force_active",
		VRAMReservedUserMB: &zeroVRAM,
		CPUThreadLimit:     &maxCPU,
		AllowAutoexec:      &enableAutoexec,
		EnabledGPUUUIDs:    []string{"GPU-1", "GPU-2"},
	})
	if applied {
		t.Fatalf("expected ApplyManagerPolicy to return false (owner local policy always wins)")
	}

	pol := ctrl.Policy()
	if pol.Mode != ModePaused {
		t.Fatalf("owner mode overridden by Manager: got %q, want %q", pol.Mode, ModePaused)
	}
	if pol.VRAMReservedUserMB != 6144 || pol.CPUThreadLimit != 6 || pol.AllowAutoexec {
		t.Fatalf("owner guardrails overridden by Manager: %+v", pol)
	}
	if pol.GPUEnabled["GPU-2"] {
		t.Fatalf("owner GPU-2 disable toggle overridden by Manager")
	}

	// Bridged worker.LocalPolicyEngine must also reflect owner's force_paused & guardrails.
	engCfg := engine.Config()
	if engCfg.LocalOverrideMode != "force_paused" {
		t.Fatalf("engine LocalOverrideMode = %q, want force_paused", engCfg.LocalOverrideMode)
	}
	if engCfg.VRAMReservedUserMB != 6144 || engCfg.CPUThreadLimit != 6 || engCfg.AllowAutoexec {
		t.Fatalf("engine config mismatch after Manager override attempt: %+v", engCfg)
	}
}

func TestIdleOnlyYieldAndDrainModes(t *testing.T) {
	ctx := context.Background()
	engine := worker.NewLocalPolicyEngine(worker.OwnerPolicyConfig{})
	ctrl, err := NewTrayController(TrayControllerConfig{
		WorkerID:     "wrk-idle-1",
		PolicyEngine: engine,
	})
	if err != nil {
		t.Fatalf("NewTrayController: %v", err)
	}

	if _, err := ctrl.SetMode(ctx, ModeIdleOnly); err != nil {
		t.Fatal(err)
	}
	// Idle-only mode (threshold 120s).
	// User moves mouse (IdleSeconds=2) while task is active -> immediate USER_YIELD with 0-strike!
	activeSnap := worker.PolicySnapshot{
		Now:         time.Date(2026, 4, 15, 14, 0, 0, 0, time.UTC),
		ProbedOK:    true,
		ActiveTasks: 1,
		IdleSeconds: 2,
	}
	dec := ctrl.Evaluate(activeSnap)
	if dec.Status != protocol.WorkerIdlePaused || !dec.YieldActiveTask || dec.YieldErrorClass != protocol.ErrClassUserYield || !dec.YieldNoStrike {
		t.Fatalf("idle_only user-active decision mismatch: %+v", dec)
	}
	// Verify bridged LocalPolicyEngine agrees identically.
	engDec := engine.Evaluate(activeSnap)
	if !engDec.YieldActiveTask || engDec.YieldErrorClass != protocol.ErrClassUserYield || !engDec.YieldNoStrike {
		t.Fatalf("bridged LocalPolicyEngine decision mismatch: %+v", engDec)
	}

	// Once user is idle >= 120s, worker accepts tasks.
	idleSnap := activeSnap
	idleSnap.IdleSeconds = 180
	dec = ctrl.Evaluate(idleSnap)
	if dec.Status != protocol.WorkerReady || !dec.CanAcceptTasks || dec.YieldActiveTask {
		t.Fatalf("idle_only user-idle decision mismatch: %+v", dec)
	}

	// Drain mode: finishes active task without yielding, then enters WorkerDrained.
	if _, err := ctrl.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	drainBusy := ctrl.Evaluate(worker.PolicySnapshot{ProbedOK: true, ActiveTasks: 1})
	if drainBusy.Status != protocol.WorkerDraining || drainBusy.CanAcceptTasks || drainBusy.YieldActiveTask {
		t.Fatalf("drain busy decision mismatch: %+v", drainBusy)
	}
	drainDone := ctrl.Evaluate(worker.PolicySnapshot{ProbedOK: true, ActiveTasks: 0})
	if drainDone.Status != protocol.WorkerDrained || drainDone.CanAcceptTasks {
		t.Fatalf("drain idle decision mismatch: %+v", drainDone)
	}

	// Pause mode: immediately yields active task with USER_YIELD 0-strike.
	if _, err := ctrl.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	pauseDec := ctrl.Evaluate(worker.PolicySnapshot{ProbedOK: true, ActiveTasks: 1})
	if pauseDec.Status != protocol.WorkerIdlePaused || !pauseDec.YieldActiveTask || pauseDec.YieldErrorClass != protocol.ErrClassUserYield || !pauseDec.YieldNoStrike {
		t.Fatalf("pause decision mismatch: %+v", pauseDec)
	}

	// Resume back to active.
	if _, err := ctrl.Resume(ctx, ModeActive); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	resDec := ctrl.Evaluate(worker.PolicySnapshot{ProbedOK: true, ActiveTasks: 0, Now: activeSnap.Now})
	if resDec.Status != protocol.WorkerReady || !resDec.CanAcceptTasks {
		t.Fatalf("resume decision mismatch: %+v", resDec)
	}
}

func TestScheduleGridBatteryThermalAndGPUControls(t *testing.T) {
	ctx := context.Background()
	ctrl, err := NewTrayController(TrayControllerConfig{
		WorkerID: "wrk-sched-1",
		KnownGPUs: []protocol.GPUDeviceInfo{
			{
				UUID:              "GPU-bw-0",
				Name:              "NVIDIA RTX PRO 4000 Blackwell SFF",
				Backend:           "OPTIX",
				PowerLimitW:       70,
				PowerDrawW:        69.5,
				TemperatureC:      67.0,
				SwPowerCapActive:  true, // 70W SwPowerCap is healthy normal envelope!
				HwThermalSlowdown: false,
				Enabled:           true,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewTrayController: %v", err)
	}
	if _, err := ctrl.SetMode(ctx, ModeActive); err != nil {
		t.Fatalf("SetMode active: %v", err)
	}

	// Disable Wednesday 14:30-15:00 (slot 29 = 14*2 + 1).
	if _, err := ctrl.SetScheduleSlot(ctx, "wed", 29, false); err != nil {
		t.Fatalf("SetScheduleSlot: %v", err)
	}

	// 2026-04-15 is a Wednesday.
	wedBlocked := time.Date(2026, 4, 15, 14, 35, 0, 0, time.UTC)
	wedAllowed := time.Date(2026, 4, 15, 15, 05, 0, 0, time.UTC)

	blockedDec := ctrl.Evaluate(worker.PolicySnapshot{Now: wedBlocked, ProbedOK: true, ActiveTasks: 1})
	if blockedDec.Status != protocol.WorkerIdlePaused || !blockedDec.YieldActiveTask || !blockedDec.YieldNoStrike {
		t.Fatalf("expected schedule-blocked yield at wed 14:35, got %+v", blockedDec)
	}

	// At wed 15:05 with Blackwell 70W SwPowerCap active at 67C -> MUST stay healthy WorkerReady!
	bwGPU := protocol.GPUDeviceInfo{
		UUID:             "GPU-bw-0",
		Name:             "NVIDIA RTX PRO 4000 Blackwell SFF",
		TemperatureC:     67.0,
		SwPowerCapActive: true,
		Enabled:          true,
	}
	allowedDec := ctrl.Evaluate(worker.PolicySnapshot{
		Now:        wedAllowed,
		ProbedOK:   true,
		GPUDevices: []protocol.GPUDeviceInfo{bwGPU},
	})
	if allowedDec.Status != protocol.WorkerReady || !allowedDec.CanAcceptTasks {
		t.Fatalf("expected Blackwell 70W SwPowerCap at wed 15:05 to stay ready, got %+v", allowedDec)
	}

	// Exceeding thermal ceiling pauses admission.
	hotGPU := bwGPU
	hotGPU.TemperatureC = 90.0
	hotDec := ctrl.Evaluate(worker.PolicySnapshot{
		Now:        wedAllowed,
		ProbedOK:   true,
		GPUDevices: []protocol.GPUDeviceInfo{hotGPU},
	})
	if hotDec.Status != protocol.WorkerIdlePaused || hotDec.CanAcceptTasks {
		t.Fatalf("expected thermal ceiling pause at 90C, got %+v", hotDec)
	}

	// Laptop battery pause yields with USER_YIELD 0-strike.
	battDec := ctrl.Evaluate(worker.PolicySnapshot{
		Now:         wedAllowed,
		ProbedOK:    true,
		ActiveTasks: 1,
		OnBattery:   true,
	})
	if battDec.Status != protocol.WorkerIdlePaused || !battDec.YieldActiveTask || battDec.YieldErrorClass != protocol.ErrClassUserYield || !battDec.YieldNoStrike {
		t.Fatalf("expected battery pause yield, got %+v", battDec)
	}

	// Disabling GPU UUID removes it from enabled list and skips thermal checks on that disabled GPU.
	if _, err := ctrl.ToggleGPU(ctx, "GPU-bw-0", false); err != nil {
		t.Fatalf("ToggleGPU: %v", err)
	}
	if enabled := ctrl.Policy().EnabledGPUUUIDList([]protocol.GPUDeviceInfo{bwGPU}); len(enabled) != 0 {
		t.Fatalf("expected 0 enabled GPUs after toggle off, got %v", enabled)
	}
	disabledHotDec := ctrl.Evaluate(worker.PolicySnapshot{
		Now:        wedAllowed,
		ProbedOK:   true,
		GPUDevices: []protocol.GPUDeviceInfo{hotGPU},
	})
	if disabledHotDec.Status != protocol.WorkerReady {
		t.Fatalf("disabled GPU should not trigger thermal pause: %+v", disabledHotDec)
	}
}

func TestManagerPolicySync(t *testing.T) {
	var mu sync.Mutex
	var receivedAuth string
	var receivedPath string
	var receivedPol protocol.WorkerPolicy

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		receivedAuth = r.Header.Get("Authorization")
		receivedPath = r.URL.Path
		receivedPol = protocol.WorkerPolicy{}
		if err := json.NewDecoder(r.Body).Decode(&receivedPol); err != nil {
			t.Error(err)
		}
		if r.Method != http.MethodPut || receivedPol.ScheduleGrid != nil || receivedPol.SharedMounts != nil {
			t.Errorf("worker policy contains restricted fields: %+v", receivedPol)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	client := srv.Client()

	ctrl, err := NewTrayController(TrayControllerConfig{
		WorkerID:     "wrk-blackwell-01",
		ManagerURL:   srv.URL,
		HTTPClient:   client,
		ManagerToken: "rf_wrk_testtoken12345678",
		KnownGPUs: []protocol.GPUDeviceInfo{
			{UUID: "GPU-bw-01", Name: "RTX PRO 4000 Blackwell", Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("NewTrayController: %v", err)
	}

	vram := int64(3072)
	cpu := 16
	if _, err := ctrl.UpdatePolicy(context.Background(), TrayPolicyPatch{
		VRAMReservedUserMB: &vram,
		CPUThreadLimit:     &cpu,
		SharedMounts:       map[string]string{"private": t.TempDir()},
	}); err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}

	mu.Lock()
	if receivedPath != "/api/v1/nodes/wrk-blackwell-01/policy" {
		t.Fatalf("sync path = %q, want /api/v1/nodes/wrk-blackwell-01/policy", receivedPath)
	}
	if receivedAuth != "Bearer rf_wrk_testtoken12345678" {
		t.Fatalf("sync auth = %q", receivedAuth)
	}
	if receivedPol.VRAMReservedUserMB == nil || *receivedPol.VRAMReservedUserMB != 3072 {
		t.Fatalf("sync VRAMReservedUserMB = %v, want 3072", receivedPol.VRAMReservedUserMB)
	}
	if receivedPol.CPUThreadLimit == nil || *receivedPol.CPUThreadLimit != 16 {
		t.Fatalf("sync CPUThreadLimit = %v, want 16", receivedPol.CPUThreadLimit)
	}
	if receivedPol.AllowAutoexec == nil || *receivedPol.AllowAutoexec != false {
		t.Fatalf("sync AllowAutoexec must default to false")
	}
	if len(receivedPol.EnabledGPUUUIDs) != 1 || receivedPol.EnabledGPUUUIDs[0] != "GPU-bw-01" {
		t.Fatalf("sync EnabledGPUUUIDs = %v", receivedPol.EnabledGPUUUIDs)
	}
	mu.Unlock()
	if _, err := ctrl.ToggleGPU(t.Context(), "GPU-bw-01", false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if receivedPol.EnabledGPUUUIDs == nil || len(receivedPol.EnabledGPUUUIDs) != 0 {
		t.Fatalf("expected explicit empty allowlist, got %#v", receivedPol.EnabledGPUUUIDs)
	}

	snap := ctrl.Snapshot(context.Background())
	if !snap.ManagerSync.Enabled || !snap.ManagerSync.Synced || snap.ManagerSync.LastError != "" {
		t.Fatalf("unexpected ManagerSync status: %+v", snap.ManagerSync)
	}
}

func TestTrayHTTPServerAndConcurrency(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "tray_policy.json")
	ctrl, err := NewTrayController(TrayControllerConfig{
		WorkerID:   "wrk-ui-1",
		PolicyPath: policyPath,
		KnownGPUs: []protocol.GPUDeviceInfo{
			{UUID: "GPU-ui-0", Name: "RTX PRO 4000 Blackwell", TotalVRAMMB: 24576, FreeVRAMMB: 22000, Enabled: true},
		},
		IdleSecondsFunc: func(context.Context) int { return 300 },
		OnBatteryFunc:   func(context.Context) bool { return false },
		ActiveTasksFunc: func() int { return 1 },
	})
	if err != nil {
		t.Fatalf("NewTrayController: %v", err)
	}

	// Must refuse non-loopback bind.
	if _, err := NewTrayServer(ctrl, TrayServerConfig{ListenAddr: "0.0.0.0:8445"}); err == nil {
		t.Fatalf("expected non-loopback listen address to be rejected")
	}

	const apiToken = "rf_tray_secret_token"
	srv, err := NewTrayServer(ctrl, TrayServerConfig{
		ListenAddr: "127.0.0.1:0",
		APIToken:   apiToken,
	})
	if err != nil {
		t.Fatalf("NewTrayServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	baseURL, err := srv.Start(ctx)
	client := &http.Client{Timeout: 5 * time.Second}
	if errors.Is(err, syscall.EPERM) {
		t.Log("loopback bind denied, exercising tray HTTP over in-memory transport")
		ts := httptest.NewTestServer(t, srv.securityMiddleware(srv.buildMux()))
		client = ts.Client()
		baseURL = ts.URL
	} else if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	// 1. HTML dashboard served at /.
	resp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	var htmlBuf bytes.Buffer
	_, _ = htmlBuf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(htmlBuf.String(), "RayFlock Worker Tray") {
		t.Fatalf("unexpected dashboard response: status=%d", resp.StatusCode)
	}

	// 2. Unauthorized API request rejected with 401.
	resp, err = client.Get(baseURL + "/tray/api/state")
	if err != nil {
		t.Fatalf("unauth GET /tray/api/state: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 3. Cross-origin request rejected with 403.
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/tray/api/pause", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	req.Header.Set("Origin", "https://evil.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("cross-origin POST /tray/api/pause: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin request, got %d", resp.StatusCode)
	}

	doAuth := func(method, path, body string) *http.Response {
		t.Helper()
		var rd *strings.Reader
		if body != "" {
			rd = strings.NewReader(body)
		} else {
			rd = strings.NewReader("")
		}
		r, err := http.NewRequest(method, baseURL+path, rd)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		r.Header.Set("Authorization", "Bearer "+apiToken)
		r.Header.Set("Content-Type", "application/json")
		out, err := client.Do(r)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}

	// 4. PUT /tray/api/policy updates and persists.
	resp = doAuth(http.MethodPut, "/tray/api/policy", `{"vram_reserved_user_mb":4096,"cpu_thread_limit":8,"thermal_limit_c":84,"allow_autoexec":true,"gpu_enabled":{"GPU-ui-0":false}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /tray/api/policy status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 5. POST /tray/api/drain, /pause, /resume.
	resp = doAuth(http.MethodPost, "/tray/api/drain", `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tray/api/drain status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if ctrl.Policy().Mode != ModeDrain {
		t.Fatalf("expected ModeDrain, got %q", ctrl.Policy().Mode)
	}

	resp = doAuth(http.MethodPost, "/tray/api/pause", `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tray/api/pause status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if ctrl.Policy().Mode != ModePaused {
		t.Fatalf("expected ModePaused, got %q", ctrl.Policy().Mode)
	}

	resp = doAuth(http.MethodPost, "/tray/api/resume", `{"mode":"idle_only"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tray/api/resume status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if ctrl.Policy().Mode != ModeIdleOnly {
		t.Fatalf("expected ModeIdleOnly after resume, got %q", ctrl.Policy().Mode)
	}

	// 6. GET /tray/api/state returns coherent snapshot.
	resp = doAuth(http.MethodGet, "/tray/api/state", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /tray/api/state status=%d", resp.StatusCode)
	}
	var snap TrayStateSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	_ = resp.Body.Close()
	if snap.WorkerID != "wrk-ui-1" || snap.Policy.VRAMReservedUserMB != 4096 || snap.Policy.CPUThreadLimit != 8 {
		t.Fatalf("unexpected state snapshot: %+v", snap)
	}
	if snap.Status != protocol.WorkerReady {
		t.Fatalf("expected WorkerReady (idle 300s >= 120s), got %q", snap.Status)
	}

	// 7. Concurrent race stress across readers & writers.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				switch (id + j) % 4 {
				case 0:
					r := doAuth(http.MethodGet, "/tray/api/state", "")
					_ = r.Body.Close()
				case 1:
					r := doAuth(http.MethodPost, "/tray/api/pause", `{}`)
					_ = r.Body.Close()
				case 2:
					r := doAuth(http.MethodPost, "/tray/api/drain", `{}`)
					_ = r.Body.Close()
				case 3:
					r := doAuth(http.MethodPost, "/tray/api/resume", `{"mode":"active"}`)
					_ = r.Body.Close()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestHeadlessDefaultsAndOwnerIntersection(t *testing.T) {
	for _, kind := range []string{"headless_systemd", "docker", "headless"} {
		if defaultModeForSession(kind) != ModeActive {
			t.Fatalf("headless default for %s", kind)
		}
	}
	if defaultModeForSession("interactive") != ModeIdleOnly {
		t.Fatal("desktop default")
	}
	initial := DefaultPolicy()
	initial.Mode = ModeIdleOnly
	initial.ScheduleGrid["mon"][0] = false
	initial.GPUEnabled = map[string]bool{"A": false, "B": true}
	ctrl, err := NewTrayController(TrayControllerConfig{InitialPolicy: &initial})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.SetMode(t.Context(), ModeIdleOnly); err != nil {
		t.Fatal(err)
	}
	remote := DefaultScheduleGrid()
	remote["mon"][1] = false
	ctrl.ApplyManagerPolicy(protocol.WorkerPolicy{LocalOverrideMode: "force_active", ScheduleGrid: remote, EnabledGPUUUIDs: []string{"A", "C"}})
	cfg := ctrl.PolicyEngine().Config()
	if !cfg.EnabledGPUUUIDsSet || len(cfg.EnabledGPUUUIDs) != 0 || cfg.LocalOverrideMode != "idle_only" {
		t.Fatalf("Manager relaxed owner policy %+v", cfg)
	}
	for i := range 3 {
		snap := worker.PolicySnapshot{ProbedOK: true, IdleSeconds: 600, Now: time.Date(2026, 4, 6, 0, i*30, 0, 0, time.UTC)}
		if ctrl.Evaluate(snap).CanAcceptTasks != (i == 2) {
			t.Fatalf("slot %d", i)
		}
	}
	ctrl.ApplyManagerPolicy(protocol.WorkerPolicy{EnabledGPUUUIDs: []string{"A", "B"}})
	if got := ctrl.PolicyEngine().Config().EnabledGPUUUIDs; len(got) != 1 || got[0] != "B" {
		t.Fatalf("remote update lost owner baseline %v", got)
	}
	if _, err = ctrl.ToggleGPU(t.Context(), "B", false); err != nil {
		t.Fatal(err)
	}
	if got := ctrl.PolicyEngine().Config(); !got.EnabledGPUUUIDsSet || len(got.EnabledGPUUUIDs) > 0 {
		t.Fatal("empty list enabled all")
	}
	if DefaultPolicy().ToOwnerPolicyConfig(nil).EnabledGPUUUIDsSet {
		t.Fatal("unset policy disabled all")
	}
}
