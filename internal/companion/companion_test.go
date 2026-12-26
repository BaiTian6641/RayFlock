// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

type mockManager struct {
	server *httptest.Server

	mu             sync.Mutex
	blobs          map[string][]byte
	uploads        map[string]*mockChunkUpload
	jobs           []protocol.Job
	stoppedSession map[string]bool
	sessionWS      map[string]*websocket.Conn
	receivedDiffs  chan protocol.SessionDiff
	wsReady        chan string
}

type mockChunkUpload struct {
	upload protocol.ChunkedUpload
	chunks map[int][]byte
}

func newMockManager(t *testing.T, expectedToken string) *mockManager {
	t.Helper()
	m := &mockManager{
		blobs:          make(map[string][]byte),
		uploads:        make(map[string]*mockChunkUpload),
		stoppedSession: make(map[string]bool),
		sessionWS:      make(map[string]*websocket.Conn),
		receivedDiffs:  make(chan protocol.SessionDiff, 64),
		wsReady:        make(chan string, 8),
	}

	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		if expectedToken != "" && r.Header.Get("Authorization") != "Bearer "+expectedToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return false
		}
		return true
	}

	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "healthy", "version": "0.1.0"})
	})
	mux.HandleFunc("GET /api/v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, []protocol.WorkerRecord{
			{
				WorkerID: "wrk-bw-1",
				Status:   protocol.WorkerReady,
				GPUDevices: []protocol.GPUDeviceInfo{
					{Name: "NVIDIA RTX PRO 4000 Blackwell SFF", TotalVRAMMB: 24467, Enabled: true},
				},
			},
			{
				WorkerID: "wrk-ms-1",
				Status:   protocol.WorkerIdlePaused,
				GPUDevices: []protocol.GPUDeviceInfo{
					{Name: "Apple M2 Ultra", TotalVRAMMB: 45875, Enabled: true},
				},
			},
		})
	})
	mux.HandleFunc("POST /api/v1/cas/missing", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var req casMissingReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		var missing, present []string
		for _, h := range req.Hashes {
			if _, ok := m.blobs[h]; ok {
				present = append(present, h)
			} else {
				missing = append(missing, h)
			}
		}
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, casMissingResp{Missing: missing, Present: present})
	})
	mux.HandleFunc("PUT /api/v1/cas/blobs/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		sha := r.PathValue("sha")
		raw, err := readMaybeZstd(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != sha {
			http.Error(w, "sha mismatch", http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.blobs[sha] = raw
		m.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /api/v1/cas/uploads", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var req protocol.InitUploadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		totalChunks := int((req.TotalSize + req.ChunkSize - 1) / req.ChunkSize)
		m.mu.Lock()
		// Support resuming an existing upload targeting the same SHA256.
		for _, existing := range m.uploads {
			if existing.upload.TargetSHA256 == req.TargetSHA256 {
				u := existing.upload
				m.mu.Unlock()
				writeJSON(w, http.StatusCreated, u)
				return
			}
		}
		id := fmt.Sprintf("up-%d", len(m.uploads)+1)
		u := protocol.ChunkedUpload{
			UploadID:     id,
			TargetSHA256: req.TargetSHA256,
			TotalSize:    req.TotalSize,
			ChunkSize:    req.ChunkSize,
			TotalChunks:  totalChunks,
			Codec:        req.Codec,
		}
		m.uploads[id] = &mockChunkUpload{upload: u, chunks: make(map[int][]byte)}
		m.mu.Unlock()
		writeJSON(w, http.StatusCreated, u)
	})
	mux.HandleFunc("PUT /api/v1/cas/uploads/{id}/chunks/{idx}", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		id := r.PathValue("id")
		idx, err := strconv.Atoi(r.PathValue("idx"))
		if err != nil {
			http.Error(w, "bad idx", http.StatusBadRequest)
			return
		}
		raw, err := readMaybeZstd(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if wantChunkSHA := r.Header.Get("X-RayFlock-Chunk-SHA256"); wantChunkSHA != "" {
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != wantChunkSHA {
				http.Error(w, "chunk sha mismatch", http.StatusBadRequest)
				return
			}
		}
		m.mu.Lock()
		up, ok := m.uploads[id]
		if ok {
			up.chunks[idx] = raw
			up.upload.ReceivedChunks = append(up.upload.ReceivedChunks, idx)
		}
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /api/v1/cas/uploads/{id}/commit", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		id := r.PathValue("id")
		m.mu.Lock()
		up, ok := m.uploads[id]
		if !ok {
			m.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		var assembled bytes.Buffer
		for i := 0; i < up.upload.TotalChunks; i++ {
			c, exists := up.chunks[i]
			if !exists {
				m.mu.Unlock()
				http.Error(w, fmt.Sprintf("missing chunk %d", i), http.StatusBadRequest)
				return
			}
			assembled.Write(c)
		}
		full := assembled.Bytes()
		sum := sha256.Sum256(full)
		if hex.EncodeToString(sum[:]) != up.upload.TargetSHA256 {
			m.mu.Unlock()
			http.Error(w, "assembled sha mismatch", http.StatusBadRequest)
			return
		}
		m.blobs[up.upload.TargetSHA256] = full
		delete(m.uploads, id)
		m.mu.Unlock()
		writeJSON(w, http.StatusCreated, protocol.BlobMeta{SHA256: up.upload.TargetSHA256, SizeBytes: int64(len(full))})
	})
	mux.HandleFunc("POST /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var req protocol.CreateJobRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		job := protocol.Job{
			JobID:          fmt.Sprintf("job-%d", len(m.jobs)+1),
			Name:           req.Name,
			Mode:           req.Mode,
			Engine:         req.Engine,
			State:          protocol.JobQueued,
			ManifestHash:   req.ManifestHash,
			BlenderVersion: req.BlenderVersion,
		}
		m.mu.Lock()
		m.jobs = append(m.jobs, job)
		m.mu.Unlock()
		writeJSON(w, http.StatusCreated, job)
	})
	mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		m.mu.Lock()
		cp := append([]protocol.Job(nil), m.jobs...)
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, cp)
	})
	mux.HandleFunc("POST /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var req protocol.CreateSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sess := protocol.WarmSession{
			SessionID:      "sess-live-1",
			Name:           req.Name,
			ManifestHash:   req.ManifestHash,
			State:          protocol.SessionWarm,
			BlenderVersion: req.BlenderVersion,
			Engine:         req.Engine,
			Epoch:          1,
			LatestRev:      0,
		}
		writeJSON(w, http.StatusCreated, sess)
	})
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		m.mu.Lock()
		m.stoppedSession[r.PathValue("id")] = true
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/v1/ws/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		id := r.PathValue("id")
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		m.mu.Lock()
		m.sessionWS[id] = c
		m.mu.Unlock()
		m.wsReady <- id
		defer func() { _ = c.Close(websocket.StatusNormalClosure, "done") }()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if mt == websocket.MessageText {
				var diff protocol.SessionDiff
				if json.Unmarshal(data, &diff) == nil {
					m.receivedDiffs <- diff
				}
			}
		}
	})

	m.server = httptest.NewTestServer(t, mux)
	m.server.Client() // start in-memory HTTP and WS transport
	return m
}

func (m *mockManager) sendSessionFrame(t *testing.T, sessionID string, hdr protocol.BinaryFrameHeader, payload []byte) {
	t.Helper()
	raw, err := protocol.EncodeBinaryFrame(hdr, payload)
	if err != nil {
		t.Fatalf("EncodeBinaryFrame: %v", err)
	}
	m.mu.Lock()
	c := m.sessionWS[sessionID]
	m.mu.Unlock()
	if c == nil {
		t.Fatalf("no WS connection for session %s", sessionID)
	}
	if err := c.Write(context.Background(), websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write binary frame: %v", err)
	}
}

func readMaybeZstd(r *http.Request) ([]byte, error) {
	var rd io.Reader = r.Body
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "zstd") {
		zr, err := zstd.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		rd = zr
	}
	return io.ReadAll(rd)
}

func TestCompanionServerLoopbackHTTPAndBearerAuth(t *testing.T) {
	mgr := newMockManager(t, "rf_cli_mgrsecret")
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "ipc.secret")
	discPath := filepath.Join(dir, "discovery.json")

	srv, err := NewCompanionServer(Config{
		ManagerURL:        mgr.server.URL,
		HTTPClient:        mgr.server.Client(),
		ManagerToken:      "rf_cli_mgrsecret",
		ListenAddr:        "127.0.0.1:0",
		SecretFilePath:    secretPath,
		DiscoveryFilePath: discPath,
		FrameCacheDir:     filepath.Join(dir, "frames"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, client := startTestIPC(t, srv)
	defer func() { _ = srv.Close() }()
	t.Run("native_endpoint_and_secret", func(t *testing.T) {
		if ep.Transport == "" {
			t.Skip("native TCP bind denied")
		}
		if ep.Transport != "tcp" || !strings.HasPrefix(ep.Address, "127.0.0.1:") {
			t.Fatalf("unexpected loopback endpoint: %+v", ep)
		}
		secBytes, err := os.ReadFile(secretPath)
		if err != nil || strings.TrimSpace(string(secBytes)) != ep.Token {
			t.Fatalf("secret file mismatch: got %q want %q (err=%v)", string(secBytes), ep.Token, err)
		}
		if runtime.GOOS != "windows" {
			if st, err := os.Stat(secretPath); err != nil || st.Mode().Perm() != 0o600 {
				t.Fatalf("expected 0600 secret file mode, got %v (err=%v)", st.Mode().Perm(), err)
			}
		}

	})
	baseURL := "http://" + ep.Address
	// 1. Unauthorized call rejected with 401.
	resp, err := client.Get(baseURL + "/ipc/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", resp.StatusCode)
	}

	doAuth := func(method, path string, body any) *http.Response {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return res
	}

	// 2. /ipc/v1/health & /ipc/v1/cluster/status.
	res := doAuth(http.MethodGet, "/ipc/v1/health", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", res.StatusCode)
	}
	_ = res.Body.Close()

	res = doAuth(http.MethodGet, "/ipc/v1/cluster/status", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cluster status = %d", res.StatusCode)
	}
	var cs ClusterStatusResponse
	if err := json.NewDecoder(res.Body).Decode(&cs); err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if cs.ReadyWorkers != 1 || len(cs.Nodes) != 2 || cs.TotalVRAMMB != 24467+45875 {
		t.Fatalf("unexpected cluster status: %+v", cs)
	}

	// 3. /ipc/v1/jobs/submit & /ipc/v1/jobs.
	res = doAuth(http.MethodPost, "/ipc/v1/jobs/submit", protocol.CreateJobRequest{
		Name:           "Hero Still",
		Mode:           protocol.JobModeStillClusterCycles,
		Engine:         protocol.EngineCycles,
		BlenderVersion: "5.3.1",
		ManifestHash:   strings.Repeat("a", 64),
	})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("jobs submit status = %d", res.StatusCode)
	}
	_ = res.Body.Close()

	res = doAuth(http.MethodGet, "/ipc/v1/jobs", nil)
	var jobs []protocol.Job
	if err := json.NewDecoder(res.Body).Decode(&jobs); err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if len(jobs) != 1 || jobs[0].Name != "Hero Still" {
		t.Fatalf("unexpected jobs list: %+v", jobs)
	}
}

func TestCompanionServerUnixDomainSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("UDS chmod/path test for macOS/Linux")
	}
	mgr := newMockManager(t, "rf_cli_uds")
	// Keep socket path short (<104 bytes on macOS).
	sockDir, err := os.MkdirTemp("/tmp", "rf-uds-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sockPath := filepath.Join(sockDir, "c.sock")

	srv, err := NewCompanionServer(Config{
		ManagerURL:    mgr.server.URL,
		HTTPClient:    mgr.server.Client(),
		ManagerToken:  "rf_cli_uds",
		SocketPath:    sockPath,
		FrameCacheDir: filepath.Join(sockDir, "frames"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := srv.Start(context.Background())
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("native socket bind denied: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	if ep.Transport != "unix" || ep.SocketPath != sockPath {
		t.Fatalf("unexpected unix endpoint: %+v", ep)
	}
	if st, err := os.Stat(sockPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 UDS permissions, got %v (err=%v)", st.Mode().Perm(), err)
	}

	udsClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 5 * time.Second,
	}
	req, _ := http.NewRequest(http.MethodGet, "http://unix/ipc/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	resp, err := udsClient.Do(req)
	if err != nil {
		t.Fatalf("UDS health call: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("UDS health HTTP %d", resp.StatusCode)
	}
}

func startTestIPC(t *testing.T, srv *CompanionServer) (EndpointInfo, *http.Client) {
	t.Helper()
	ep, err := srv.Start(t.Context())
	if errors.Is(err, syscall.EPERM) {
		t.Log("loopback bind denied, exercising IPC over in-memory transport")
		ts := httptest.NewTestServer(t, srv.authMiddleware(srv.buildMux()))
		client := ts.Client()
		return EndpointInfo{Token: srv.ipcToken, Address: strings.TrimPrefix(ts.URL, "http://")}, client
	}
	if err != nil {
		t.Fatal(err)
	}
	return ep, &http.Client{Timeout: 10 * time.Second}
}

func TestCompanionUploadManifestZstdAndChunked(t *testing.T) {
	mgr := newMockManager(t, "rf_cli_cas")
	srcDir := t.TempDir()

	// Asset 1: main.blend (small single Zstd PUT).
	blendData := []byte("BLENDER-v503_MAIN_SCENE_DATA_FOR_COMPANION_UPLOAD")
	blendPath, blendSHA := testutil.WriteTempFile(t, srcDir, "main.blend", blendData)

	// Asset 2: already-present texture in Manager CAS (must be skipped!).
	existingTex := testutil.DeterministicPNG(t, 16, 16, 7)
	existingPath, existingSHA := testutil.WriteTempFile(t, srcDir, "tex/existing.png", existingTex)
	mgr.mu.Lock()
	mgr.blobs[existingSHA] = existingTex
	mgr.mu.Unlock()

	// Asset 3: large blob exceeding ChunkThreshold (tests multi-chunk Zstd resumable upload + commit!).
	largeData := bytes.Repeat([]byte("RAYFLOCK_LARGE_VDB_CHUNK_PAYLOAD_"), 400) // ~13.2 KiB
	largePath, largeSHA := testutil.WriteTempFile(t, srcDir, "vol/smoke.vdb", largeData)

	// Pre-seed chunk 0 in mock manager to verify resumable chunk skipping!
	mgr.mu.Lock()
	mgr.uploads["up-resumed"] = &mockChunkUpload{
		upload: protocol.ChunkedUpload{
			UploadID:       "up-resumed",
			TargetSHA256:   largeSHA,
			TotalSize:      int64(len(largeData)),
			ChunkSize:      4096,
			TotalChunks:    int((int64(len(largeData)) + 4095) / 4096),
			ReceivedChunks: []int{0},
			Codec:          protocol.CodecZstd,
		},
		chunks: map[int][]byte{0: append([]byte(nil), largeData[:4096]...)},
	}
	mgr.mu.Unlock()

	srv, err := NewCompanionServer(Config{
		ManagerURL:    mgr.server.URL,
		HTTPClient:    mgr.server.Client(),
		ManagerToken:  "rf_cli_cas",
		ListenAddr:    "127.0.0.1:0",
		FrameCacheDir: filepath.Join(t.TempDir(), "frames"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, client := startTestIPC(t, srv)
	defer func() { _ = srv.Close() }()

	reqPayload := UploadManifestRequest{
		MainBlendPath:  "main.blend",
		BlenderVersion: "5.3.1",
		Concurrency:    3,
		ChunkThreshold: 4096, // Trigger chunked upload for largeData (>4 KiB)
		ChunkSize:      4096,
		Files: []LocalAssetFile{
			{VirtualPath: "main.blend", LocalPath: blendPath, Category: "blend"},
			{VirtualPath: "cas/tex/existing.png", LocalPath: existingPath, Category: "image"},
			{VirtualPath: "cas/vol/smoke.vdb", LocalPath: largePath, Category: "vdb"},
		},
	}
	body, _ := json.Marshal(reqPayload)
	httpReq, _ := http.NewRequest(http.MethodPost, "http://"+ep.Address+"/ipc/v1/cas/upload-manifest", bytes.NewReader(body))
	httpReq.Header.Set("Authorization", "Bearer "+ep.Token)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("upload-manifest HTTP %d: %s", resp.StatusCode, string(raw))
	}

	var out UploadManifestResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	// Uploaded: main.blend + smoke.vdb + manifest JSON = 3; skipped: existing.png = 1.
	if out.UploadedCount != 3 || out.SkippedCount != 1 {
		t.Fatalf("expected uploaded=3 skipped=1, got uploaded=%d skipped=%d", out.UploadedCount, out.SkippedCount)
	}
	if !protocol.IsValidSHA256Hex(out.ManifestHash) {
		t.Fatalf("invalid manifest hash %q", out.ManifestHash)
	}

	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if !bytes.Equal(mgr.blobs[blendSHA], blendData) {
		t.Fatal("uploaded main.blend content mismatch")
	}
	if !bytes.Equal(mgr.blobs[largeSHA], largeData) {
		t.Fatal("chunked+resumed smoke.vdb content mismatch")
	}
	if len(mgr.blobs[out.ManifestHash]) == 0 {
		t.Fatal("manifest JSON blob was not stored in Manager CAS")
	}
}

func TestCompanionLiveSessionDiffAndMonotonicRFVF(t *testing.T) {
	mgr := newMockManager(t, "rf_cli_live")
	frameDir := filepath.Join(t.TempDir(), "frames")

	srv, err := NewCompanionServer(Config{
		ManagerURL:    mgr.server.URL,
		HTTPClient:    mgr.server.Client(),
		ManagerToken:  "rf_cli_live",
		ListenAddr:    "127.0.0.1:0",
		FrameCacheDir: frameDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, client := startTestIPC(t, srv)
	defer func() { _ = srv.Close() }()

	baseURL := "http://" + ep.Address
	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, baseURL+path, rd)
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return res
	}

	// 1. Start warm session -> dials Manager /api/v1/ws/sessions/sess-live-1 in Go.
	res := doReq(http.MethodPost, "/ipc/v1/sessions/start", protocol.CreateSessionRequest{
		Name:           "Live Lookdev",
		ManifestHash:   strings.Repeat("b", 64),
		BlenderVersion: "5.3.1",
		Engine:         protocol.EngineCycles,
	})
	if res.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("sessions/start HTTP %d: %s", res.StatusCode, string(raw))
	}
	var sess protocol.WarmSession
	_ = json.NewDecoder(res.Body).Decode(&sess)
	_ = res.Body.Close()

	select {
	case wsID := <-mgr.wsReady:
		if wsID != sess.SessionID {
			t.Fatalf("unexpected WS session id %q", wsID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Companion WS dial")
	}

	// 2. Poll frame before any frame arrives -> 204 No Content.
	res = doReq(http.MethodGet, "/ipc/v1/sessions/"+sess.SessionID+"/frame", nil)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 before first frame, got %d", res.StatusCode)
	}

	// 3. Push non-blocking diff rev=1 -> verify Manager receives it via WS.
	res = doReq(http.MethodPost, "/ipc/v1/sessions/"+sess.SessionID+"/diff", protocol.SessionDiff{
		Epoch: 1,
		Rev:   1,
		Class: protocol.DiffHot,
		Camera: &protocol.CameraPatch{
			LensMM:      50.0,
			SensorWidth: 72.0,
		},
	})
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for diff, got %d", res.StatusCode)
	}
	_ = res.Body.Close()

	select {
	case gotDiff := <-mgr.receivedDiffs:
		if gotDiff.Rev != 1 || gotDiff.Epoch != 1 || gotDiff.Camera == nil || gotDiff.Camera.SensorWidth != 72.0 {
			t.Fatalf("unexpected diff received by Manager: %+v", gotDiff)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for diff on Manager WS")
	}

	// 4. Manager streams RFVF frame rev=1 (draft 4spp -> final 16spp).
	payloadRev1 := testutil.DeterministicPNG(t, 16, 16, 11)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{
		Version:       protocol.RFVFVersion,
		Codec:         protocol.FrameCodecPNGSDR8,
		Flags:         protocol.FrameFlagDisplayReferred,
		Epoch:         1,
		Rev:           1,
		SamplesDone:   4,
		SamplesTarget: 16,
		Width:         640,
		Height:        360,
		ElapsedMS:     120,
	}, payloadRev1)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{
		Version:       protocol.RFVFVersion,
		Codec:         protocol.FrameCodecPNGSDR8,
		Flags:         protocol.FrameFlagFinal | protocol.FrameFlagDenoised | protocol.FrameFlagDisplayReferred,
		Epoch:         1,
		Rev:           1,
		SamplesDone:   16,
		SamplesTarget: 16,
		Width:         640,
		Height:        360,
		ElapsedMS:     310,
	}, payloadRev1)

	// Poll until final rev=1 frame is cached.
	var poll1 FramePollResponse
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r := doReq(http.MethodGet, "/ipc/v1/sessions/"+sess.SessionID+"/frame", nil)
		if r.StatusCode == http.StatusOK {
			_ = json.NewDecoder(r.Body).Decode(&poll1)
			_ = r.Body.Close()
			if poll1.Header.Rev == 1 && poll1.Header.SamplesDone == 16 {
				break
			}
		} else {
			_ = r.Body.Close()
		}
		time.Sleep(15 * time.Millisecond)
	}
	if poll1.Header.Rev != 1 || poll1.Header.SamplesDone != 16 {
		t.Fatalf("did not receive rev=1 final frame: %+v", poll1)
	}
	decPayload, err := base64.StdEncoding.DecodeString(poll1.PayloadBase64)
	if err != nil || !bytes.Equal(decPayload, payloadRev1) {
		t.Fatalf("base64 payload mismatch")
	}
	// Verify atomic file slot exists on disk with exact bytes.
	slotBytes, err := os.ReadFile(poll1.PayloadFilePath)
	if err != nil || !bytes.Equal(slotBytes, payloadRev1) {
		t.Fatalf("atomic file slot mismatch at %q: err=%v", poll1.PayloadFilePath, err)
	}

	// Verify since_seq returns 204 when unchanged.
	rNoChange := doReq(http.MethodGet, fmt.Sprintf("/ipc/v1/sessions/%s/frame?since_seq=%d", sess.SessionID, poll1.FrameSeq), nil)
	_ = rNoChange.Body.Close()
	if rNoChange.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 for unchanged since_seq, got %d", rNoChange.StatusCode)
	}

	// Verify raw format returns full 36B RFVF binary frame.
	rRaw := doReq(http.MethodGet, "/ipc/v1/sessions/"+sess.SessionID+"/frame?format=raw", nil)
	rawBytes, _ := io.ReadAll(rRaw.Body)
	_ = rRaw.Body.Close()
	if rRaw.StatusCode != http.StatusOK || rRaw.Header.Get("X-RayFlock-Rev") != "1" {
		t.Fatalf("unexpected raw frame response: status=%d rev=%s", rRaw.StatusCode, rRaw.Header.Get("X-RayFlock-Rev"))
	}
	decRaw, err := protocol.DecodeBinaryFrame(rawBytes)
	if err != nil || decRaw.Header.Rev != 1 || !bytes.Equal(decRaw.Payload, payloadRev1) {
		t.Fatalf("DecodeBinaryFrame(raw) failed: %v", err)
	}

	// 5. Monotonic stale-frame dropping test!
	// Push diff rev=5 -> advances high-water rev to 5 immediately.
	rDiff5 := doReq(http.MethodPost, "/ipc/v1/sessions/"+sess.SessionID+"/diff", protocol.SessionDiff{
		Epoch: 1,
		Rev:   5,
		Class: protocol.DiffHot,
	})
	_ = rDiff5.Body.Close()

	// Manager injects stale frames (rev=2, rev=4, epoch=0 rev=99), then fresh rev=5 final,
	// then late stale rev=3 and regressive rev=5 (samples=4 < 16).
	stalePayload := testutil.DeterministicPNG(t, 16, 16, 99)
	freshPayload := testutil.DeterministicPNG(t, 16, 16, 55)

	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Rev: 2, SamplesDone: 16, SamplesTarget: 16, Width: 640, Height: 360}, stalePayload)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Rev: 4, SamplesDone: 16, SamplesTarget: 16, Width: 640, Height: 360}, stalePayload)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 0, Rev: 99, SamplesDone: 16, SamplesTarget: 16, Width: 640, Height: 360}, stalePayload)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Flags: protocol.FrameFlagFinal, Epoch: 1, Rev: 5, SamplesDone: 16, SamplesTarget: 16, Width: 640, Height: 360}, freshPayload)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Rev: 3, SamplesDone: 16, SamplesTarget: 16, Width: 640, Height: 360}, stalePayload)
	mgr.sendSessionFrame(t, sess.SessionID, protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Rev: 5, SamplesDone: 4, SamplesTarget: 16, Width: 640, Height: 360}, stalePayload)

	var poll5 FramePollResponse
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r := doReq(http.MethodGet, "/ipc/v1/sessions/"+sess.SessionID+"/frame", nil)
		if r.StatusCode == http.StatusOK {
			_ = json.NewDecoder(r.Body).Decode(&poll5)
			_ = r.Body.Close()
			if poll5.Header.Rev == 5 && poll5.DroppedStale >= 5 {
				break
			}
		} else {
			_ = r.Body.Close()
		}
		time.Sleep(15 * time.Millisecond)
	}
	if poll5.Header.Rev != 5 || poll5.Header.SamplesDone != 16 {
		t.Fatalf("expected rev=5 final cached frame, got %+v", poll5)
	}
	if poll5.DroppedStale < 5 {
		t.Fatalf("expected >= 5 stale/regressive frames dropped, got %d", poll5.DroppedStale)
	}
	freshDec, _ := base64.StdEncoding.DecodeString(poll5.PayloadBase64)
	if !bytes.Equal(freshDec, freshPayload) {
		t.Fatal("stale frame overwrote fresh rev=5 payload!")
	}

	// 6. Stop session and confirm cleanup + Manager DELETE.
	slotPath := poll5.PayloadFilePath
	rStop := doReq(http.MethodPost, "/ipc/v1/sessions/"+sess.SessionID+"/stop", nil)
	_ = rStop.Body.Close()
	if rStop.StatusCode != http.StatusOK {
		t.Fatalf("stop status = %d", rStop.StatusCode)
	}
	mgr.mu.Lock()
	stopped := mgr.stoppedSession[sess.SessionID]
	mgr.mu.Unlock()
	if !stopped {
		t.Fatal("expected Manager DELETE /api/v1/sessions/{id} on stop")
	}
	if _, err := os.Stat(slotPath); !os.IsNotExist(err) {
		t.Fatalf("expected frame slot file %q removed on stop", slotPath)
	}
}
