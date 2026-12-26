// SPDX-License-Identifier: Apache-2.0
package manager_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/companion"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/discovery"
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

// newTOFUHTTPClient creates an http.Client that verifies the Manager's self-signed TLS
// certificate strictly by SHA-256 fingerprint pinning (no blind trust).
func newTOFUHTTPClient(t *testing.T, expectedFP string) *http.Client {
	t.Helper()
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: true, // Verified strictly by VerifyPeerCertificate TOFU check below.
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return fmt.Errorf("no peer certificates presented")
					}
					sum := sha256.Sum256(rawCerts[0])
					got := hex.EncodeToString(sum[:])
					if got != expectedFP {
						return fmt.Errorf("tls fingerprint mismatch: got %s want %s", got, expectedFP)
					}
					return nil
				},
			},
		},
	}
}

func startTestManager(t *testing.T, opts ...func(*manager.Config)) (*manager.Server, string, *http.Client, *discovery.NoopAdvertiser) {
	t.Helper()
	dataDir := t.TempDir()
	noopAdv := &discovery.NoopAdvertiser{}
	cfg := manager.Config{
		ListenAddr:            "127.0.0.1:0",
		DataDir:               dataDir,
		Version:               "0.1.0-test",
		EnableMDNS:            true,
		Advertiser:            noopAdv,
		SchedulerInterval:     25 * time.Millisecond,
		MaintenanceInterval:   5 * time.Second,
		SessionLeaseTTL:       2 * time.Minute,
		SessionCoalesceWindow: 10 * time.Millisecond,
	}
	for _, fn := range opts {
		fn(&cfg)
	}

	srv, err := manager.NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	adminTok, err := srv.BootstrapAdminToken(t.Context())
	if err != nil {
		t.Fatalf("BootstrapAdminToken: %v", err)
	}
	if !strings.HasPrefix(adminTok, protocol.TokenPrefixAdmin) {
		t.Fatalf("expected rf_adm_ bootstrap token, got %q", adminTok)
	}

	// Second BootstrapAdminToken call must be idempotent and return "".
	dupTok, err := srv.BootstrapAdminToken(t.Context())
	if err != nil || dupTok != "" {
		t.Fatalf("second BootstrapAdminToken: got (%q, %v), want (\"\", nil)", dupTok, err)
	}

	client := newTOFUHTTPClient(t, srv.TLSFingerprintSHA256())
	if err := srv.Start(t.Context()); errors.Is(err, os.ErrPermission) {
		srv.ServeTestPipe(t.Context(), client)
	} else if err != nil {
		t.Fatalf("Server.Start: %v", err)
	}
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			t.Errorf("Server.Shutdown: %v", err)
		}
	})

	t.Cleanup(func() {
		client.CloseIdleConnections()
	})
	return srv, adminTok, client, noopAdv
}

func doJSON(t *testing.T, client *http.Client, method, endpoint, token string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint, rd)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, endpoint, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, endpoint, err)
	}
	if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, out); err != nil {
			t.Fatalf("decode response %s %s (HTTP %d): %v\nbody: %s", method, endpoint, resp.StatusCode, err, string(rawResp))
		}
	}
	return resp.StatusCode
}

func startMockWorker(
	t *testing.T,
	srv *manager.Server,
	client *http.Client,
	workerID string,
	workerToken string,
	profile worker.MockHardwareProfile,
) (*worker.WorkerAgent, *worker.MockBlenderExecutor, context.CancelFunc) {
	t.Helper()
	exec := worker.NewMockBlenderExecutor(worker.MockExecutorConfig{
		WorkerID:            workerID,
		Hostname:            workerID + ".lan",
		Profile:             profile,
		TaskLatency:         12 * time.Millisecond,
		WarmFrameLatency:    8 * time.Millisecond,
		ProgressiveSteps:    2,
		SimulatedPeakVRAMMB: 4096,
	})
	agent, err := worker.NewWorkerAgent(worker.WorkerAgentConfig{
		WorkerID:           workerID,
		ManagerURL:         srv.URL(),
		BearerToken:        workerToken,
		CacheDir:           t.TempDir(),
		Executor:           exec,
		HTTPClient:         client,
		HeartbeatInterval:  500 * time.Millisecond,
		PolicyPollInterval: 100 * time.Millisecond,
		ReconnectBackoff:   50 * time.Millisecond,
		IdleSecondsFunc:    func(context.Context) int { return 999 },
		OnBatteryFunc:      func(context.Context) bool { return false },
		UMAPressureFunc:    func(context.Context) worker.UMAPressure { return worker.UMAPressureNormal },
	})
	if err != nil {
		t.Fatalf("NewWorkerAgent(%s): %v", workerID, err)
	}
	wctx, wcancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(wctx)
	}()
	t.Cleanup(func() {
		wcancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	return agent, exec, wcancel
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestManagerTLSHealthAndEmbeddedSPA(t *testing.T) {
	srv, _, client, noopAdv := startTestManager(t)

	// 1. Verify self-signed ECDSA P-256 cert + SHA-256 fingerprint + mDNS TXT metadata.
	fp := srv.TLSFingerprintSHA256()
	if !protocol.IsValidSHA256Hex(fp) {
		t.Fatalf("invalid TLS fingerprint %q", fp)
	}
	if !noopAdv.Started || noopAdv.LastAd.TLSFingerprint != fp || noopAdv.LastAd.Port <= 0 {
		t.Fatalf("mDNS advertisement mismatch: started=%v ad=%+v", noopAdv.Started, noopAdv.LastAd)
	}
	if len(srv.CertPEM()) == 0 {
		t.Fatalf("expected non-empty PEM cert")
	}

	// 2. Verify public GET /api/v1/health over TOFU-pinned TLS.
	var health map[string]any
	status := doJSON(t, client, http.MethodGet, srv.URL()+"/api/v1/health", "", nil, &health)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/health status=%d want 200", status)
	}
	if health["status"] != "ok" || health["tls_fingerprint_sha256"] != fp || health["sqlite_wal"] != true {
		t.Fatalf("unexpected health response: %+v", health)
	}
	if health["mdns_service"] != "_rayflock._tcp.local." {
		t.Fatalf("unexpected mdns_service: %v", health["mdns_service"])
	}

	// 3. Verify embedded Web Monitor SPA on `/` and client-side routes.
	for _, route := range []string{"/", "/nodes", "/jobs", "/live", "/admin"} {
		resp, err := client.Get(srv.URL() + route)
		if err != nil {
			t.Fatalf("GET %s: %v", route, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d want 200", route, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s X-Content-Type-Options=%q want nosniff", route, got)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "http://") || strings.Contains(csp, "https://") {
			t.Fatalf("GET %s unexpected CSP (must enforce zero external CDNs): %q", route, csp)
		}
		if !strings.Contains(string(body), `<div id="root"></div>`) {
			t.Fatalf("GET %s did not return embedded SPA index.html", route)
		}
	}

	// 4. Unknown /api/* route must return 404 JSON APIError (never SPA HTML).
	var apiErr protocol.APIError
	status = doJSON(t, client, http.MethodGet, srv.URL()+"/api/v1/unknown-route", "", nil, &apiErr)
	if status != http.StatusNotFound || apiErr.Code != "NOT_FOUND" {
		t.Fatalf("unknown /api/ route: status=%d err=%+v", status, apiErr)
	}
}

func TestManagerTLSPersistenceAcrossRestart(t *testing.T) {
	dataDir := t.TempDir()

	srv1, err := manager.NewServer(manager.Config{
		ListenAddr: "127.0.0.1:0",
		DataDir:    dataDir,
	})
	if err != nil {
		t.Fatalf("NewServer #1: %v", err)
	}
	fp1 := srv1.TLSFingerprintSHA256()
	id1 := srv1.ManagerID()
	keyPath := filepath.Join(dataDir, "tls", "server.key")
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat server.key: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("server.key permissions = %o, want 0600", perm)
	}
	if err := srv1.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown #1: %v", err)
	}

	srv2, err := manager.NewServer(manager.Config{
		ListenAddr: "127.0.0.1:0",
		DataDir:    dataDir,
	})
	if err != nil {
		t.Fatalf("NewServer #2: %v", err)
	}
	defer func() { _ = srv2.Shutdown(t.Context()) }()

	if srv2.TLSFingerprintSHA256() != fp1 {
		t.Fatalf("TLS cert was not persisted across restart: got %s want %s", srv2.TLSFingerprintSHA256(), fp1)
	}
	if srv2.ManagerID() != id1 {
		t.Fatalf("ManagerID was not persisted across restart: got %s want %s", srv2.ManagerID(), id1)
	}
}

func TestManagerAuthLifecycleAndRBAC(t *testing.T) {
	_, adminTok, ts := newHandlerManager(t, manager.Config{})
	client := ts.Client()

	// 1. Unauthenticated access must return 401.
	for _, ep := range []string{"/api/v1/tokens", "/api/v1/nodes", "/api/v1/jobs", "/api/v1/sessions", "/api/v1/diagnostics/bundle"} {
		if status := doJSON(t, client, http.MethodGet, ts.URL+ep, "", nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s: status=%d want 401", ep, status)
		}
	}

	// 2. Admin mints a client token and two join tokens (one exchanged by token, one by 6-digit PIN).
	var cliTokResp struct {
		Token  string                   `json:"token"`
		Record protocol.AuthTokenRecord `json:"record"`
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tokens", adminTok, map[string]any{
		"role":       "client",
		"subject_id": "artist-workstation",
	}, &cliTokResp); st != http.StatusCreated {
		t.Fatalf("mint client token status=%d want 201", st)
	}
	if !strings.HasPrefix(cliTokResp.Token, protocol.TokenPrefixClient) {
		t.Fatalf("unexpected client token prefix: %q", cliTokResp.Token)
	}

	var joinResp1, joinResp2 struct {
		Token       string                   `json:"token"`
		PIN         string                   `json:"pin"`
		PairingCode string                   `json:"pairing_code"`
		Record      protocol.AuthTokenRecord `json:"record"`
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tokens", adminTok, map[string]any{
		"role":        "join",
		"subject_id":  "node-pair-1",
		"ttl_seconds": 600,
	}, &joinResp1); st != http.StatusCreated {
		t.Fatalf("mint join token #1 status=%d want 201", st)
	}
	if !strings.HasPrefix(joinResp1.Token, protocol.TokenPrefixJoin) || len(joinResp1.PIN) != 6 || len(joinResp1.PairingCode) != 7 {
		t.Fatalf("invalid join token #1 response: %+v", joinResp1)
	}

	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/tokens", adminTok, map[string]any{
		"role":        "join",
		"subject_id":  "node-pair-2",
		"ttl_seconds": 600,
	}, &joinResp2); st != http.StatusCreated {
		t.Fatalf("mint join token #2 status=%d want 201", st)
	}

	// 3. Exchange single-use join_token -> rf_wrk_ token; replay must return 401.
	var wrkJoin1 struct {
		WorkerID    string `json:"worker_id"`
		WorkerToken string `json:"worker_token"`
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/nodes/join", "", map[string]any{
		"join_token": joinResp1.Token,
		"worker_id":  "wrk-alpha",
	}, &wrkJoin1); st != http.StatusOK {
		t.Fatalf("join by token status=%d want 200", st)
	}
	if !strings.HasPrefix(wrkJoin1.WorkerToken, protocol.TokenPrefixWorker) {
		t.Fatalf("expected rf_wrk_ token, got %q", wrkJoin1.WorkerToken)
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/nodes/join", "", map[string]any{
		"join_token": joinResp1.Token,
		"worker_id":  "wrk-alpha-replay",
	}, nil); st != http.StatusUnauthorized {
		t.Fatalf("replayed join token status=%d want 401", st)
	}

	// 4. Exchange 6-digit formatted pairing_code ("123-456") -> rf_wrk_ token; replay must return 401.
	var wrkJoin2 struct {
		WorkerID    string `json:"worker_id"`
		WorkerToken string `json:"worker_token"`
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/nodes/join", "", map[string]any{
		"pin":       joinResp2.PairingCode,
		"worker_id": "wrk-beta",
	}, &wrkJoin2); st != http.StatusOK {
		t.Fatalf("join by PIN status=%d want 200", st)
	}
	if !strings.HasPrefix(wrkJoin2.WorkerToken, protocol.TokenPrefixWorker) {
		t.Fatalf("expected rf_wrk_ token via PIN, got %q", wrkJoin2.WorkerToken)
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/nodes/join", "", map[string]any{
		"pin":       joinResp2.PIN,
		"worker_id": "wrk-beta-replay",
	}, nil); st != http.StatusUnauthorized {
		t.Fatalf("replayed PIN status=%d want 401", st)
	}

	// 5. RBAC enforcement (403 Forbidden for wrong roles).
	if st := doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/tokens", cliTokResp.Token, nil, nil); st != http.StatusForbidden {
		t.Fatalf("client GET /api/v1/tokens status=%d want 403", st)
	}
	if st := doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/nodes", wrkJoin1.WorkerToken, nil, nil); st != http.StatusForbidden {
		t.Fatalf("worker GET /api/v1/nodes status=%d want 403", st)
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/jobs", wrkJoin1.WorkerToken, map[string]any{}, nil); st != http.StatusForbidden {
		t.Fatalf("worker POST /api/v1/jobs status=%d want 403", st)
	}

	// 6. Token listing (redacted: no token_hash in JSON) and revocation.
	var tokens []protocol.AuthTokenRecord
	if st := doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/tokens", adminTok, nil, &tokens); st != http.StatusOK || len(tokens) < 4 {
		t.Fatalf("GET /api/v1/tokens status=%d count=%d", st, len(tokens))
	}
	if st := doJSON(t, client, http.MethodDelete, ts.URL+"/api/v1/tokens/"+cliTokResp.Record.TokenID, adminTok, nil, nil); st != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/tokens status=%d want 204", st)
	}
	if st := doJSON(t, client, http.MethodGet, ts.URL+"/api/v1/nodes", cliTokResp.Token, nil, nil); st != http.StatusUnauthorized {
		t.Fatalf("revoked client token status=%d want 401", st)
	}
}

func TestManagerCASSingleZstdAndChunkedResumableUpload(t *testing.T) {
	_, adminTok, ts := newHandlerManager(t, manager.Config{})
	client := ts.Client()

	// 1. Single Zstd upload + missing check + identity & zstd downloads.
	payload1 := bytes.Repeat([]byte("RAYFLOCK-SCENE-GEOMETRY-DATA-0123456789"), 2048)
	sha1 := testutil.SHA256Hex(payload1)

	var missResp struct {
		Missing []string `json:"missing"`
		Present []string `json:"present"`
	}
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/cas/missing", adminTok, map[string]any{
		"hashes": []string{sha1},
	}, &missResp); st != http.StatusOK || len(missResp.Missing) != 1 || missResp.Missing[0] != sha1 {
		t.Fatalf("initial cas/missing: st=%d resp=%+v", st, missResp)
	}

	// Compress with zstd and PUT blob.
	var comp bytes.Buffer
	zw, _ := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
	_, _ = zw.Write(payload1)
	_ = zw.Close()

	putReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/cas/blobs/"+sha1, bytes.NewReader(comp.Bytes()))
	putReq.Header.Set("Authorization", "Bearer "+adminTok)
	putReq.Header.Set("Content-Encoding", "zstd")
	putReq.Header.Set("X-RayFlock-Size", fmt.Sprintf("%d", len(payload1)))
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT cas blob: %v", err)
	}
	var blobMeta protocol.BlobMeta
	_ = json.NewDecoder(putResp.Body).Decode(&blobMeta)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusCreated || blobMeta.SHA256 != sha1 || blobMeta.SizeBytes != int64(len(payload1)) {
		t.Fatalf("PUT cas blob failed: status=%d meta=%+v", putResp.StatusCode, blobMeta)
	}

	// Checksum mismatch must fail with 400.
	badReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/cas/blobs/"+testutil.SHA256Hex([]byte("other")), bytes.NewReader([]byte("corrupt")))
	badReq.Header.Set("Authorization", "Bearer "+adminTok)
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatalf("bad PUT: %v", err)
	}
	_, _ = io.Copy(io.Discard, badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("checksum mismatch status=%d want 400", badResp.StatusCode)
	}

	// Missing check should now report present.
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/cas/missing", adminTok, map[string]any{
		"hashes": []string{sha1},
	}, &missResp); st != http.StatusOK || len(missResp.Missing) != 0 || len(missResp.Present) != 1 {
		t.Fatalf("post-upload cas/missing: st=%d resp=%+v", st, missResp)
	}

	// Download with Accept-Encoding: zstd (raw zstd pass-through).
	getZstdReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/cas/blobs/"+sha1, nil)
	getZstdReq.Header.Set("Authorization", "Bearer "+adminTok)
	getZstdReq.Header.Set("Accept-Encoding", "zstd")
	getZstdResp, err := client.Do(getZstdReq)
	if err != nil {
		t.Fatalf("GET zstd blob: %v", err)
	}
	if getZstdResp.StatusCode != http.StatusOK || getZstdResp.Header.Get("Content-Encoding") != "zstd" {
		t.Fatalf("GET zstd blob: status=%d ce=%q", getZstdResp.StatusCode, getZstdResp.Header.Get("Content-Encoding"))
	}
	zr, _ := zstd.NewReader(getZstdResp.Body)
	gotDecomp, _ := io.ReadAll(zr)
	zr.Close()
	_ = getZstdResp.Body.Close()
	if !bytes.Equal(gotDecomp, payload1) {
		t.Fatalf("zstd downloaded content mismatch")
	}

	// Download without Accept-Encoding: zstd (transparent decompression to identity).
	getIDReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/cas/blobs/"+sha1, nil)
	getIDReq.Header.Set("Authorization", "Bearer "+adminTok)
	getIDResp, err := client.Do(getIDReq)
	if err != nil {
		t.Fatalf("GET identity blob: %v", err)
	}
	gotIdentity, _ := io.ReadAll(getIDResp.Body)
	_ = getIDResp.Body.Close()
	if getIDResp.StatusCode != http.StatusOK || getIDResp.Header.Get("Content-Encoding") != "" || !bytes.Equal(gotIdentity, payload1) {
		t.Fatalf("identity download failed: status=%d ce=%q len=%d", getIDResp.StatusCode, getIDResp.Header.Get("Content-Encoding"), len(gotIdentity))
	}

	// 2. Chunked resumable upload (3 chunks with zstd + resume verification + commit).
	largeData := make([]byte, 250000)
	for i := range largeData {
		largeData[i] = byte((i*31 + 7) % 251)
	}
	largeSHA := testutil.SHA256Hex(largeData)
	const chunkSize = 100000

	var upl protocol.ChunkedUpload
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/cas/uploads", adminTok, protocol.InitUploadRequest{
		TargetSHA256: largeSHA,
		TotalSize:    int64(len(largeData)),
		ChunkSize:    chunkSize,
		Codec:        protocol.CodecZstd,
	}, &upl); st != http.StatusCreated || upl.TotalChunks != 3 {
		t.Fatalf("init chunked upload: status=%d upl=%+v", st, upl)
	}

	uploadChunk := func(idx int) {
		start := idx * chunkSize
		end := start + chunkSize
		if end > len(largeData) {
			end = len(largeData)
		}
		chunk := largeData[start:end]
		cSHA := testutil.SHA256Hex(chunk)
		var cbuf bytes.Buffer
		w, _ := zstd.NewWriter(&cbuf, zstd.WithEncoderConcurrency(1))
		_, _ = w.Write(chunk)
		_ = w.Close()

		req, _ := http.NewRequestWithContext(
			t.Context(),
			http.MethodPut,
			fmt.Sprintf("%s/api/v1/cas/uploads/%s/chunks/%d", ts.URL, upl.UploadID, idx),
			bytes.NewReader(cbuf.Bytes()),
		)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Encoding", "zstd")
		req.Header.Set("X-RayFlock-Chunk-SHA256", cSHA)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("put chunk %d: %v", idx, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("put chunk %d status=%d want 200", idx, resp.StatusCode)
		}
	}

	uploadChunk(0)
	uploadChunk(1)

	// Re-init upload to verify resumable state reports received_chunks = [0, 1].
	var resumed protocol.ChunkedUpload
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/cas/uploads", adminTok, protocol.InitUploadRequest{
		TargetSHA256: largeSHA,
		TotalSize:    int64(len(largeData)),
		ChunkSize:    chunkSize,
		Codec:        protocol.CodecZstd,
	}, &resumed); st != http.StatusCreated || len(resumed.ReceivedChunks) != 2 {
		t.Fatalf("resume chunked upload: status=%d resumed=%+v", st, resumed)
	}

	uploadChunk(2)

	var committed protocol.BlobMeta
	if st := doJSON(t, client, http.MethodPost, ts.URL+"/api/v1/cas/uploads/"+upl.UploadID+"/commit", adminTok, nil, &committed); st != http.StatusCreated {
		t.Fatalf("commit chunked upload: status=%d", st)
	}
	if committed.SHA256 != largeSHA || committed.SizeBytes != int64(len(largeData)) {
		t.Fatalf("committed meta mismatch: %+v", committed)
	}

	// Verify full blob download matches original largeData.
	dlReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/cas/blobs/"+largeSHA, nil)
	dlReq.Header.Set("Authorization", "Bearer "+adminTok)
	dlResp, err := client.Do(dlReq)
	if err != nil {
		t.Fatalf("GET committed chunked blob: %v", err)
	}
	gotLarge, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || !bytes.Equal(gotLarge, largeData) {
		t.Fatalf("downloaded chunked blob mismatch: status=%d len=%d", dlResp.StatusCode, len(gotLarge))
	}
}

func TestManagerEndToEndClusterCyclesJobLiveSessionAndDoctor(t *testing.T) {
	srv, adminTok, client, _ := startTestManager(t)

	// 1. Mint client token & 3 worker credentials via real join endpoint.
	var cliTokResp struct {
		Token string `json:"token"`
	}
	if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/tokens", adminTok, map[string]any{
		"role":       "client",
		"subject_id": "blender-artist-01",
	}, &cliTokResp); st != http.StatusCreated {
		t.Fatalf("mint client token: status=%d", st)
	}
	cliTok := cliTokResp.Token

	joinWorker := func(workerID string) string {
		var jt struct {
			Token string `json:"token"`
		}
		if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/tokens", adminTok, map[string]any{
			"role":       "join",
			"subject_id": "join-" + workerID,
		}, &jt); st != http.StatusCreated {
			t.Fatalf("mint join token for %s: status=%d", workerID, st)
		}
		var res struct {
			WorkerToken string `json:"worker_token"`
		}
		if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/nodes/join", "", map[string]any{
			"join_token": jt.Token,
			"worker_id":  workerID,
		}, &res); st != http.StatusOK {
			t.Fatalf("join %s: status=%d", workerID, st)
		}
		return res.WorkerToken
	}

	tokBlackwell := joinWorker("wrk-blackwell-24gb")
	tokMacStudio := joinWorker("wrk-macstudio-64gb")
	tokLaptop := joinWorker("wrk-laptop-8gb")

	// 2. Connect 3 real WorkerAgents backed by MockBlenderExecutor profiles.
	_, _, _ = startMockWorker(t, srv, client, "wrk-blackwell-24gb", tokBlackwell, worker.ProfileBlackwell24GB)
	_, _, _ = startMockWorker(t, srv, client, "wrk-macstudio-64gb", tokMacStudio, worker.ProfileMacStudio64GB)
	_, _, _ = startMockWorker(t, srv, client, "wrk-laptop-8gb", tokLaptop, worker.ProfileLaptop8GB)

	waitForCondition(t, 5*time.Second, "all 3 mock workers ready", func() bool {
		var nodes []protocol.WorkerRecord
		st := doJSON(t, client, http.MethodGet, srv.URL()+"/api/v1/nodes?only_ready=true", cliTok, nil, &nodes)
		return st == http.StatusOK && len(nodes) == 3
	})

	// Pause Laptop 8GB via PUT /api/v1/nodes/{id}/policy so Blackwell 24GB + Mac Studio 64GB handle cluster job.
	var updatedLaptop protocol.WorkerRecord
	if st := doJSON(t, client, http.MethodPut, srv.URL()+"/api/v1/nodes/wrk-laptop-8gb/policy", adminTok, protocol.WorkerPolicy{
		LocalOverrideMode: "force_paused",
	}, &updatedLaptop); st != http.StatusOK || updatedLaptop.LocalOverrideMode != "force_paused" {
		t.Fatalf("update laptop policy: status=%d rec=%+v", st, updatedLaptop)
	}

	// 3. Connect real CompanionServer to Manager and upload scene manifest via Companion IPC.
	compSrv, err := companion.NewCompanionServer(companion.Config{
		IPCToken:      "test-ipc-token",
		ManagerURL:    srv.URL(),
		ManagerToken:  cliTok,
		ListenAddr:    "127.0.0.1:0",
		FrameCacheDir: t.TempDir(),
		HTTPClient:    client,
	})
	if err != nil {
		t.Fatalf("NewCompanionServer: %v", err)
	}
	compEP, err := compSrv.Start(t.Context())
	compClient := &http.Client{Timeout: 10 * time.Second}
	if errors.Is(err, os.ErrPermission) {
		ipc := httptest.NewTestServer(t, compSrv.Handler())
		compClient = ipc.Client()
		compEP = companion.EndpointInfo{Address: strings.TrimPrefix(ipc.URL, "http://"), Token: "test-ipc-token"}
	} else if err != nil {
		t.Fatalf("CompanionServer.Start: %v", err)
	}
	t.Cleanup(func() { _ = compSrv.Close() })

	sceneDir := t.TempDir()
	blendPath, _ := testutil.WriteTempFile(t, sceneDir, "main.blend", []byte("BLENDER-v503_RAYFLOCK_E2E_HERO_SCENE"))
	texPath, _ := testutil.WriteTempFile(t, sceneDir, "tex/albedo.png", testutil.DeterministicPNG(t, 32, 32, 7))

	uploadRes, err := compSrv.UploadManifest(t.Context(), companion.UploadManifestRequest{
		MainBlendPath:  "main.blend",
		BlenderVersion: "5.3.1",
		Files: []companion.LocalAssetFile{
			{VirtualPath: "main.blend", LocalPath: blendPath, Category: "blend"},
			{VirtualPath: "cas/tex/albedo.png", LocalPath: texPath, Category: "image"},
		},
	})
	if err != nil {
		t.Fatalf("Companion.UploadManifest: %v", err)
	}
	if uploadRes.UploadedCount != 3 { // main.blend + albedo.png + manifest JSON blob
		t.Fatalf("expected 3 uploaded blobs, got %d", uploadRes.UploadedCount)
	}

	// 4. Subscribe to live WS /api/v1/ws/events using `?token=` query parameter (as browser UI does).
	eventsURL := "wss://" + srv.Addr() + "/api/v1/ws/events?token=" + url.QueryEscape(cliTok)
	evConn, _, err := websocket.Dial(t.Context(), eventsURL, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatalf("dial /api/v1/ws/events: %v", err)
	}
	defer func() { _ = evConn.Close(websocket.StatusNormalClosure, "") }()

	var evMu sync.Mutex
	seenEventTypes := map[string]bool{}
	evCtx, evCancel := context.WithCancel(t.Context())
	defer evCancel()
	go func() {
		for {
			_, raw, rerr := evConn.Read(evCtx)
			if rerr != nil {
				return
			}
			var ev protocol.AuditEvent
			if json.Unmarshal(raw, &ev) == nil {
				evMu.Lock()
				seenEventTypes[ev.EventType] = true
				evMu.Unlock()
			}
		}
	}()

	// 5. Submit distributed STILL_CLUSTER_CYCLES job via Companion IPC proxy -> Manager.
	var createdJob protocol.Job
	jobReq := protocol.CreateJobRequest{
		Name:             "hero-blackwell-macstudio-still",
		Mode:             protocol.JobModeStillClusterCycles,
		Engine:           protocol.EngineCycles,
		FidelityTier:     protocol.FidelityVisual,
		FinalizerProfile: protocol.FinalizerReplayVerified,
		Priority:         80,
		BlenderVersion:   "5.3.1",
		ManifestHash:     uploadRes.ManifestHash,
		Spec: protocol.JobSpec{
			SceneName:     "Scene",
			CameraName:    "HeroCam",
			FrameStart:    1,
			FrameEnd:      1,
			FrameStep:     1,
			ResolutionX:   1920,
			ResolutionY:   1080,
			Samples:       96,
			Seed:          42,
			OutputFormat:  "PNG",
			DenoisePolicy: "UNIFIED_OIDN",
			PreferCluster: true,
			SliceSamples:  32,
			CASHashes:     uploadRes.CASHashes,
			Manifest:      &uploadRes.Manifest,
		},
	}
	if st := doJSON(t, compClient, http.MethodPost, "http://"+compEP.Address+"/ipc/v1/jobs/submit", compEP.Token, jobReq, &createdJob); st != http.StatusCreated {
		t.Fatalf("submit STILL_CLUSTER_CYCLES job via companion: status=%d", st)
	}
	if createdJob.Mode != protocol.JobModeStillClusterCycles {
		t.Fatalf("expected STILL_CLUSTER_CYCLES, got %s (notes=%v)", createdJob.Mode, createdJob.DegradeNotes)
	}

	// Wait for SCOUT_FRAME -> 3x RENDER_SAMPLE_RANGE -> FINALIZE_MERGE -> COMPLETED!
	var detail struct {
		Job       protocol.Job        `json:"job"`
		Tasks     []protocol.Task     `json:"tasks"`
		Artifacts []protocol.Artifact `json:"artifacts"`
	}
	waitForCondition(t, 12*time.Second, "STILL_CLUSTER_CYCLES job COMPLETED", func() bool {
		st := doJSON(t, client, http.MethodGet, srv.URL()+"/api/v1/jobs/"+createdJob.JobID, cliTok, nil, &detail)
		return st == http.StatusOK && detail.Job.State == protocol.JobCompleted
	})

	if detail.Job.CompletedSamples != 96 || detail.Job.ProgressPct != 100 || detail.Job.FinalArtifactID == "" {
		t.Fatalf("unexpected completed job stats: %+v", detail.Job)
	}
	type rangeKey struct {
		kind  protocol.TaskKind
		frame int
		start int
		count int
	}
	kindCounts := map[protocol.TaskKind]int{}
	completedRanges := map[rangeKey]bool{}
	completedWorkers := map[string]bool{}
	for _, tk := range detail.Tasks {
		if tk.State == protocol.TaskCompleted {
			kindCounts[tk.Kind]++
			completedRanges[rangeKey{tk.Kind, tk.FrameNum, tk.SampleStart, tk.SampleCount}] = true
			if tk.Kind == protocol.TaskRenderSampleRange && tk.AssignedWorkerID != "" {
				completedWorkers[tk.AssignedWorkerID] = true
			}
		}
	}
	for _, tk := range detail.Tasks {
		if tk.State == protocol.TaskCompleted {
			continue
		}
		// Any non-completed task must be a canceled losing sibling (either hedge or primary) of a completed range.
		if tk.State != protocol.TaskCanceled || !completedRanges[rangeKey{tk.Kind, tk.FrameNum, tk.SampleStart, tk.SampleCount}] {
			t.Fatalf("unexpected non-completed task without completed sibling: %+v", tk)
		}
	}
	if kindCounts[protocol.TaskScoutFrame] != 1 || kindCounts[protocol.TaskRenderSampleRange] != 3 || kindCounts[protocol.TaskFinalizeMerge] != 1 {
		t.Fatalf("unexpected completed task breakdown: %+v", kindCounts)
	}
	if len(completedWorkers) == 0 {
		t.Fatalf("expected sample range slices to record assigned workers")
	}

	// Find final artifact and download via GET /api/v1/jobs/{id}/artifacts/{name}.
	var finalArt *protocol.Artifact
	for i := range detail.Artifacts {
		if detail.Artifacts[i].Kind == protocol.ArtifactFinalOutput {
			finalArt = &detail.Artifacts[i]
			break
		}
	}
	if finalArt == nil {
		t.Fatalf("missing FINAL_OUTPUT artifact in %+v", detail.Artifacts)
	}

	artReq, _ := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		srv.URL()+"/api/v1/jobs/"+createdJob.JobID+"/artifacts/"+url.PathEscape(finalArt.Name),
		nil,
	)
	artReq.Header.Set("Authorization", "Bearer "+cliTok)
	artResp, err := client.Do(artReq)
	if err != nil {
		t.Fatalf("GET final artifact: %v", err)
	}
	artBytes, _ := io.ReadAll(artResp.Body)
	_ = artResp.Body.Close()
	if artResp.StatusCode != http.StatusOK || len(artBytes) < 16 || !bytes.HasPrefix(artBytes, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("unexpected final artifact response: status=%d len=%d ct=%q", artResp.StatusCode, len(artBytes), artResp.Header.Get("Content-Type"))
	}

	// Verify live WS events were broadcast.
	waitForCondition(t, 2*time.Second, "live WS events received", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return seenEventTypes["job_submitted"] && seenEventTypes["task_dispatched"] && seenEventTypes["task_complete"]
	})

	// 6. Test Render Set submission + Pause / Resume / Cancel REST lifecycle.
	var renderSetJobs []protocol.Job
	rsReq := protocol.CreateRenderSetRequest{
		Name: "lookdev-turntable",
		BaseJob: protocol.CreateJobRequest{
			Name:             "base",
			Mode:             protocol.JobModeStillSingle,
			Engine:           protocol.EngineCycles,
			FidelityTier:     protocol.FidelityVisual,
			FinalizerProfile: protocol.FinalizerNative,
			Priority:         10,
			BlenderVersion:   "5.3.1",
			ManifestHash:     uploadRes.ManifestHash,
			MinVRAMMB:        999999, // Hold in QUEUED so we can reliably pause/resume/cancel.
			Spec: protocol.JobSpec{
				FrameStart: 1, FrameEnd: 1, FrameStep: 1, Samples: 16,
				OutputFormat: "PNG", DenoisePolicy: "RAW_ONLY", CASHashes: uploadRes.CASHashes,
			},
		},
		Variants: []protocol.RenderSetVariant{
			{Name: "CamA", SceneName: "Scene", CameraName: "CamA", ViewLayer: "Main", FrameStart: 1, FrameEnd: 1, FrameStep: 1},
			{Name: "CamB", SceneName: "Scene", CameraName: "CamB", ViewLayer: "Main", FrameStart: 1, FrameEnd: 1, FrameStep: 1},
		},
	}
	if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/render-sets", cliTok, rsReq, &renderSetJobs); st != http.StatusCreated || len(renderSetJobs) != 2 {
		t.Fatalf("POST /api/v1/render-sets: status=%d count=%d", st, len(renderSetJobs))
	}
	j0 := renderSetJobs[0].JobID
	var pausedJob, resumedJob, canceledJob protocol.Job
	if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/jobs/"+j0+"/pause", cliTok, map[string]any{"mode": "GRACEFUL"}, &pausedJob); st != http.StatusOK || pausedJob.State != protocol.JobPaused {
		t.Fatalf("pause job: status=%d state=%s", st, pausedJob.State)
	}
	if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/jobs/"+j0+"/resume", cliTok, nil, &resumedJob); st != http.StatusOK || resumedJob.State != protocol.JobQueued {
		t.Fatalf("resume job: status=%d state=%s", st, resumedJob.State)
	}
	if st := doJSON(t, client, http.MethodDelete, srv.URL()+"/api/v1/jobs/"+j0, cliTok, nil, &canceledJob); st != http.StatusOK || canceledJob.State != protocol.JobCanceled {
		t.Fatalf("cancel job: status=%d state=%s", st, canceledJob.State)
	}
	_ = doJSON(t, client, http.MethodDelete, srv.URL()+"/api/v1/jobs/"+renderSetJobs[1].JobID, cliTok, nil, nil)

	// 7. Full Live Viewport Warm Session over direct WS `/api/v1/ws/sessions/{id}` with rapid diffs -> 36B RFVF frames!
	var sess protocol.WarmSession
	if st := doJSON(t, client, http.MethodPost, srv.URL()+"/api/v1/sessions", cliTok, protocol.CreateSessionRequest{
		Name:            "live-orbit-viewport",
		ManifestHash:    uploadRes.ManifestHash,
		BlenderVersion:  "5.3.1",
		Engine:          protocol.EngineCycles,
		PreferredWorker: "wrk-blackwell-24gb",
		CASHashes:       uploadRes.CASHashes,
		ResolutionX:     640,
		ResolutionY:     360,
	}, &sess); st != http.StatusCreated || sess.SessionID == "" {
		t.Fatalf("POST /api/v1/sessions: status=%d sess=%+v", st, sess)
	}

	// Wait until worker finishes provisioning and transitions session to WARM.
	waitForCondition(t, 5*time.Second, "warm session ready", func() bool {
		var cur protocol.WarmSession
		st := doJSON(t, client, http.MethodGet, srv.URL()+"/api/v1/sessions/"+sess.SessionID, cliTok, nil, &cur)
		return st == http.StatusOK && cur.State == protocol.SessionWarm
	})

	sessWSURL := "wss://" + srv.Addr() + "/api/v1/ws/sessions/" + url.PathEscape(sess.SessionID) + "?token=" + url.QueryEscape(cliTok)
	sessConn, _, err := websocket.Dial(t.Context(), sessWSURL, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatalf("dial /api/v1/ws/sessions/%s: %v", sess.SessionID, err)
	}
	sessConn.SetReadLimit(int64(protocol.RFVFHeaderSize + protocol.MaxFramePayloadBytes))

	// Send 15 rapid HOT camera diffs (rev 1..15) and verify monotonic 36B RFVF binary frame delivery reaching rev=15.
	const targetRev uint64 = 15
	for rev := uint64(1); rev <= targetRev; rev++ {
		diff := protocol.SessionDiff{
			SessionID: sess.SessionID,
			Epoch:     sess.Epoch,
			Rev:       rev,
			Class:     protocol.DiffHot,
			Camera: &protocol.CameraPatch{
				Name:        "ViewportCamera",
				MatrixWorld: [16]float64{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, float64(rev) * 0.1, -4, 2, 1},
				LensMM:      50.0,
				SensorWidth: 72.0,
				ClipStart:   0.1,
				ClipEnd:     1000.0,
			},
		}
		rawDiff, _ := json.Marshal(diff)
		if err := sessConn.Write(t.Context(), websocket.MessageText, rawDiff); err != nil {
			t.Fatalf("send diff rev=%d: %v", rev, err)
		}
	}

	readDeadlineCtx, readCancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer readCancel()
	var lastRev uint64
	gotTargetFinal := false
	for !gotTargetFinal {
		mtype, raw, rerr := sessConn.Read(readDeadlineCtx)
		if rerr != nil {
			t.Fatalf("reading RFVF frames from session WS (lastRev=%d): %v", lastRev, rerr)
		}
		if mtype != websocket.MessageBinary {
			continue
		}
		frame, derr := protocol.DecodeBinaryFrame(raw)
		if derr != nil {
			t.Fatalf("DecodeBinaryFrame: %v", derr)
		}
		if uint64(frame.Header.Epoch) != sess.Epoch {
			t.Fatalf("unexpected frame epoch %d want %d", frame.Header.Epoch, sess.Epoch)
		}
		if frame.Header.Rev < lastRev {
			t.Fatalf("non-monotonic RFVF rev: got %d after %d", frame.Header.Rev, lastRev)
		}
		lastRev = frame.Header.Rev
		if frame.Header.Rev == targetRev && (frame.Header.Flags&protocol.FrameFlagFinal) != 0 {
			if len(frame.Payload) == 0 {
				t.Fatalf("empty RFVF frame payload")
			}
			gotTargetFinal = true
		}
	}
	_ = sessConn.Close(websocket.StatusNormalClosure, "")

	var closedSess protocol.WarmSession
	if st := doJSON(t, client, http.MethodDelete, srv.URL()+"/api/v1/sessions/"+sess.SessionID, cliTok, nil, &closedSess); st != http.StatusOK || closedSess.State != protocol.SessionClosed {
		t.Fatalf("DELETE /api/v1/sessions: status=%d sess=%+v", st, closedSess)
	}

	// 8. Also verify CompanionServer's SessionBridge end-to-end against Manager!
	var compSess protocol.WarmSession
	if st := doJSON(t, compClient, http.MethodPost, "http://"+compEP.Address+"/ipc/v1/sessions/start", compEP.Token, protocol.CreateSessionRequest{
		Name:            "companion-bridge-session",
		ManifestHash:    uploadRes.ManifestHash,
		BlenderVersion:  "5.3.1",
		Engine:          protocol.EngineCycles,
		PreferredWorker: "wrk-macstudio-64gb",
		CASHashes:       uploadRes.CASHashes,
	}, &compSess); st != http.StatusCreated {
		t.Fatalf("companion start session: status=%d", st)
	}
	waitForCondition(t, 5*time.Second, "companion warm session ready", func() bool {
		var cur protocol.WarmSession
		st := doJSON(t, client, http.MethodGet, srv.URL()+"/api/v1/sessions/"+compSess.SessionID, cliTok, nil, &cur)
		return st == http.StatusOK && cur.State == protocol.SessionWarm
	})
	if st := doJSON(t, compClient, http.MethodPost, "http://"+compEP.Address+"/ipc/v1/sessions/"+compSess.SessionID+"/diff", compEP.Token, protocol.SessionDiff{
		Class: protocol.DiffHot,
		Camera: &protocol.CameraPatch{
			Name:        "Cam",
			MatrixWorld: [16]float64{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, -3, 1.5, 1},
			LensMM:      35.0,
			SensorWidth: 36.0,
			ClipStart:   0.1,
			ClipEnd:     500.0,
		},
	}, nil); st != http.StatusAccepted {
		t.Fatalf("companion push diff: status=%d", st)
	}
	waitForCondition(t, 5*time.Second, "companion polled RFVF frame", func() bool {
		var poll companion.FramePollResponse
		st := doJSON(t, compClient, http.MethodGet, "http://"+compEP.Address+"/ipc/v1/sessions/"+compSess.SessionID+"/frame", compEP.Token, nil, &poll)
		return st == http.StatusOK && poll.FrameSeq >= 1 && poll.Header.Rev == 1 && poll.PayloadSize > 0
	})
	_ = doJSON(t, compClient, http.MethodDelete, "http://"+compEP.Address+"/ipc/v1/sessions/"+compSess.SessionID, compEP.Token, nil, nil)

	// 9. Diagnostics bundle redaction test: inject sensitive canary strings into audit log,
	//    fetch GET /api/v1/diagnostics/bundle, verify valid tar.gz and ZERO secret leaks!
	_ = srv.Store().AppendAuditEvent(t.Context(), protocol.AuditEvent{
		EntityType: "security_canary",
		EntityID:   "canary-1",
		EventType:  "canary_test",
		Payload: json.RawMessage(fmt.Sprintf(
			`{"token":%q,"worker_token":%q,"join_token":"rf_join_secretcanary9999","authorization":"Bearer rf_cli_leakedcanary123456","note":"path=/Users/secretartist/project.blend key=-----BEGIN EC PRIVATE KEY-----\nSECRET\n-----END EC PRIVATE KEY-----"}`,
			adminTok, tokBlackwell,
		)),
		CreatedAt: time.Now().UTC(),
	})

	diagReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+"/api/v1/diagnostics/bundle", nil)
	diagReq.Header.Set("Authorization", "Bearer "+adminTok)
	diagResp, err := client.Do(diagReq)
	if err != nil {
		t.Fatalf("GET /api/v1/diagnostics/bundle: %v", err)
	}
	tarGzBytes, _ := io.ReadAll(diagResp.Body)
	_ = diagResp.Body.Close()
	if diagResp.StatusCode != http.StatusOK || diagResp.Header.Get("Content-Type") != "application/gzip" {
		t.Fatalf("diagnostics bundle response: status=%d ct=%q", diagResp.StatusCode, diagResp.Header.Get("Content-Type"))
	}

	gzr, err := gzip.NewReader(bytes.NewReader(tarGzBytes))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = gzr.Close() }()
	tr := tar.NewReader(gzr)

	foundFiles := map[string]string{}
	for {
		hdr, terr := tr.Next()
		if terr == io.EOF {
			break
		}
		if terr != nil {
			t.Fatalf("tar.Next: %v", terr)
		}
		content, rerr := io.ReadAll(tr)
		if rerr != nil {
			t.Fatalf("read tar entry %s: %v", hdr.Name, rerr)
		}
		if !json.Valid(content) {
			t.Fatalf("diagnostics file %s is not valid JSON: %s", hdr.Name, string(content))
		}
		foundFiles[hdr.Name] = string(content)
	}

	for _, required := range []string{"summary.json", "workers.json", "jobs.json", "audit_events.json", "runtime.json"} {
		if _, ok := foundFiles[required]; !ok {
			t.Fatalf("diagnostics bundle missing %s (found: %v)", required, foundFiles)
		}
	}

	forbiddenSubstrings := []string{
		"rf_adm_",
		"rf_wrk_",
		"rf_cli_",
		"rf_join_",
		"BEGIN EC PRIVATE KEY",
		"/Users/secretartist",
		adminTok,
		cliTok,
		tokBlackwell,
	}
	for fname, body := range foundFiles {
		for _, forbidden := range forbiddenSubstrings {
			if strings.Contains(body, forbidden) {
				t.Fatalf("diagnostics bundle file %s leaked sensitive value %q", fname, forbidden)
			}
		}
	}
}

func TestEventHubNonBlockingSlowSubscriber(t *testing.T) {
	hub := manager.NewEventHub(4)
	defer hub.Close()

	slowCh, unsubSlow := hub.Subscribe(t.Context())
	defer unsubSlow()
	fastCh, unsubFast := hub.Subscribe(t.Context())
	defer unsubFast()

	if hub.SubscriberCount() != 2 {
		t.Fatalf("SubscriberCount=%d want 2", hub.SubscriberCount())
	}

	// Publish far more events than slowCh's buffer while never reading slowCh: must never block!
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 50; i++ {
			hub.Publish(protocol.AuditEvent{
				EntityType: "job",
				EntityID:   fmt.Sprintf("job-%d", i),
				EventType:  "task_progress",
			})
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("EventHub.Publish blocked on slow subscriber")
	}

	// Fast reader should see newest retained events; slow reader retained latest window.
	var lastFast int64
	for len(fastCh) > 0 {
		ev := <-fastCh
		if ev.Seq <= lastFast {
			t.Fatalf("non-monotonic event seq: %d <= %d", ev.Seq, lastFast)
		}
		lastFast = ev.Seq
	}
	if lastFast != 50 {
		t.Fatalf("expected newest retained seq=50, got %d", lastFast)
	}
	if len(slowCh) != 4 {
		t.Fatalf("expected slow subscriber buffer retained 4 newest events, got %d", len(slowCh))
	}
}

func newHandlerManager(t *testing.T, cfg manager.Config) (*manager.Server, string, *httptest.Server) {
	t.Helper()
	cfg.DataDir = t.TempDir()
	srv, err := manager.NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	token, err := srv.BootstrapAdminToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return srv, token, httptest.NewTestServer(t, srv.Handler())
}

func TestManagerScopeAndTaskRedaction(t *testing.T) {
	srv, admin, ts := newHandlerManager(t, manager.Config{})
	hc := ts.Client()
	var client struct {
		Token string `json:"token"`
	}
	if st := doJSON(t, hc, "POST", ts.URL+"/api/v1/tokens", admin, map[string]any{
		"role": "client", "subject_id": "artist", "scopes": []string{"jobs:read"},
	}, &client); st != http.StatusCreated {
		t.Fatal(st)
	}
	for _, route := range []string{"nodes", "diagnostics/bundle", "ws/events"} {
		if st := doJSON(t, hc, "GET", ts.URL+"/api/v1/"+route, client.Token, nil, nil); st != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403", route, st)
		}
	}
	job := protocol.Job{JobID: "test", Mode: protocol.JobModeStillSingle, Engine: protocol.EngineCycles, FidelityTier: protocol.FidelityVisual, FinalizerProfile: protocol.FinalizerNative}
	tasks := []protocol.Task{{TaskID: "one", Kind: protocol.TaskRenderFrame, LeaseToken: "hidden-1"}, {TaskID: "two", Kind: protocol.TaskRenderFrame, LeaseToken: "hidden-2"}}
	if err := srv.Store().CreateJobWithTasksAndPins(t.Context(), job, tasks, nil); err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Tasks []protocol.Task `json:"tasks"`
	}
	if st := doJSON(t, hc, "GET", ts.URL+"/api/v1/jobs/test", client.Token, nil, &detail); st != 200 || len(detail.Tasks) != 2 {
		t.Fatalf("job detail: %d, %+v", st, detail)
	}
	for _, task := range detail.Tasks {
		if task.LeaseToken != "" {
			t.Fatal("task detail leaked lease token")
		}
		stored, err := srv.Store().GetTask(t.Context(), task.TaskID)
		if err != nil || stored.LeaseToken == "" {
			t.Fatal("task lease lost in store", err)
		}
	}
}

func TestDoctorRedactionCanaries(t *testing.T) {
	srv, _, _ := newHandlerManager(t, manager.Config{})
	lines := []string{
		"https://userCanary:passCanary@render.test:8443/path",
		"Cookie: id=cookieCanary; other=secondCanary",
		"Set-Cookie: session=setCanary; HttpOnly",
		`{"pin":"135791","pairing_code":"246802"}`,
		`{"pairing_code":"357-913"}`,
		`C:\Users\winCanary\scene.blend`,
		`C:\\Users\\escapeCanary\\scene.blend`,
	}
	for _, line := range lines {
		got := manager.RedactText(line)
		for _, secret := range []string{"Canary", "135791", "246802", "357-913"} {
			if strings.Contains(got, secret) {
				t.Errorf("redaction failed: %s", got)
			}
		}
	}
	payload, err := json.Marshal(map[string]any{
		"lines": lines, "pin": 135791, "pairing_code": "246802",
		"nested": []any{map[string]any{
			"password": "passwordCanary", "lease_token": "leaseCanary", "Set-Cookie": []string{"headerCanary"},
			"Cookie": "rawCanary", "Authorization": "authCanary", "api_key": "keyCanary",
		}}, "public": "safe-data",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Store().AppendAuditEvent(t.Context(), protocol.AuditEvent{EntityType: "probe", EntityID: "asset", EventType: "test", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := srv.BuildDiagnosticsBundle(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			t.Fatal("missing audit_events.json")
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name != "audit_events.json" {
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil || !json.Valid(raw) || !bytes.Contains(raw, []byte("safe-data")) {
			t.Fatalf("broken diagnostics: %s %v", raw, err)
		}
		for _, secret := range []string{"Canary", "135791", "246802", "357-913"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("leak %q in %s", secret, raw)
			}
		}
		break
	}
}

func TestEventHubAlreadyCanceled(t *testing.T) {
	h := manager.NewEventHub(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 500 {
		ch, unsub := h.Subscribe(ctx)
		unsub()
		unsub()
		if _, ok := <-ch; ok {
			t.Fatal("subscription still open")
		}
	}
	if h.SubscriberCount() != 0 {
		t.Fatal("subscriptions leaked")
	}
}

type recordingSessions struct {
	contracts.SessionCoordinator
	renewals chan string
	frames   chan string
}

func (s *recordingSessions) RenewLease(ctx context.Context, id string) (time.Time, error) {
	select {
	case s.renewals <- id:
		return time.Now().Add(time.Minute), nil
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
}
func (s *recordingSessions) SubscribeFrames(context.Context, string) (<-chan []byte, <-chan protocol.SessionEvent, func(), error) {
	return make(chan []byte), make(chan protocol.SessionEvent), func() {}, nil
}
func (s *recordingSessions) HandleWorkerFrame(id string, b []byte) {
	s.frames <- id + ":" + string(b[protocol.RFVFHeaderSize:])
}
func (s *recordingSessions) CloseSession(context.Context, string, string) error { return nil }

func dialHandler(t *testing.T, ts *httptest.Server, token, route string) *websocket.Conn {
	t.Helper()
	client := ts.Client()
	c, _, err := websocket.Dial(t.Context(), "ws://example.com/api/v1/ws/"+route, &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func TestManagerWSKeepalive(t *testing.T) {
	for _, tc := range []struct {
		typ string
		ttl time.Duration
	}{{"ping", time.Minute}, {"keepalive", time.Minute}, {"", 120 * time.Millisecond}} {
		t.Run(tc.typ+"-renew", func(t *testing.T) {
			rec := &recordingSessions{renewals: make(chan string, 8)}
			_, admin, ts := newHandlerManager(t, manager.Config{Sessions: rec, SessionLeaseTTL: tc.ttl})
			c := dialHandler(t, ts, admin, "sessions/viewport")
			for i := range 2 {
				if i == 1 && tc.typ != "" {
					if err := c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"`+tc.typ+`"}`)); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case id := <-rec.renewals:
					if id != "viewport" {
						t.Fatal(id)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("lease was not renewed")
				}
			}
		})
	}
}

func TestManagerWSWorkerOwnershipAndReplacement(t *testing.T) {
	rec := &recordingSessions{frames: make(chan string, 8)}
	srv, admin, ts := newHandlerManager(t, manager.Config{Sessions: rec})
	ctx := t.Context()
	for _, id := range []string{"first", "second"} {
		if err := srv.Store().UpsertWorker(ctx, protocol.WorkerRecord{WorkerID: id, Status: protocol.WorkerReady}); err != nil {
			t.Fatal(err)
		}
		if err := srv.Store().CreateSessionWithPins(ctx, protocol.WarmSession{SessionID: "live-" + id, AssignedWorkerID: id, Engine: protocol.EngineCycles}, nil); err != nil {
			t.Fatal(err)
		}
	}
	send := func(c *websocket.Conn, msg string) {
		t.Helper()
		if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	hello := func(host string) *websocket.Conn {
		c := dialHandler(t, ts, admin, "worker")
		send(c, `{"type":"hello","capabilities":{"worker_id":"first","hostname":"`+host+`"},"heartbeat":{"status":"ready","active_session_id":"live-second"}}`)
		waitForCondition(t, 2*time.Second, "registered worker", func() bool {
			w, err := srv.Store().GetWorker(ctx, "first")
			return err == nil && w.Hostname == host && w.ActiveSessionID != "live-second" && w.Status == protocol.WorkerReady
		})
		return c
	}
	old := hello("old")
	current := hello("new")
	_ = old.CloseNow()
	frame := func(payload string) {
		data, err := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Width: 1, Height: 1}, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		if err := current.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
	}
	frame("spoof-hello")
	send(current, `{"type":"session_event","session_event":{"type":"state_changed","session_id":"live-second"}}`)
	frame("spoof-event")
	send(current, `{"type":"heartbeat","heartbeat":{"status":"ready","active_session_id":"live-second"}}`)
	frame("spoof-heartbeat")
	send(current, `{"type":"heartbeat","heartbeat":{"status":"ready","active_session_id":"live-first"}}`)
	frame("owned")
	select {
	case got := <-rec.frames:
		if got != "live-first:owned" {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing authorized frame")
	}
	w, err := srv.Store().GetWorker(ctx, "first")
	if err != nil || w.Status != protocol.WorkerReady || w.ActiveSessionID != "live-first" {
		t.Fatalf("replacement lost: %+v %v", w, err)
	}
}

func sendWorkerJSON(t *testing.T, c *websocket.Conn, msg protocol.WorkerClientMsg) {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(t.Context(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
}

func readWorkerCommand(t *testing.T, c *websocket.Conn, typ string) protocol.WorkerServerMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, raw, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var msg protocol.WorkerServerMsg
	if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != typ {
		t.Fatalf("expected %s, got %s (%v)", typ, raw, err)
	}
	return msg
}

func TestManagerWorkerSessionSwitchAndClose(t *testing.T) {
	const ttl = 600 * time.Millisecond
	srv, admin, ts := newHandlerManager(t, manager.Config{SessionLeaseTTL: ttl})
	ctx := t.Context()
	c := dialHandler(t, ts, admin, "worker")
	caps, err := worker.NewMockBlenderExecutor(worker.MockExecutorConfig{WorkerID: "gpu", Profile: worker.ProfileBlackwell24GB}).Probe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sendWorkerJSON(t, c, protocol.WorkerClientMsg{Type: "hello", Capabilities: &caps, Heartbeat: &protocol.WorkerHeartbeat{Status: protocol.WorkerReady}})
	readWorkerCommand(t, c, "hello_ack")
	put := func(raw []byte) string {
		t.Helper()
		hash := testutil.SHA256Hex(raw)
		if _, err := srv.CAS().PutStream(ctx, hash, int64(len(raw)), protocol.CodecIdentity, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	manifest, err := json.Marshal(protocol.Manifest{SchemaVersion: 1, MainBlendPath: "scene.blend", BlenderVersion: "5.3.1", Entries: []protocol.ManifestEntry{
		{VirtualPath: "scene.blend", SHA256: put([]byte("scene")), SizeBytes: 5},
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := protocol.CreateSessionRequest{ManifestHash: put(manifest), BlenderVersion: "5.3.1", Engine: protocol.EngineCycles}
	url := ts.URL + "/api/v1/sessions"
	start := func() string {
		t.Helper()
		var s protocol.WarmSession
		if st := doJSON(t, ts.Client(), "POST", url, admin, req, &s); st != http.StatusCreated {
			t.Fatal(st)
		}
		if cmd := readWorkerCommand(t, c, "start_session"); cmd.Session == nil || cmd.Session.SessionID != s.SessionID {
			t.Fatal("wrong start command")
		}
		return s.SessionID
	}
	event := func(id, kind string, state protocol.SessionState) {
		t.Helper()
		sendWorkerJSON(t, c, protocol.WorkerClientMsg{Type: "session_event", SessionEvent: &protocol.SessionEvent{Type: kind, SessionID: id, Epoch: 1, State: state}})
	}
	frame := func(payload string) {
		t.Helper()
		data, err := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Width: 1, Height: 1}, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
	}
	a := start()
	event(a, "state_changed", protocol.SessionWarm)
	waitForCondition(t, 2*time.Second, "warm A", func() bool {
		s, err := srv.Store().GetSession(ctx, a)
		return err == nil && s.State == protocol.SessionWarm
	})
	if st := doJSON(t, ts.Client(), "DELETE", url+"/"+a, admin, nil, nil); st != http.StatusOK {
		t.Fatal(st)
	}
	readWorkerCommand(t, c, "stop_session")
	b := start()
	viewer := dialHandler(t, ts, admin, "sessions/"+b)
	frame("late A")
	sendWorkerJSON(t, c, protocol.WorkerClientMsg{Type: "heartbeat", Heartbeat: &protocol.WorkerHeartbeat{Status: protocol.WorkerReady, ActiveSessionID: b}})
	event(b, "state_changed", protocol.SessionWarm)
	frame("premature B")
	event(a, "closed", protocol.SessionClosed)
	frame("still awaiting B")
	event(b, "state_changed", protocol.SessionWarm)
	frame("authorized B")
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for {
		typ, data, err := viewer.Read(readCtx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageBinary {
			if got := string(data[protocol.RFVFHeaderSize:]); got != "authorized B" {
				t.Fatalf("frame leaked into B: %s", got)
			}
			break
		}
	}
	event(b, "closed", protocol.SessionClosed)
	waitForCondition(t, 2*time.Second, "worker closed B", func() bool {
		s, err := srv.Store().GetSession(ctx, b)
		return err == nil && s.State == protocol.SessionClosed
	})
	closed, err := srv.Store().GetSession(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := viewer.Read(readCtx); err != nil {
			if readCtx.Err() != nil {
				t.Fatalf("viewer remained open: %v", err)
			}
			break
		}
	}
	time.Sleep(ttl/3 + 20*time.Millisecond)
	after, err := srv.Store().GetSession(ctx, b)
	if err != nil || !after.LeaseExpiresAt.Equal(closed.LeaseExpiresAt) {
		t.Fatal("closed session kept renewing", err)
	}
}

func TestManagerWorkerPolicyOwnership(t *testing.T) {
	srv, admin, ts := newHandlerManager(t, manager.Config{})
	for _, id := range []string{"mine", "other"} {
		if err := srv.Store().UpsertWorker(t.Context(), protocol.WorkerRecord{WorkerID: id, Status: protocol.WorkerReady,
			GPUDevices: []protocol.GPUDeviceInfo{{UUID: "one", Enabled: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	var token struct{ Token string }
	if st := doJSON(t, ts.Client(), "POST", ts.URL+"/api/v1/tokens", admin, map[string]any{"role": "worker", "subject_id": "mine"}, &token); st != http.StatusCreated {
		t.Fatal(st)
	}
	url := ts.URL + "/api/v1/nodes/"
	var rec protocol.WorkerRecord
	patch := map[string]any{"status": "idle_paused", "enabled_gpu_uuids": []string{}, "local_override_mode": "force_paused", "cpu_thread_limit": 4, "vram_reserved_user_mb": 800, "allow_autoexec": true}
	if st := doJSON(t, ts.Client(), "PUT", url+"mine/policy", token.Token, patch, &rec); st != http.StatusOK || rec.Status != protocol.WorkerIdlePaused ||
		len(rec.GPUDevices) != 1 || rec.GPUDevices[0].Enabled || rec.CPUThreadLimit != 4 || rec.VRAMReservedUserMB != 800 ||
		!rec.AllowAutoexec || rec.LocalOverrideMode != "force_paused" {
		t.Fatalf("own policy status %d: %+v", st, rec)
	}
	for input, want := range map[string]protocol.WorkerStatus{
		"PAUSED_BY_USER": protocol.WorkerIdlePaused, "DRAINING": protocol.WorkerDraining,
		"OFFLINE": protocol.WorkerOffline, "READY": protocol.WorkerReady,
	} {
		if st := doJSON(t, ts.Client(), "PUT", url+"mine/policy", token.Token, map[string]any{"status": input}, &rec); st != http.StatusOK || rec.Status != want {
			t.Fatalf("status %s: HTTP %d, got %s", input, st, rec.Status)
		}
	}
	for _, test := range []struct {
		id    string
		patch map[string]any
	}{
		{"other", patch},
		{"mine", map[string]any{"schedule_grid": map[string]any{}}},
		{"mine", map[string]any{"shared_mounts": map[string]string{"foo": "bar"}}},
		{"mine", map[string]any{"schedule_grid": nil}},
		{"mine", map[string]any{"status": "maintenance"}},
		{"mine", map[string]any{"status": "detected"}},
	} {
		if st := doJSON(t, ts.Client(), "PUT", url+test.id+"/policy", token.Token, test.patch, nil); st != http.StatusForbidden {
			t.Fatalf("%+v: %d", test, st)
		}
	}
	if st := doJSON(t, ts.Client(), "PUT", url+"other/policy", admin, map[string]any{"status": "maintenance", "shared_mounts": map[string]string{"foo": "bar"}}, &rec); st != http.StatusOK || rec.SharedMounts["foo"] != "bar" {
		t.Fatal("admin policy rejected", st)
	}
}

type codecSessions struct {
	contracts.SessionCoordinator
	codecs chan string
}

func (s *codecSessions) CreateSession(_ context.Context, req protocol.CreateSessionRequest, _ string) (protocol.WarmSession, error) {
	s.codecs <- req.Codec
	return protocol.WarmSession{SessionID: "viewport"}, nil
}
func TestManagerSessionCodec(t *testing.T) {
	s := &codecSessions{codecs: make(chan string, 3)}
	_, admin, ts := newHandlerManager(t, manager.Config{Sessions: s})
	for raw, want := range map[string]string{"": "WEBP_SDR8", " rgba16f_zstd ": "RGBA16F_ZSTD", "unknown": ""} {
		st := doJSON(t, ts.Client(), "POST", ts.URL+"/api/v1/sessions", admin, map[string]any{"codec": raw}, nil)
		if want == "" {
			if st != http.StatusBadRequest || len(s.codecs) != 0 {
				t.Fatal("invalid codec accepted", st)
			}
		} else if st != http.StatusCreated || len(s.codecs) != 1 || <-s.codecs != want {
			t.Fatal("codec not forwarded", raw, st)
		}
	}
}

func TestManagerAdminKeyProvisioningAndRotation(t *testing.T) {
	srv, admin, ts := newHandlerManager(t, manager.Config{})
	hc := ts.Client()
	api := ts.URL + "/api/v1"
	first, second := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	mint := func(role string, key []byte) string {
		t.Helper()
		var resp struct{ Record protocol.AuthTokenRecord }
		if st := doJSON(t, hc, "POST", api+"/tokens", admin, map[string]any{"role": role, "subject_id": "signer", "pubkey_ed25519": key}, &resp); st != http.StatusCreated {
			t.Fatal(st)
		}
		return resp.Record.TokenID
	}
	one, duplicate := mint("admin", first), mint("admin", first)
	mint("client", second)
	past := time.Now().Add(-time.Hour)
	if err := srv.Store().CreateToken(t.Context(), protocol.AuthTokenRecord{
		TokenID: "expired", Role: protocol.RoleAdmin, TokenPrefix: "expired", TokenHash: []byte{1}, SubjectID: "former", PubKeyEd25519: second, ExpiresAt: &past,
	}); err != nil {
		t.Fatal(err)
	}
	pin, err := srv.CreateStartupPairingPIN(t.Context(), "node", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var join struct {
		Token string   `json:"worker_token"`
		Keys  [][]byte `json:"admin_public_keys"`
	}
	if st := doJSON(t, hc, "POST", api+"/nodes/join", "", map[string]any{"worker_id": "node", "pin": pin}, &join); st != http.StatusOK || len(join.Keys) != 1 || !bytes.Equal(join.Keys[0], first) {
		t.Fatalf("join keys %x status %d", join.Keys, st)
	}
	c := dialHandler(t, ts, join.Token, "worker")
	sendWorkerJSON(t, c, protocol.WorkerClientMsg{Type: "hello"})
	check := func(want ...[]byte) {
		t.Helper()
		msg := readWorkerCommand(t, c, "hello_ack")
		if msg.Timestamp.IsZero() || msg.AdminPublicKeys == nil || len(msg.AdminPublicKeys) != len(want) {
			t.Fatalf("bad hello_ack keys: %x want %x", msg.AdminPublicKeys, want)
		}
		for _, key := range want {
			found := false
			for _, got := range msg.AdminPublicKeys {
				found = found || bytes.Equal(got, key)
			}
			if !found {
				t.Fatal("missing key", key)
			}
		}
	}
	check(first)
	two := mint("admin", second)
	check(first, second)
	revoke := func(id string) {
		t.Helper()
		if st := doJSON(t, hc, "DELETE", api+"/tokens/"+id, admin, nil, nil); st != http.StatusNoContent {
			t.Fatal(st)
		}
	}
	revoke(one)
	check(first, second)
	revoke(duplicate)
	check(second)
	revoke(two)
	check()
}

func TestWorkerDisconnectClosesSessionAndSelfPolicyAllowsDrained(t *testing.T) {
	srv, admin, ts := newHandlerManager(t, manager.Config{})
	hc := ts.Client()
	api := ts.URL + "/api/v1"
	ctx := t.Context()

	var tokResp struct {
		Token string `json:"token"`
	}
	if st := doJSON(t, hc, "POST", api+"/tokens", admin, map[string]any{
		"role": "worker", "subject_id": "wrk-live-disc",
	}, &tokResp); st != http.StatusCreated {
		t.Fatalf("mint worker token: %d", st)
	}
	c := dialHandler(t, ts, tokResp.Token, "worker")
	sendWorkerJSON(t, c, protocol.WorkerClientMsg{
		Type: "hello",
		Capabilities: &protocol.NodeCapabilities{
			WorkerID: "wrk-live-disc", Hostname: "disc.local", OS: "linux", Arch: "amd64",
			AdmissionBudgetMB: 16384,
			BlenderRuntimes:   []protocol.BlenderRuntimeInfo{{Version: "5.3.1", BinaryPath: "/usr/bin/blender", SupportedBackends: []string{"OPTIX"}}},
			Verified:          protocol.VerifiedCapabilities{CyclesVerified: true, EEVEEVerified: true},
		},
		Heartbeat: &protocol.WorkerHeartbeat{Status: protocol.WorkerReady, AdmissionBudgetMB: 16384},
	})
	_ = readWorkerCommand(t, c, "hello_ack")

	// Worker self-policy endpoint must accept legitimate "drained" status.
	var polOut protocol.WorkerRecord
	if st := doJSON(t, hc, "PUT", api+"/nodes/wrk-live-disc/policy", tokResp.Token, map[string]any{
		"status": "drained", "local_override_mode": "drain",
	}, &polOut); st != http.StatusOK || polOut.Status != protocol.WorkerDrained {
		t.Fatalf("self-policy drained failed: status=%d rec=%+v", st, polOut)
	}
	if st := doJSON(t, hc, "PUT", api+"/nodes/wrk-live-disc/policy", tokResp.Token, map[string]any{
		"status": "ready", "local_override_mode": "none",
	}, &polOut); st != http.StatusOK || polOut.Status != protocol.WorkerReady {
		t.Fatalf("self-policy ready failed: status=%d rec=%+v", st, polOut)
	}

	// Create an active session owned by wrk-live-disc, then forcefully disconnect the worker.
	if err := srv.Store().CreateSessionWithPins(ctx, protocol.WarmSession{
		SessionID: "sess-orphan", AssignedWorkerID: "wrk-live-disc",
		State: protocol.SessionWarm, Engine: protocol.EngineCycles,
		BlenderVersion: "5.3.1", LeaseExpiresAt: time.Now().Add(time.Minute),
	}, nil); err != nil {
		t.Fatal(err)
	}
	_ = c.CloseNow()
	waitForCondition(t, 2*time.Second, "orphaned session closed on worker disconnect", func() bool {
		s, err := srv.Store().GetSession(ctx, "sess-orphan")
		return err == nil && s.State == protocol.SessionClosed
	})
}
