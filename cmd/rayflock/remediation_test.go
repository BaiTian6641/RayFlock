// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/companion"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

func checkPrivateFile(t *testing.T, path string) []byte {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode %o", path, info.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestManifestClosureBeforeCAS(t *testing.T) {
	dir := t.TempDir()
	manifest := protocol.Manifest{SchemaVersion: 1, MainBlendPath: "main.blend", BlenderVersion: "5.3.1"}
	for i, virtual := range []string{"main.blend", "cas/tex.png", "cas/other.png"} {
		data := []byte("bytes-for-" + virtual)
		sha := testutil.SHA256Hex(data)
		path := []string{filepath.Join("blobs", sha[:2], sha), filepath.Join("blobs", sha[:2], sha[2:4], sha), virtual}[i]
		testutil.WriteTempFile(t, dir, path, data)
		manifest.Entries = append(manifest.Entries, protocol.ManifestEntry{VirtualPath: virtual, SHA256: sha, SizeBytes: int64(len(data))})
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := writePrivateJSON(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}
	rawManifest := checkPrivateFile(t, manifestPath)
	digest := testutil.SHA256Hex(rawManifest)
	var sawExactManifest atomic.Bool
	var requests, uploads, submits atomic.Int32
	ts := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch {
		case r.URL.Path == "/api/v1/cas/missing":
			var body struct {
				Hashes []string `json:"hashes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"missing": body.Hashes})
		case strings.HasPrefix(r.URL.Path, "/api/v1/cas/blobs/"):
			raw, err := decodeMaybeZstd(r.Header.Get("Content-Encoding"), r.Body)
			if err != nil || !strings.HasSuffix(r.URL.Path, testutil.SHA256Hex(raw)) {
				t.Error("wrong uploaded hash", err)
			}
			if strings.HasSuffix(r.URL.Path, digest) && bytes.Equal(raw, rawManifest) {
				sawExactManifest.Store(true)
			}
			uploads.Add(1)
		case r.URL.Path == "/api/v1/jobs":
			var job protocol.CreateJobRequest
			if err := json.NewDecoder(r.Body).Decode(&job); err != nil || job.ManifestHash != digest {
				t.Errorf("submitted manifest hash %q, want %s: %v", job.ManifestHash, digest, err)
			}
			submits.Add(1)
			_, _ = io.WriteString(w, `{"job_id":"job-1","state":"QUEUED"}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	args := []string{"render", "--manifest", manifestPath, "--manager", ts.URL, "--no-wait"}
	if _, _, err := execCLI(t, args...); err != nil {
		t.Fatal(err)
	}
	if uploads.Load() != 4 || submits.Load() != 1 || !sawExactManifest.Load() {
		t.Fatalf("uploads %d submits %d", uploads.Load(), submits.Load())
	}
	report := map[string]any{"ok": true, "manifest_path": manifestPath, "manifest_sha256": digest, "manifest": manifest}
	reportPath := filepath.Join(dir, "report.json")
	if err := writePrivateJSON(reportPath, report); err != nil {
		t.Fatal(err)
	}
	args[2] = reportPath
	sawExactManifest.Store(false)
	if _, _, err := execCLI(t, args...); err != nil || !sawExactManifest.Load() {
		t.Fatalf("tracer digest not preserved: %v", err)
	}
	requests.Store(0)
	report["manifest_sha256"] = strings.Repeat("0", 64)
	if err := writePrivateJSON(reportPath, report); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execCLI(t, args...); err == nil {
		t.Fatal("accepted mismatched trace digest")
	}
	args[2] = manifestPath
	for _, extra := range []string{
		`"ok":false`, `"missing_assets":["texture.png"]`, `"preflight_notes":["ok","MISSING: library.blend"]`, `"preflight":{"missing_files":["tex.png"]}`,
	} {
		invalid := append([]byte("{"+extra+","), rawManifest[1:]...)
		if err := writePrivateFile(manifestPath, invalid); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execCLI(t, args...); err == nil {
			t.Errorf("accepted incomplete tracer output %s", extra)
		}
	}
	if err := writePrivateFile(manifestPath, rawManifest); err != nil {
		t.Fatal(err)
	}
	last := filepath.Join(dir, "cas", "other.png")
	if err := os.WriteFile(last, []byte("bytes-for-cas/wrong.png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execCLI(t, args...); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("bad digest: %v", err)
	}
	if err := os.Remove(last); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execCLI(t, args...); err == nil || !strings.Contains(err.Error(), "missing blob") {
		t.Fatalf("missing entry: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatal("incomplete closure contacted Manager")
	}
}

func TestInternalCredentialsAndDurableWorkerJoin(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	workerDir := t.TempDir()
	path := filepath.Join(workerDir, "auth", "external.token")
	key := bytes.Repeat([]byte{42}, 32)
	var first internalCredentials
	for i := range 2 {
		srv, err := manager.NewServer(manager.Config{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		pin, err := srv.CreateStartupPairingPIN(ctx, "external", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		service := auth.NewService(srv.Store())
		if i == 0 {
			if _, _, err := service.MintTokenWithPubKey(ctx, protocol.RoleAdmin, "artist", []string{"*"}, 0, false, key); err != nil {
				t.Fatal(err)
			}
		}
		creds, err := loadInternalCredentials(ctx, srv, dir, "local")
		if err != nil {
			t.Fatal(err)
		}
		checkPrivateFile(t, filepath.Join(dir, "internal_creds.json"))
		if len(creds.AdminPublicKeys) != 1 || !bytes.Equal(creds.AdminPublicKeys[0], key) {
			t.Fatal("embedded worker missing admin key")
		}
		for _, tc := range []struct {
			token, subject, scope string
			role                  protocol.Role
		}{
			{creds.WorkerToken, "local", "worker:connect", protocol.RoleWorker},
			{creds.CompanionToken, "local-companion", "jobs:write", protocol.RoleClient},
		} {
			p, err := service.VerifyBearer(ctx, tc.token, tc.scope)
			if err != nil || p.SubjectID != tc.subject || p.Role != tc.role {
				t.Fatalf("internal credentials %+v %v", p, err)
			}
		}
		if i == 0 {
			first = creds
			ts := newCLITestServer(t, srv.Handler())
			t.Setenv("RAYFLOCK_MANAGER", ts.URL)
			t.Setenv("RAYFLOCK_PIN", pin)
			t.Setenv("RAYFLOCK_DATA_DIR", workerDir)
			t.Setenv("RAYFLOCK_JOIN_TOKEN", "")
			t.Setenv("RAYFLOCK_TOKEN", "rf_adm_unused")
			args := []string{"worker", "join", "--worker-id", "external", "--token-file", path}
			out, _, err := execCLI(t, args...)
			if err != nil || strings.Contains(out, protocol.TokenPrefixWorker) {
				t.Fatalf("worker join %q %v", out, err)
			}
			if _, _, err := execCLI(t, args...); err == nil {
				t.Fatal("startup PIN was reusable")
			}
			ts.Close()
		} else if creds.WorkerToken != first.WorkerToken || creds.CompanionToken != first.CompanionToken {
			t.Fatal("internal credentials changed on restart")
		}
		if _, err := os.Stat(path + ".json"); !os.IsNotExist(err) {
			t.Fatal("unexpected metadata sidecar")
		}
		conn := clientConnOpts{}
		var id string
		saved, err := restoreEnrollment(path, &conn, &id)
		if err != nil || conn.ManagerURL != os.Getenv("RAYFLOCK_MANAGER") || id != "external" {
			t.Fatalf("restore enrollment: %s %s %v", conn.ManagerURL, id, err)
		}
		if len(saved.AdminPublicKeys) != 1 || !bytes.Equal(saved.AdminPublicKeys[0], key) {
			t.Fatal("enrolled worker missing admin key")
		}
		conn.ManagerURL = "https://another-manager"
		if _, err := restoreEnrollment(path, &conn, &id); err == nil {
			t.Fatal("another Manager could receive the saved credential")
		}
		var disk workerEnrollment
		if err := json.Unmarshal(checkPrivateFile(t, path), &disk); err != nil || disk.WorkerToken != saved.WorkerToken || disk.TLSFingerprintSHA256 != srv.TLSFingerprintSHA256() {
			t.Fatalf("invalid persisted enrollment: %v", err)
		}
		principal, err := service.VerifyBearer(ctx, saved.WorkerToken, "worker:connect")
		if err != nil || principal.SubjectID != "external" {
			t.Fatalf("external token: %v", err)
		}
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJoinTokenAndCyclesOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RAYFLOCK_JOIN_TOKEN", "rf_join_canary")
	t.Setenv("RAYFLOCK_PIN", "")
	t.Setenv("RAYFLOCK_BLENDER_SCRIPTS", dir)
	ts := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rf_join_canary" {
			t.Error("wrong join credential")
		}
		_, _ = io.WriteString(w, `{"worker_token":"rf_wrk_canary"}`)
	}))
	if _, _, err := execCLI(t, "worker", "join", "--manager", ts.URL, "--data-dir", dir); err != nil {
		t.Fatal(err)
	}
	var saved workerEnrollment
	if err := json.Unmarshal(checkPrivateFile(t, filepath.Join(dir, "worker.token")), &saved); err != nil || saved.WorkerToken != "rf_wrk_canary" || saved.EnrolledAt.IsZero() {
		t.Fatal("default token file")
	}
	cmd := newWorkerCmd()
	if err := cmd.ParseFlags([]string{"--cycles-only", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if cmd.Flags().Lookup("blender-scripts-dir").Value.String() != dir {
		t.Fatal("scripts env ignored")
	}
	mock, err := buildWorkerExecutor("node", "", "", dir, 0, true, "blackwell")
	if err != nil {
		t.Fatal(err)
	}
	e := cyclesOnlyExecutor{mock}
	caps, err := e.Probe(t.Context())
	if err != nil || caps.Verified.EEVEEVerified || caps.Verified.SupportsVulkan || !caps.Verified.CyclesVerified {
		t.Fatal(caps.Verified, err)
	}
	if _, err := e.RunTask(t.Context(), protocol.TaskExecSpec{Job: protocol.Job{Engine: protocol.EngineEEVEE}}, nil); err == nil {
		t.Fatal("EEVEE task accepted")
	}
}

func TestCompanionDiscoveryFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	path := filepath.Join(dir, "rayflock", "companion.json")
	for _, cmd := range []string{"up", "companion"} {
		c, _, err := newRootCmd().Find([]string{cmd})
		if err != nil || c.Flags().Lookup("discovery-file").DefValue != path {
			t.Fatalf("%s discovery path: %v", cmd, err)
		}
	}
	testutil.WriteTempFile(t, dir, "rayflock/companion.json", []byte("old"))
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	ep := companion.EndpointInfo{Transport: "tcp", Address: "127.0.0.1:9000", Token: "rf_ipc_example"}
	if err := writeDiscoveryFile(path, "https://manager", ep); err != nil {
		t.Fatal(err)
	}
	var info map[string]string
	if err := json.Unmarshal(checkPrivateFile(t, path), &info); err != nil {
		t.Fatal(err)
	}
	if info["manager_url"] != "https://manager" || info["transport"] != "tcp" || info["address"] != ep.Address || info["token"] != ep.Token {
		t.Fatal(info)
	}
}

func TestTOFUPinBeforeBearer(t *testing.T) {
	dir := t.TempDir()
	var hits atomic.Int32
	request := func(certDir, advertised string) (string, error) {
		t.Helper()
		srv, err := manager.NewServer(manager.Config{DataDir: certDir})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = srv.Shutdown(t.Context()) }()
		cert, err := tls.LoadX509KeyPair(filepath.Join(certDir, "tls", "server.crt"), filepath.Join(certDir, "tls", "server.key"))
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); w.WriteHeader(200) }))
		ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		base := "https://Manager.Example:8443"
		hc, err := (clientConnOpts{DataDir: dir}).httpClient(base, advertised, time.Second*5)
		if err != nil {
			t.Fatal(err)
		}
		tr := ts.Client().Transport.(*http.Transport)
		tr.TLSClientConfig = hc.Transport.(*http.Transport).TLSClientConfig
		_, _, err = doJSONRequest(t.Context(), ts.Client(), base, "rf_cli_secret", "GET", "/health", nil, nil)
		return srv.TLSFingerprintSHA256(), err
	}
	original := t.TempDir()
	fp, err := request(original, "")
	if err != nil {
		t.Fatal(err)
	}
	var known map[string]string
	if err := json.Unmarshal(checkPrivateFile(t, filepath.Join(dir, "known_managers.json")), &known); err != nil || known["manager.example:8443"] != fp {
		t.Fatal(known, err)
	}
	if _, err = request(original, "sha256:"+fp); err != nil {
		t.Fatal(err)
	}
	changed, err := request(t.TempDir(), "")
	if err == nil || !strings.Contains(err.Error(), "TOFU fingerprint mismatch") {
		t.Fatal("certificate change", err)
	}
	if _, err = request(original, changed); err == nil || !strings.Contains(err.Error(), "TOFU fingerprint mismatch") {
		t.Fatal("advertisement change", err)
	}
	if hits.Load() != 2 {
		t.Fatal("sent bearer before checking pin")
	}
}

func TestAtomicEnrollmentTrustAndLegacyPairs(t *testing.T) {
	t.Setenv("RAYFLOCK_MANAGER", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "worker.token")
	key := bytes.Repeat([]byte{7}, 32)
	fp := strings.Repeat("bc", 32)
	var invalid atomic.Bool
	ts := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys := [][]byte{key}
		if invalid.Load() {
			keys = [][]byte{{1}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"worker_id": "gpu", "worker_token": "rf_wrk_123", "tls_fingerprint_sha256": fp, "admin_public_keys": keys})
	}))
	args := []string{"worker", "join", "--manager", ts.URL, "--worker-id", "gpu", "--data-dir", dir, "--pin", "123456"}
	if _, _, err := execCLI(t, args...); err != nil {
		t.Fatal(err)
	}
	original := checkPrivateFile(t, path)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal("expected a single enrollment", files, err)
	}
	var conn clientConnOpts
	var id string
	saved, err := restoreEnrollment(path, &conn, &id)
	if err != nil || conn.ManagerURL != ts.URL || id != "gpu" || saved.WorkerToken != "rf_wrk_123" || conn.TLSFP != fp || len(saved.AdminPublicKeys) != 1 || !bytes.Equal(saved.AdminPublicKeys[0], key) || saved.EnrolledAt.IsZero() {
		t.Fatalf("incomplete worker enrollment: %v", err)
	}
	conn.TLSFP = strings.Repeat("aa", 32)
	if _, err := restoreEnrollment(path, &conn, &id); err == nil {
		t.Fatal("accepted changed TLS pin")
	}
	invalid.Store(true)
	if _, _, err := execCLI(t, args...); err == nil || !bytes.Equal(original, checkPrivateFile(t, path)) {
		t.Fatal("failed rotation damaged previous enrollment")
	}

	for _, tc := range []struct{ record, meta string }{
		{"rf_wrk_orphan", ""}, {"", `{"manager_url":"https://host","worker_id":"gpu"}`},
		{"rf_wrk_orphan", `{"manager_url":"https://host","worker_id":"gpu","worker_token":"rf_wrk_other"}`},
		{`{"worker_token":"rf_wrk_bad","worker_id":"gpu","enrolled_at":"2026-01-01T00:00:00Z"}`, ""},
		{`{"worker_token":"rf_wrk_bad","manager_url":"https://host","enrolled_at":"2026-01-01T00:00:00Z"}`, ""},
		{`{"worker_id":"gpu","manager_url":"https://host","enrolled_at":"2026-01-01T00:00:00Z"}`, ""},
	} {
		p := filepath.Join(t.TempDir(), "worker.token")
		if tc.record != "" {
			if err := writePrivateFile(p, []byte(tc.record)); err != nil {
				t.Fatal(err)
			}
		}
		if tc.meta != "" {
			if err := writePrivateFile(p+".json", []byte(tc.meta)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := restoreEnrollment(p, &clientConnOpts{}, new(string)); err == nil {
			t.Fatalf("accepted orphan %+v", tc)
		}
	}
	legacy := filepath.Join(t.TempDir(), "legacy")
	if err := writePrivateFile(legacy, []byte("rf_wrk_old\n")); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(legacy+".json", []byte(`{"manager_url":"https://host","worker_id":"gpu"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreEnrollment(legacy, &clientConnOpts{ManagerURL: "https://other"}, new(string)); err == nil {
		t.Fatal("migrated mismatched pair")
	}
	for range 2 {
		e, err := restoreEnrollment(legacy, &clientConnOpts{}, new(string))
		if err != nil || e.WorkerToken != "rf_wrk_old" || e.WorkerID != "gpu" || !json.Valid(checkPrivateFile(t, legacy)) {
			t.Fatal("legacy migration", err)
		}
	}
	if _, err := os.Stat(legacy + ".json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy metadata remains")
	}
}

func TestTransferClientDeadlines(t *testing.T) {
	ts := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			// Keep the upload open past the control client's total deadline.
			time.Sleep(50 * time.Millisecond)
			_, _ = io.Copy(io.Discard, r.Body)
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(w, "large payload")
	}))
	control, err := (clientConnOpts{}).httpClient(ts.URL, "", 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stream := transferClient(control)
	tr := stream.Transport.(*http.Transport)
	if stream.Timeout != 0 || control.Timeout != time.Minute || tr.ResponseHeaderTimeout != time.Minute || tr.DialContext == nil || tr.TLSHandshakeTimeout == 0 || stream.CheckRedirect == nil {
		t.Fatal("missing transport limits or incorrect total timeout")
	}
	control.Timeout = 10 * time.Millisecond
	path := filepath.Join(t.TempDir(), "render.png")
	if err := downloadJobArtifact(t.Context(), control, ts.URL, "", "job", "image", path); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "large payload" {
		t.Fatal("artifact truncated", err)
	}
	if err := uploadBytesSingleZstd(t.Context(), control, ts.URL, "", []byte("scene"), testutil.SHA256Hex([]byte("scene")), "application/json"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := doJSONRequest(t.Context(), companionClient(control), ts.URL, "", "GET", "/api/v1/health", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("unbounded control request", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := downloadJobArtifact(ctx, control, ts.URL, "", "job", "image", path); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation", err)
	}
	// Chunked CAS commit client must allow extended server-side verification/recompression (>60s).
	cc := commitClient(control)
	if cc.Timeout != 0 || cc.Transport.(*http.Transport).ResponseHeaderTimeout < 10*time.Minute {
		t.Fatalf("commitClient limits too strict: timeout=%v header=%v", cc.Timeout, cc.Transport.(*http.Transport).ResponseHeaderTimeout)
	}
}

type mixedGPUZeroFreeStub struct{ contracts.BlenderExecutor }

func (mixedGPUZeroFreeStub) Probe(context.Context) (protocol.NodeCapabilities, error) {
	return protocol.NodeCapabilities{
		WorkerID:          "mixed",
		AdmissionBudgetMB: 3000,
		GPUDevices: []protocol.GPUDeviceInfo{
			{UUID: "gpu-24g-full", Backend: "OPTIX", Vendor: "NVIDIA", Enabled: true, TotalVRAMMB: 24000, FreeVRAMMB: 0},
			{UUID: "gpu-8g-free", Backend: "OPTIX", Vendor: "NVIDIA", Enabled: true, TotalVRAMMB: 8000, FreeVRAMMB: 3000},
		},
		Verified: protocol.VerifiedCapabilities{CyclesVerified: true, EEVEEVerified: true},
	}, nil
}

func (mixedGPUZeroFreeStub) MeasuredFreeVRAM() map[string]int64 {
	return map[string]int64{"gpu-24g-full": 0, "gpu-8g-free": 3000}
}

func TestCyclesOnlyForwardsMixedGPUZeroFreeVRAM(t *testing.T) {
	wrapped := cyclesOnlyExecutor{mixedGPUZeroFreeStub{}}
	measured := wrapped.MeasuredFreeVRAM()
	if len(measured) != 2 || measured["gpu-24g-full"] != 0 || measured["gpu-8g-free"] != 3000 {
		t.Fatalf("cyclesOnlyExecutor dropped MeasuredFreeVRAM: %+v", measured)
	}
	agent, err := worker.NewWorkerAgent(worker.WorkerAgentConfig{
		WorkerID:   "mixed",
		ManagerURL: "http://127.0.0.1:1",
		CacheDir:   t.TempDir(),
		Executor:   wrapped,
		Policy:     worker.NewLocalPolicyEngine(worker.OwnerPolicyConfig{VRAMReservedUserMB: 2000}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = agent.Run(ctx)
	if got := agent.Capabilities().AdmissionBudgetMB; got != 3000 {
		t.Fatalf("mixed-GPU AdmissionBudgetMB = %d, want 3000 (full 24GB GPU must not report 22000)", got)
	}
}
