// SPDX-License-Identifier: Apache-2.0
package main

import (
	"crypto/tls"
	"encoding/json"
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
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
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
			uploads.Add(1)
		case r.URL.Path == "/api/v1/jobs":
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
	if uploads.Load() != 4 || submits.Load() != 1 {
		t.Fatalf("uploads %d submits %d", uploads.Load(), submits.Load())
	}
	requests.Store(0)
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
		creds, err := loadInternalCredentials(ctx, srv, dir, "local")
		if err != nil {
			t.Fatal(err)
		}
		checkPrivateFile(t, filepath.Join(dir, "internal_creds.json"))
		service := auth.NewService(srv.Store())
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
		} else if creds != first {
			t.Fatal("internal credentials changed on restart")
		}
		checkPrivateFile(t, path+".json")
		conn := clientConnOpts{}
		var id string
		if err := restoreEnrollment(path, &conn, &id); err != nil || conn.ManagerURL != os.Getenv("RAYFLOCK_MANAGER") || id != "external" {
			t.Fatalf("restore enrollment: %s %s %v", conn.ManagerURL, id, err)
		}
		conn.ManagerURL = "https://another-manager"
		if err := restoreEnrollment(path, &conn, &id); err == nil {
			t.Fatal("another Manager could receive the saved credential")
		}
		saved := strings.TrimSpace(string(checkPrivateFile(t, path)))
		token, err := workerCredential(ctx, nil, "", "external", path, "", "", "", false)
		if err != nil || token != saved {
			t.Fatalf("reuse failed: %v", err)
		}
		principal, err := service.VerifyBearer(ctx, token, "worker:connect")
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
	if string(checkPrivateFile(t, filepath.Join(dir, "worker.token"))) != "rf_wrk_canary\n" {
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
