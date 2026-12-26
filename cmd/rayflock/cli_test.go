// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/cmd/rayflock/version"
	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Use Go's in-memory HTTP network to exercise the real CLI transport and
// WebSocket upgrades without requiring local ports. These tests run serially.
func newCLITestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewTestServer(t, handler)
	previous := http.DefaultTransport
	tr := previous.(*http.Transport).Clone()
	tr.DialContext = srv.Client().Transport.(*http.Transport).DialContext
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = previous })
	return srv
}

func execCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestCLIFlagParsing(t *testing.T) {
	cases := [][]string{
		{"up", "--listen", ":9443", "--insecure-http", "--mdns=false", "--cas-max-gb", "20", "--mock", "--mock-profile", "macstudio", "--idle-only=false", "--vram-reserve-mb", "4096", "--cpu-threads", "8", "--allow-autoexec=false", "--tray-listen", "127.0.0.1:0"},
		{"manager", "--listen", ":8443", "--data-dir", "/tmp/rf", "--insecure-http", "--mdns=false", "--cas-max-gb", "10"},
		{"worker", "--manager", "https://127.0.0.1:8443", "--token", "rf_wrk_abc", "--join-token", "rf_join_xyz", "--pin", "123456", "--blender", "/bin/blender", "--blender-scripts-dir", "./blender", "--mock", "--mock-profile", "laptop", "--idle-only", "--drain", "--vram-reserve-mb", "1024", "--cpu-threads", "4", "--allow-autoexec", "--tray-listen", "127.0.0.1:8445"},
		{"companion", "--manager", "http://127.0.0.1:8443", "--token", "rf_cli_abc", "--uds", "/tmp/rf.sock", "--listen", "127.0.0.1:0", "--token-file", "/tmp/tok", "--frame-dir", "/tmp/frames"},
		{"tray", "--listen", "127.0.0.1:8445", "--policy-file", "/tmp/pol.json", "--worker-id", "wrk-1"},
		{"render", "--manager", "http://127.0.0.1:8443", "--samples", "64", "--width", "1280", "--height", "720", "--output", "/tmp/out.png", "--no-wait"},
		{"live", "--manager", "http://127.0.0.1:8443", "--session", "sess-1", "--camera-lens", "35", "--max-frames", "2"},
		{"doctor", "--json", "--check-blender-version", "5.3.1", "--simulate-blackwell"},
		{"token", "sign-autoexec", "--manifest-hash", strings.Repeat("a", 64), "--generate-key", "--json"},
		{"version", "--json"},
	}

	for _, argv := range cases {
		root := newRootCmd()
		target, remaining, err := root.Find(argv)
		if err != nil {
			t.Fatalf("Find(%v): %v", argv, err)
		}
		if err := target.ParseFlags(remaining); err != nil {
			t.Fatalf("ParseFlags(%v): %v", argv, err)
		}
	}
}

func TestVersionCommand(t *testing.T) {
	orig := version.Version
	version.Version = "v0.1.0-test"
	defer func() { version.Version = orig }()

	out, _, err := execCLI(t, "version")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.Contains(out, "rayflock v0.1.0-test") {
		t.Fatalf("unexpected version output: %q", out)
	}

	jsonOut, _, err := execCLI(t, "version", "--json")
	if err != nil {
		t.Fatalf("version --json: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("decode version JSON: %v", err)
	}
	if parsed["version"] != "v0.1.0-test" || parsed["os"] == "" || parsed["arch"] == "" {
		t.Fatalf("unexpected version JSON payload: %+v", parsed)
	}
}

func TestDoctorCommandJSONAndBlackwellGates(t *testing.T) {
	// 1. CLI `rayflock doctor --json` with Blender 5.3.0 on simulated Blackwell must FAIL.
	out530, _, err := execCLI(t, "doctor", "--json", "--simulate-blackwell", "--check-blender-version", "5.3.0")
	if err != nil {
		t.Fatalf("doctor --json 5.3.0: %v", err)
	}
	var rep530 DoctorReport
	if err := json.Unmarshal([]byte(out530), &rep530); err != nil {
		t.Fatalf("decode doctor JSON: %v", err)
	}
	if rep530.OverallStatus != "FAIL" {
		t.Fatalf("expected FAIL for Blender 5.3.0 on Blackwell, got %q", rep530.OverallStatus)
	}
	if !strings.Contains(rep530.Blender.BlackwellGate, "BLOCKED") || !strings.Contains(rep530.Blender.BlackwellGate, "166913") {
		t.Fatalf("expected 5.3.0 #166913 block message, got %q", rep530.Blender.BlackwellGate)
	}

	// 2. Blender 4.2.5 on simulated Blackwell must FAIL.
	out42, _, err := execCLI(t, "doctor", "--json", "--simulate-blackwell", "--check-blender-version", "4.2.5")
	if err != nil {
		t.Fatalf("doctor --json 4.2.5: %v", err)
	}
	var rep42 DoctorReport
	if err := json.Unmarshal([]byte(out42), &rep42); err != nil {
		t.Fatalf("decode doctor 4.2 JSON: %v", err)
	}
	if !strings.Contains(rep42.Blender.BlackwellGate, "BLOCKED") {
		t.Fatalf("expected 4.2.5 Blackwell block, got %q", rep42.Blender.BlackwellGate)
	}

	// 3. Simulated RTX PRO 4000 Blackwell 70W SwPowerCap (healthy PASS) + Blender 5.3.1 (PASS).
	csvHealthy := "NVIDIA RTX PRO 4000 Blackwell SFF Edition, GPU-bw-1, 580.85.02, 24467, 23800, 69.2, 70.0, Active, Not Active, 0, 65, 12.0\n"
	repOK, err := runDoctor(context.Background(), doctorOptions{
		CheckBlenderVersion: "5.3.1",
		SimulatedNvidiaCSV:  csvHealthy,
	})
	if err != nil {
		t.Fatalf("runDoctor healthy Blackwell: %v", err)
	}
	if repOK.Blender.BlackwellGate != "PASS" {
		t.Fatalf("expected PASS for Blender 5.3.1 on Blackwell, got %q", repOK.Blender.BlackwellGate)
	}
	foundSwPowerPass := false
	for _, c := range repOK.Checks {
		if c.Name == "gpu_0_sw_power_cap" && c.Status == "PASS" {
			foundSwPowerPass = true
		}
		if c.Status == "FAIL" {
			t.Fatalf("unexpected FAIL check on healthy Blackwell host: %+v", c)
		}
	}
	if !foundSwPowerPass {
		t.Fatalf("expected 70W SwPowerCap check to be PASS, checks=%+v", repOK.Checks)
	}

	// 4. Simulated HwThermalSlowdown (WARN) and Uncorrected ECC error (FAIL).
	csvECC := "NVIDIA RTX PRO 4000 Blackwell SFF Edition, GPU-bw-1, 580.85.02, 24467, 23800, 69.2, 70.0, Not Active, Active, 2, 89, 12.0\n"
	repECC, err := runDoctor(context.Background(), doctorOptions{
		CheckBlenderVersion: "5.3.1",
		SimulatedNvidiaCSV:  csvECC,
	})
	if err != nil {
		t.Fatalf("runDoctor ECC: %v", err)
	}
	if repECC.OverallStatus != "FAIL" {
		t.Fatalf("expected FAIL for ECC uncorrected errors, got %q", repECC.OverallStatus)
	}

	// 5. Optional Manager diagnostics bundle download (.tar.gz).
	fakeBundle := []byte("\x1f\x8b\x08\x00fake-redacted-tar-gz-bundle")
	srv := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/v1/diagnostics/bundle":
			if r.Header.Get("Authorization") != "Bearer rf_adm_doc" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fakeBundle)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	bundleDest := filepath.Join(t.TempDir(), "diag.tar.gz")
	outBundle, _, err := execCLI(t, "doctor", "--json",
		"--manager", srv.URL,
		"--token", "rf_adm_doc",
		"--check-blender-version", "5.3.1",
		"--bundle-out", bundleDest,
	)
	if err != nil {
		t.Fatalf("doctor --bundle-out: %v", err)
	}
	var repBundle DoctorReport
	if err := json.Unmarshal([]byte(outBundle), &repBundle); err != nil {
		t.Fatalf("decode doctor bundle JSON: %v", err)
	}
	if repBundle.BundlePath != bundleDest {
		t.Fatalf("BundlePath = %q, want %q", repBundle.BundlePath, bundleDest)
	}
	gotBytes, err := os.ReadFile(bundleDest)
	if err != nil || !bytes.Equal(gotBytes, fakeBundle) {
		t.Fatalf("downloaded bundle bytes mismatch: err=%v len=%d", err, len(gotBytes))
	}
}

func TestTokenSignAutoexecAndManagerEndpoints(t *testing.T) {
	dir := t.TempDir()
	privFile := filepath.Join(dir, "admin_ed25519.key")
	pubFile := filepath.Join(dir, "admin_ed25519.pub")

	// 1. Keygen creates Ed25519 keypair.
	if _, _, err := execCLI(t, "token", "keygen", "--priv-out", privFile, "--pub-out", pubFile, "--json"); err != nil {
		t.Fatalf("token keygen: %v", err)
	}

	// 2. Sign manifest hash via `rayflock token sign-autoexec`.
	manifestHash := strings.Repeat("ab", 32)
	signOut, _, err := execCLI(t, "token", "sign-autoexec", "--manifest-hash", manifestHash, "--key", privFile, "--json")
	if err != nil {
		t.Fatalf("token sign-autoexec: %v", err)
	}
	var signed map[string]string
	if err := json.Unmarshal([]byte(signOut), &signed); err != nil {
		t.Fatalf("decode sign-autoexec JSON: %v", err)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(signed["signature_base64"])
	if err != nil {
		t.Fatalf("decode signature_base64: %v", err)
	}
	pubBytes, err := base64.StdEncoding.DecodeString(signed["public_key_base64"])
	if err != nil {
		t.Fatalf("decode public_key_base64: %v", err)
	}
	// Verify exact cryptographic parity with internal/auth.SignAutoexecGrant domain separation.
	expectedPayload := []byte(auth.AutoexecGrantDomain + manifestHash)
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), expectedPayload, sigBytes) {
		t.Fatalf("Ed25519 signature verification failed against auth.AutoexecGrantDomain")
	}

	// Reject malformed manifest hash.
	if _, _, err := execCLI(t, "token", "sign-autoexec", "--manifest-hash", "not-a-sha256", "--generate-key"); err == nil {
		t.Fatalf("expected invalid manifest-hash error")
	}

	// 3. Test Manager token create / list / pin / revoke against mock server.
	var revokedID string
	srv := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/tokens":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["with_pin"] == true {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"pin":"482910","token":"rf_join_mockpin","token_id":"tok_pin1"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"rf_cli_mock123456","record":{"token_id":"tok_cli1","role":"client"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tokens":
			_, _ = w.Write([]byte(`[{"token_id":"tok_cli1","token_prefix":"rf_cli_mock1234","role":"client","subject_id":"ci"}]`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/tokens/"):
			revokedID = strings.TrimPrefix(r.URL.Path, "/api/v1/tokens/")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	createOut, _, err := execCLI(t, "token", "create", "--manager", srv.URL, "--token", "rf_adm_test", "--role", "client", "--subject", "ci")
	if err != nil || !strings.Contains(createOut, "rf_cli_mock123456") || !strings.Contains(createOut, "tok_cli1") || !strings.Contains(createOut, "client") {
		t.Fatalf("token create failed: err=%v out=%q", err, createOut)
	}
	listOut, _, err := execCLI(t, "token", "list", "--manager", srv.URL, "--token", "rf_adm_test")
	if err != nil || !strings.Contains(listOut, "tok_cli1") {
		t.Fatalf("token list failed: err=%v out=%q", err, listOut)
	}
	pinOut, _, err := execCLI(t, "token", "pin", "--manager", srv.URL, "--token", "rf_adm_test")
	if err != nil || !strings.Contains(pinOut, "482910") {
		t.Fatalf("token pin failed: err=%v out=%q", err, pinOut)
	}
	if _, _, err := execCLI(t, "token", "revoke", "tok_cli1", "--manager", srv.URL, "--token", "rf_adm_test"); err != nil {
		t.Fatalf("token revoke failed: %v", err)
	}
	if revokedID != "tok_cli1" {
		t.Fatalf("revokedID = %q, want tok_cli1", revokedID)
	}
}

func TestRenderCommandEndToEndSingleAndChunked(t *testing.T) {
	dir := t.TempDir()
	blendPath := filepath.Join(dir, "hero_scene.blend")
	blendContent := []byte("BLENDER-v531 mock blend content for CAS upload verification 0123456789ABCDEF")
	if err := os.WriteFile(blendPath, blendContent, 0o644); err != nil {
		t.Fatalf("write mock blend: %v", err)
	}
	blendSum := sha256.Sum256(blendContent)
	blendSHA := hex.EncodeToString(blendSum[:])

	expectedPNG := []byte("\x89PNG\r\n\x1a\nMOCK_FINAL_RENDER_BYTES")

	var mu sync.Mutex
	blobs := make(map[string][]byte)
	chunkUploads := make(map[string]map[int][]byte)
	chunkTargets := make(map[string]string)
	var pollCount atomic.Int32
	var submittedReq protocol.CreateJobRequest

	srv := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cas/missing":
			var req struct {
				Hashes []string `json:"hashes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			var missing, present []string
			for _, h := range req.Hashes {
				if _, ok := blobs[h]; ok {
					present = append(present, h)
				} else {
					missing = append(missing, h)
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"missing": missing, "present": present})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/cas/blobs/"):
			sha := strings.TrimPrefix(r.URL.Path, "/api/v1/cas/blobs/")
			raw, err := decodeMaybeZstd(r.Header.Get("Content-Encoding"), r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != sha {
				http.Error(w, "sha256 mismatch", http.StatusBadRequest)
				return
			}
			mu.Lock()
			blobs[sha] = raw
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"stored":true}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cas/uploads":
			var req protocol.InitUploadRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			upID := "up_test_1"
			totalChunks := int((req.TotalSize + req.ChunkSize - 1) / req.ChunkSize)
			mu.Lock()
			chunkUploads[upID] = make(map[int][]byte)
			chunkTargets[upID] = req.TargetSHA256
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(protocol.ChunkedUpload{
				UploadID:     upID,
				TargetSHA256: req.TargetSHA256,
				TotalSize:    req.TotalSize,
				ChunkSize:    req.ChunkSize,
				TotalChunks:  totalChunks,
				Codec:        req.Codec,
			})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/cas/uploads/"):
			// /api/v1/cas/uploads/{id}/chunks/{idx}
			rest := strings.TrimPrefix(r.URL.Path, "/api/v1/cas/uploads/")
			parts := strings.Split(rest, "/")
			if len(parts) != 3 || parts[1] != "chunks" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			upID := parts[0]
			var idx int
			_, _ = json.Marshal(idx)
			for _, ch := range parts[2] {
				idx = idx*10 + int(ch-'0')
			}
			raw, err := decodeMaybeZstd(r.Header.Get("Content-Encoding"), r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			if got := hex.EncodeToString(sum[:]); got != r.Header.Get("X-RayFlock-Chunk-SHA256") {
				http.Error(w, "chunk sha mismatch", http.StatusBadRequest)
				return
			}
			mu.Lock()
			chunkUploads[upID][idx] = raw
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/commit"):
			upID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/cas/uploads/"), "/commit")
			mu.Lock()
			chunks := chunkUploads[upID]
			targetSHA := chunkTargets[upID]
			var assembled bytes.Buffer
			for i := 0; i < len(chunks); i++ {
				assembled.Write(chunks[i])
			}
			sum := sha256.Sum256(assembled.Bytes())
			if hex.EncodeToString(sum[:]) != targetSHA {
				mu.Unlock()
				http.Error(w, "assembled sha mismatch", http.StatusBadRequest)
				return
			}
			blobs[targetSHA] = assembled.Bytes()
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"committed":true}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/jobs":
			var req protocol.CreateJobRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			submittedReq = req
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(protocol.Job{
				JobID:        "job_test_001",
				Name:         req.Name,
				State:        protocol.JobQueued,
				TotalSamples: req.Spec.Samples,
				TotalFrames:  1,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/jobs/job_test_001":
			n := pollCount.Add(1)
			st := protocol.JobRunning
			pct := 50.0
			done := 64
			var arts []protocol.Artifact
			if n >= 2 {
				st = protocol.JobCompleted
				pct = 100.0
				done = 128
				arts = []protocol.Artifact{
					{ArtifactID: "art_final", JobID: "job_test_001", Kind: protocol.ArtifactFinalOutput, Name: "final.png"},
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job": protocol.Job{
					JobID:            "job_test_001",
					Name:             "hero_scene",
					State:            st,
					ProgressPct:      pct,
					TotalSamples:     128,
					CompletedSamples: done,
					TotalFrames:      1,
					CompletedFrames:  1,
					FinalArtifactID:  "art_final",
				},
				"artifacts": arts,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/jobs/job_test_001/artifacts/final.png":
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(expectedPNG)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. Single-stream Zstd upload + wait + download.
	outFile := filepath.Join(dir, "rendered.png")
	outStr, _, err := execCLI(t, "render", blendPath,
		"--manager", srv.URL,
		"--token", "rf_cli_test",
		"--samples", "128",
		"--poll-interval", "10ms",
		"--output", outFile,
		"--json",
	)
	if err != nil {
		t.Fatalf("rayflock render (single): %v", err)
	}

	var res map[string]any
	if err := json.Unmarshal([]byte(outStr), &res); err != nil {
		t.Fatalf("decode render JSON: %v", err)
	}
	if res["downloaded_path"] != outFile {
		t.Fatalf("downloaded_path = %v, want %q", res["downloaded_path"], outFile)
	}
	gotPNG, err := os.ReadFile(outFile)
	if err != nil || !bytes.Equal(gotPNG, expectedPNG) {
		t.Fatalf("downloaded artifact mismatch: err=%v got=%q", err, string(gotPNG))
	}
	mu.Lock()
	if !bytes.Equal(blobs[blendSHA], blendContent) {
		mu.Unlock()
		t.Fatalf("server CAS missing or corrupted blend blob %s", blendSHA)
	}
	if submittedReq.ManifestHash == "" || len(submittedReq.Spec.CASHashes) < 2 {
		mu.Unlock()
		t.Fatalf("unexpected submitted job request: %+v", submittedReq)
	}
	// Clear blobs to test chunked resumable upload path next.
	blobs = make(map[string][]byte)
	mu.Unlock()
	pollCount.Store(0)

	// 2. Chunked Zstd resumable upload path (force small threshold=16B, chunk=20B).
	outFile2 := filepath.Join(dir, "rendered_chunked.png")
	if _, _, err := execCLI(t, "render", blendPath,
		"--manager", srv.URL,
		"--token", "rf_cli_test",
		"--chunk-threshold-bytes", "16",
		"--chunk-size-bytes", "20",
		"--poll-interval", "10ms",
		"--output", outFile2,
	); err != nil {
		t.Fatalf("rayflock render (chunked): %v", err)
	}
	mu.Lock()
	if !bytes.Equal(blobs[blendSHA], blendContent) {
		mu.Unlock()
		t.Fatalf("chunked upload did not reconstruct exact blend bytes on server")
	}
	mu.Unlock()
}

func TestLiveCommandWSAndRFVFMonotonicGuard(t *testing.T) {
	var receivedDiff protocol.SessionDiff
	var closedSession atomic.Bool

	srv := newCLITestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions":
			var req protocol.CreateSessionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Codec != "RGBA16F_ZSTD" {
				t.Errorf("live codec %q: %v", req.Codec, err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(protocol.WarmSession{
				SessionID:        "sess_live_1",
				Name:             "cli-live",
				AssignedWorkerID: "wrk-blackwell",
				State:            protocol.SessionWarm,
				Epoch:            1,
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sessions/sess_live_1":
			closedSession.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"closed":true}`))

		case r.URL.Path == "/api/v1/ws/sessions/sess_live_1":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "done") }()

			ctx := r.Context()
			_, data, err := conn.Read(ctx)
			if err == nil {
				_ = json.Unmarshal(data, &receivedDiff)
			}

			// Send rev=2 draft, then stale rev=1 (must be dropped!), then rev=2 final.
			f1, _ := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{
				Version: protocol.RFVFVersion, Codec: protocol.FrameCodecPNGSDR8,
				Epoch: 1, Rev: 2, SamplesDone: 8, SamplesTarget: 32, Width: 640, Height: 360, ElapsedMS: 110,
			}, []byte("DRAFT_REV2"))
			stale, _ := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{
				Version: protocol.RFVFVersion, Codec: protocol.FrameCodecPNGSDR8,
				Epoch: 1, Rev: 1, SamplesDone: 32, SamplesTarget: 32, Width: 640, Height: 360, ElapsedMS: 200,
			}, []byte("STALE_REV1"))
			f2, _ := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{
				Version: protocol.RFVFVersion, Codec: protocol.FrameCodecPNGSDR8,
				Flags: protocol.FrameFlagFinal | protocol.FrameFlagDenoised,
				Epoch: 1, Rev: 2, SamplesDone: 32, SamplesTarget: 32, Width: 640, Height: 360, ElapsedMS: 245,
			}, []byte("FINAL_REV2_PAYLOAD"))

			_ = conn.Write(ctx, websocket.MessageBinary, f1)
			_ = conn.Write(ctx, websocket.MessageBinary, stale)
			_ = conn.Write(ctx, websocket.MessageBinary, f2)
			time.Sleep(50 * time.Millisecond)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if _, _, err := execCLI(t, "live", "--manager", srv.URL, "--manifest-hash", strings.Repeat("c", 64), "--codec", "invalid"); err == nil || !strings.Contains(err.Error(), "codec") {
		t.Fatalf("invalid codec: %v", err)
	}
	frameOut := filepath.Join(t.TempDir(), "latest.png")
	out, _, err := execCLI(t, "live",
		"--manager", srv.URL,
		"--token", "rf_cli_live",
		"--manifest-hash", strings.Repeat("c", 64),
		"--codec", "rgba16f_zstd",
		"--camera-lens", "50",
		"--samples", "32",
		"--max-frames", "2",
		"--timeout", "5s",
		"--save-frame", frameOut,
		"--json",
	)
	if err != nil {
		t.Fatalf("rayflock live: %v", err)
	}

	var summary struct {
		SessionID    string `json:"session_id"`
		Accepted     int    `json:"accepted"`
		StaleDropped int    `json:"stale_dropped"`
	}
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("decode live JSON: %v", err)
	}
	if summary.SessionID != "sess_live_1" || summary.Accepted != 2 || summary.StaleDropped != 1 {
		t.Fatalf("unexpected live summary: %+v", summary)
	}
	if receivedDiff.Camera == nil || receivedDiff.Camera.LensMM != 50 {
		t.Fatalf("expected declarative camera lens=50 diff, got %+v", receivedDiff)
	}
	saved, err := os.ReadFile(frameOut)
	if err != nil || string(saved) != "FINAL_REV2_PAYLOAD" {
		t.Fatalf("saved frame = %q (err=%v), want FINAL_REV2_PAYLOAD", string(saved), err)
	}
	if !closedSession.Load() {
		t.Fatalf("expected created live session to be closed on exit")
	}
}

func TestManagerHookAndUpBanner(t *testing.T) {
	origHook := RunManagerFunc
	defer func() { RunManagerFunc = origHook }()

	var captured ManagerRunConfig
	RunManagerFunc = func(_ context.Context, cfg ManagerRunConfig) error {
		captured = cfg
		if cfg.OnReady != nil {
			return cfg.OnReady("https://127.0.0.1:8443", "sha256:deadbeef", "rf_adm_demo", "654321", internalCredentials{})
		}
		return nil
	}

	out, _, err := execCLI(t, "up",
		"--listen", ":18443",
		"--cas-max-gb", "25",
		"--no-worker",
		"--no-companion",
		"--no-tray",
	)
	if err != nil {
		t.Fatalf("rayflock up: %v", err)
	}
	if captured.ListenAddr != ":18443" || captured.CASMaxDiskBytes != 25*1024*1024*1024 {
		t.Fatalf("unexpected ManagerRunConfig: %+v", captured)
	}
	for _, want := range []string{"https://127.0.0.1:8443", "sha256:deadbeef", "rf_adm_demo", "654321"} {
		if !strings.Contains(out, want) {
			t.Fatalf("startup banner missing %q:\n%s", want, out)
		}
	}
}

func decodeMaybeZstd(encoding string, r io.Reader) ([]byte, error) {
	if strings.EqualFold(strings.TrimSpace(encoding), "zstd") {
		dec, err := zstd.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		return io.ReadAll(dec)
	}
	return io.ReadAll(r)
}
