// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Config configures the local-only RayFlock Companion IPC server.
type Config struct {
	// ManagerURL is the upstream RayFlock Manager base URL (e.g. https://manager:8443).
	ManagerURL string
	// ManagerToken is the client bearer token (rf_cli_... or rf_adm_...) for Manager APIs.
	ManagerToken string
	// SocketPath, when non-empty, binds a local Unix Domain Socket (mode 0600).
	SocketPath string
	// ListenAddr binds a loopback-only HTTP listener (default "127.0.0.1:0") when SocketPath is empty.
	ListenAddr string
	// IPCToken is the per-run bearer secret guarding local IPC requests (auto-generated if empty).
	IPCToken string
	// SecretFilePath, when non-empty, persists IPCToken with 0600 permissions for Blender Extension.
	SecretFilePath string
	// DiscoveryFilePath, when non-empty, writes JSON connection metadata (mode 0600).
	DiscoveryFilePath string
	// FrameCacheDir stores optional atomic latest-frame files for Blender Image Editor reload.
	FrameCacheDir string
	// HTTPClient is an optional custom HTTP client for talking to Manager (e.g. self-signed TLS).
	HTTPClient         *http.Client
	KeepaliveInterval  time.Duration // Defaults to 15 seconds of WS inactivity.
	SessionIdleTimeout time.Duration // Defaults to 90 seconds without local IPC polls/diffs.
}

// EndpointInfo describes how the local Blender Extension connects to CompanionServer.
type EndpointInfo struct {
	Transport      string `json:"transport"` // "unix" or "tcp"
	Address        string `json:"address"`
	SocketPath     string `json:"socket_path,omitempty"`
	Token          string `json:"token"`
	SecretFilePath string `json:"secret_file_path,omitempty"`
	PID            int    `json:"pid"`
}

// FramePollResponse is returned by GET /ipc/v1/sessions/{id}/frame (JSON mode).
type FramePollResponse struct {
	SessionID       string                     `json:"session_id"`
	FrameSeq        uint64                     `json:"frame_seq"`
	Header          protocol.BinaryFrameHeader `json:"header"`
	PayloadSize     int                        `json:"payload_size"`
	PayloadBase64   string                     `json:"payload_base64,omitempty"`
	PayloadFilePath string                     `json:"payload_file_path,omitempty"`
	DroppedStale    uint64                     `json:"dropped_stale"`
	SessionState    protocol.SessionState      `json:"session_state"`
	LastEvent       *protocol.SessionEvent     `json:"last_event,omitempty"`
	ReceivedAt      time.Time                  `json:"received_at"`
}

// ClusterStatusResponse aggregates Manager health and registered worker readiness.
type ClusterStatusResponse struct {
	ManagerHealth json.RawMessage         `json:"manager_health,omitempty"`
	Nodes         []protocol.WorkerRecord `json:"nodes"`
	ReadyWorkers  int                     `json:"ready_workers"`
	TotalVRAMMB   int64                   `json:"total_vram_mb"`
}

// CompanionServer is the lightweight local Go proxy between Blender's single-threaded
// bpy.app.timers extension and RayFlock Manager's HTTP/CAS/WebSocket APIs.
type CompanionServer struct {
	cfg        Config
	httpClient *http.Client
	ipcToken   string
	frameDir   string

	mu        sync.Mutex
	listener  net.Listener
	server    *http.Server
	endpoint  EndpointInfo
	sessions  map[string]*SessionBridge
	closed    bool
	closeOnce sync.Once
}

// NewCompanionServer creates a CompanionServer without starting its listener yet.
func NewCompanionServer(cfg Config) (*CompanionServer, error) {
	if cfg.ManagerURL == "" {
		return nil, errors.New("companion server requires ManagerURL")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	token := cfg.IPCToken
	if token == "" {
		var rnd [32]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, fmt.Errorf("generate ipc bearer secret: %w", err)
		}
		token = "rf_ipc_" + hex.EncodeToString(rnd[:])
	}
	frameDir := cfg.FrameCacheDir
	if frameDir == "" {
		frameDir = filepath.Join(os.TempDir(), fmt.Sprintf("rayflock-companion-frames-%d", os.Getpid()))
	}
	return &CompanionServer{
		cfg:        cfg,
		httpClient: client,
		ipcToken:   token,
		frameDir:   frameDir,
		sessions:   make(map[string]*SessionBridge),
	}, nil
}

// Start binds the local-only UDS or loopback 127.0.0.1 HTTP listener and starts serving IPC requests.
func (s *CompanionServer) Start(ctx context.Context) (EndpointInfo, error) {
	if err := os.MkdirAll(s.frameDir, 0o700); err != nil {
		return EndpointInfo{}, fmt.Errorf("create frame cache dir: %w", err)
	}

	var ln net.Listener
	var info EndpointInfo
	var err error

	if s.cfg.SocketPath != "" {
		if err := os.MkdirAll(filepath.Dir(s.cfg.SocketPath), 0o700); err != nil {
			return EndpointInfo{}, fmt.Errorf("mkdir socket dir: %w", err)
		}
		_ = os.Remove(s.cfg.SocketPath)
		ln, err = net.Listen("unix", s.cfg.SocketPath)
		if err != nil {
			return EndpointInfo{}, fmt.Errorf("listen unix %q: %w", s.cfg.SocketPath, err)
		}
		_ = os.Chmod(s.cfg.SocketPath, 0o600)
		info = EndpointInfo{
			Transport:  "unix",
			Address:    s.cfg.SocketPath,
			SocketPath: s.cfg.SocketPath,
			Token:      s.ipcToken,
			PID:        os.Getpid(),
		}
	} else {
		addr := s.cfg.ListenAddr
		if addr == "" {
			addr = protocol.DefaultCompanionIP + ":0"
		}
		if err := ensureLoopbackAddr(addr); err != nil {
			return EndpointInfo{}, err
		}
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			return EndpointInfo{}, fmt.Errorf("listen tcp %q: %w", addr, err)
		}
		info = EndpointInfo{
			Transport: "tcp",
			Address:   ln.Addr().String(),
			Token:     s.ipcToken,
			PID:       os.Getpid(),
		}
	}

	// Persist per-run bearer secret file (0600) if configured.
	if s.cfg.SecretFilePath != "" {
		if err := os.MkdirAll(filepath.Dir(s.cfg.SecretFilePath), 0o700); err != nil {
			_ = ln.Close()
			return EndpointInfo{}, err
		}
		if err := os.WriteFile(s.cfg.SecretFilePath, []byte(s.ipcToken+"\n"), 0o600); err != nil {
			_ = ln.Close()
			return EndpointInfo{}, err
		}
		info.SecretFilePath = s.cfg.SecretFilePath
	}

	// Write optional discovery JSON file (0600) for Blender Extension auto-attach.
	if s.cfg.DiscoveryFilePath != "" {
		if err := os.MkdirAll(filepath.Dir(s.cfg.DiscoveryFilePath), 0o700); err != nil {
			_ = ln.Close()
			return EndpointInfo{}, err
		}
		raw, _ := json.MarshalIndent(info, "", "  ")
		if err := os.WriteFile(s.cfg.DiscoveryFilePath, raw, 0o600); err != nil {
			_ = ln.Close()
			return EndpointInfo{}, err
		}
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.mu.Lock()
	s.listener = ln
	s.server = srv
	s.endpoint = info
	s.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()

	if ctx != nil && ctx.Done() != nil {
		go func() {
			<-ctx.Done()
			_ = s.Close()
		}()
	}

	return info, nil
}

// Endpoint returns the active IPC transport address and token.
func (s *CompanionServer) Endpoint() EndpointInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endpoint
}

// Close shuts down the IPC server, closes all active Manager session bridges,
// and cleans up the UDS socket file if created.
func (s *CompanionServer) Close() error {
	var firstErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		srv := s.server
		sockPath := s.cfg.SocketPath
		bridges := make([]*SessionBridge, 0, len(s.sessions))
		for id, b := range s.sessions {
			bridges = append(bridges, b)
			delete(s.sessions, id)
		}
		s.mu.Unlock()

		for _, b := range bridges {
			_ = b.Close()
			s.closeUpstream(b.sessionID)
		}
		if srv != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := srv.Shutdown(sctx); err != nil {
				firstErr = err
			}
			cancel()
		}
		if sockPath != "" {
			_ = os.Remove(sockPath)
		}
	})
	return firstErr
}

// Handler returns the authenticated local IPC routes.
func (s *CompanionServer) Handler() http.Handler {
	return s.authMiddleware(s.buildMux())
}

func (s *CompanionServer) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ipc/v1/health", s.handleHealth)
	mux.HandleFunc("GET /ipc/v1/cluster/status", s.handleClusterStatus)
	mux.HandleFunc("POST /ipc/v1/cas/upload-manifest", s.handleUploadManifest)
	mux.HandleFunc("POST /ipc/v1/jobs/submit", s.handleJobsSubmit)
	mux.HandleFunc("GET /ipc/v1/jobs", s.handleJobsList)
	mux.HandleFunc("GET /ipc/v1/jobs/{id}", s.handleJobGet)
	mux.HandleFunc("POST /ipc/v1/jobs/{id}/cancel", s.handleJobCancel)
	mux.HandleFunc("POST /ipc/v1/jobs/{id}/download", s.handleJobDownload)
	mux.HandleFunc("POST /ipc/v1/sessions/start", s.handleSessionsStart)
	mux.HandleFunc("POST /ipc/v1/sessions/{id}/diff", s.handleSessionDiff)
	mux.HandleFunc("GET /ipc/v1/sessions/{id}/frame", s.handleSessionFrame)
	mux.HandleFunc("GET /ipc/v1/sessions/{id}/tiles", s.handleSessionTiles)
	mux.HandleFunc("POST /ipc/v1/sessions/{id}/stop", s.handleSessionStop)
	mux.HandleFunc("DELETE /ipc/v1/sessions/{id}", s.handleSessionStop)
	return mux
}

func (s *CompanionServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.ipcToken != "" {
			provided := extractBearerOrHeader(r)
			if subtle.ConstantTimeCompare([]byte(provided), []byte(s.ipcToken)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid companion IPC bearer token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func extractBearerOrHeader(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return strings.TrimSpace(r.Header.Get("X-RayFlock-IPC-Token"))
}

func (s *CompanionServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	ep := s.endpoint
	activeSessions := len(s.sessions)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"pid":             os.Getpid(),
		"manager_url":     s.cfg.ManagerURL,
		"transport":       ep.Transport,
		"address":         ep.Address,
		"socket_path":     ep.SocketPath,
		"active_sessions": activeSessions,
	})
}

func (s *CompanionServer) handleClusterStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var healthRaw json.RawMessage
	if hreq, err := s.newManagerRequest(ctx, http.MethodGet, "/api/v1/health", nil); err == nil {
		if hresp, err := s.httpClient.Do(hreq); err == nil {
			b, _ := io.ReadAll(io.LimitReader(hresp.Body, 1<<20))
			_ = hresp.Body.Close()
			if hresp.StatusCode == http.StatusOK && json.Valid(b) {
				healthRaw = b
			}
		}
	}

	nreq, err := s.newManagerRequest(ctx, http.MethodGet, "/api/v1/nodes", nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	nresp, err := s.httpClient.Do(nreq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_UNREACHABLE", err.Error())
		return
	}
	defer func() { _ = nresp.Body.Close() }()
	if nresp.StatusCode < 200 || nresp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(nresp.Body, 2048))
		writeJSONError(w, http.StatusBadGateway, "MANAGER_ERROR", fmt.Sprintf("HTTP %d: %s", nresp.StatusCode, strings.TrimSpace(string(raw))))
		return
	}

	rawNodes, err := io.ReadAll(io.LimitReader(nresp.Body, 8<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_READ_ERROR", err.Error())
		return
	}
	nodes, err := decodeNodeList(rawNodes)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_DECODE_ERROR", err.Error())
		return
	}

	readyCount := 0
	var totalVRAM int64
	for _, n := range nodes {
		if n.Status == protocol.WorkerReady {
			readyCount++
		}
		for _, g := range n.GPUDevices {
			if g.Enabled {
				totalVRAM += g.TotalVRAMMB
			}
		}
	}

	writeJSON(w, http.StatusOK, ClusterStatusResponse{
		ManagerHealth: healthRaw,
		Nodes:         nodes,
		ReadyWorkers:  readyCount,
		TotalVRAMMB:   totalVRAM,
	})
}

func (s *CompanionServer) handleUploadManifest(w http.ResponseWriter, r *http.Request) {
	var req UploadManifestRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	res, err := s.UploadManifest(r.Context(), req)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, protocol.ErrInvalidPath) || errors.Is(err, protocol.ErrPathCaseCollision) || errors.Is(err, protocol.ErrInvalidRequest) {
			status = http.StatusBadRequest
		}
		writeJSONError(w, status, "UPLOAD_MANIFEST_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *CompanionServer) handleJobsSubmit(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "READ_ERROR", err.Error())
		return
	}
	var jobReq protocol.CreateJobRequest
	if err := json.Unmarshal(body, &jobReq); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	s.proxyManagerJSON(w, r.Context(), http.MethodPost, "/api/v1/jobs", body)
}

func (s *CompanionServer) handleJobsList(w http.ResponseWriter, r *http.Request) {
	path := "/api/v1/jobs"
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	s.proxyManagerJSON(w, r.Context(), http.MethodGet, path, nil)
}

func (s *CompanionServer) handleSessionsStart(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "READ_ERROR", err.Error())
		return
	}
	var req protocol.CreateSessionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	mreq, err := s.newManagerRequest(r.Context(), http.MethodPost, "/api/v1/sessions", bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	mreq.Header.Set("Content-Type", "application/json")
	mresp, err := s.httpClient.Do(mreq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_UNREACHABLE", err.Error())
		return
	}
	defer func() { _ = mresp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(mresp.Body, 4<<20))
	if mresp.StatusCode < 200 || mresp.StatusCode >= 300 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(mresp.StatusCode)
		_, _ = w.Write(respBody)
		return
	}

	var sess protocol.WarmSession
	if err := json.Unmarshal(respBody, &sess); err != nil || sess.SessionID == "" {
		writeJSONError(w, http.StatusBadGateway, "INVALID_SESSION_RESPONSE", "manager returned invalid WarmSession payload")
		return
	}

	registered := false
	defer func() {
		if !registered {
			s.closeUpstream(sess.SessionID)
		}
	}()
	wsURL, err := buildWSURL(s.cfg.ManagerURL, "/api/v1/ws/sessions/"+url.PathEscape(sess.SessionID))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "WS_URL_ERROR", err.Error())
		return
	}

	var bridge *SessionBridge
	bridge, err = newSessionBridge(context.Background(), wsURL, s.cfg.ManagerToken, s.httpClient, sess, s.frameDir, s.cfg.KeepaliveInterval, s.cfg.SessionIdleTimeout, func() {
		s.expireSession(sess.SessionID, bridge)
	})
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "SESSION_WS_FAILED", err.Error())
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = bridge.Close()
		writeJSONError(w, http.StatusServiceUnavailable, "SESSION_CLOSED", "companion shutting down")
		return
	}
	prev := s.sessions[sess.SessionID]
	s.sessions[sess.SessionID] = bridge
	registered = true
	s.mu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}

	writeJSON(w, http.StatusCreated, sess)
}

func (s *CompanionServer) handleSessionDiff(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	bridge := s.getSession(sessionID)
	if bridge == nil {
		writeJSONError(w, http.StatusNotFound, "SESSION_NOT_FOUND", "no active companion bridge for session "+sessionID)
		return
	}

	var diff protocol.SessionDiff
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&diff); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	epoch, rev, err := bridge.PushDiff(diff)
	if err != nil {
		if errors.Is(err, protocol.ErrConflict) {
			writeJSONError(w, http.StatusConflict, "OBSOLETE_REVISION", err.Error())
			return
		}
		writeJSONError(w, http.StatusGone, "SESSION_CLOSED", err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"session_id": sessionID,
		"epoch":      epoch,
		"rev":        rev,
		"queued":     true,
	})
}

func (s *CompanionServer) handleSessionFrame(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	bridge := s.getSession(sessionID)
	if bridge == nil {
		writeJSONError(w, http.StatusNotFound, "SESSION_NOT_FOUND", "no active companion bridge for session "+sessionID)
		return
	}

	latest := bridge.LatestFrame()
	if latest == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if sinceStr := r.URL.Query().Get("since_seq"); sinceStr != "" {
		if sinceSeq, err := strconv.ParseUint(sinceStr, 10, 64); err == nil && latest.Seq <= sinceSeq {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "raw" || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/octet-stream") {
		h := latest.Header
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-RayFlock-Frame-Seq", strconv.FormatUint(latest.Seq, 10))
		w.Header().Set("X-RayFlock-Epoch", strconv.FormatUint(uint64(h.Epoch), 10))
		w.Header().Set("X-RayFlock-Rev", strconv.FormatUint(h.Rev, 10))
		w.Header().Set("X-RayFlock-Samples-Done", strconv.FormatUint(uint64(h.SamplesDone), 10))
		w.Header().Set("X-RayFlock-Samples-Target", strconv.FormatUint(uint64(h.SamplesTarget), 10))
		w.Header().Set("X-RayFlock-Width", strconv.FormatUint(uint64(h.Width), 10))
		w.Header().Set("X-RayFlock-Height", strconv.FormatUint(uint64(h.Height), 10))
		w.Header().Set("X-RayFlock-Codec", strconv.FormatUint(uint64(h.Codec), 10))
		w.Header().Set("X-RayFlock-Flags", strconv.FormatUint(uint64(h.Flags), 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(latest.RawFrame)
		return
	}

	state, droppedStale, lastEvent := bridge.StatusSnapshot()
	resp := FramePollResponse{
		SessionID:       sessionID,
		FrameSeq:        latest.Seq,
		Header:          latest.Header,
		PayloadSize:     len(latest.Payload),
		PayloadFilePath: latest.PayloadFilePath,
		DroppedStale:    droppedStale,
		SessionState:    state,
		LastEvent:       lastEvent,
		ReceivedAt:      latest.ReceivedAt,
	}
	if r.URL.Query().Get("include_payload") != "false" {
		resp.PayloadBase64 = base64.StdEncoding.EncodeToString(latest.Payload)
	}
	if bridge.LatestFrame() != latest {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *CompanionServer) handleSessionTiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	bridge := s.getSession(id)
	if bridge == nil {
		writeJSONError(w, http.StatusNotFound, "SESSION_NOT_FOUND", "no active companion bridge for session "+id)
		return
	}
	var since uint64
	if value := r.URL.Query().Get("since_seq"); value != "" {
		var err error
		since, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid since_seq")
			return
		}
	}
	writeJSON(w, http.StatusOK, bridge.TilesSince(since))
}

func (s *CompanionServer) handleSessionStop(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")

	s.mu.Lock()
	bridge := s.sessions[sessionID]
	delete(s.sessions, sessionID)
	s.mu.Unlock()

	if bridge != nil {
		_ = bridge.Close()
	}

	s.closeUpstream(sessionID)

	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sessionID,
		"stopped":    true,
	})
}

// Cleanup must outlive a disconnected IPC caller or a failed WebSocket dial.
func (s *CompanionServer) expireSession(id string, target *SessionBridge) {
	s.mu.Lock()
	if s.sessions[id] != target {
		s.mu.Unlock()
		return
	}
	delete(s.sessions, id)
	s.mu.Unlock()
	if target != nil {
		_ = target.Close()
	}
	s.closeUpstream(id)
}

func (s *CompanionServer) closeUpstream(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := s.newManagerRequest(ctx, http.MethodDelete, "/api/v1/sessions/"+url.PathEscape(id), nil)
	if err == nil {
		if resp, err := s.httpClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
}

func (s *CompanionServer) getSession(id string) *SessionBridge {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

func (s *CompanionServer) newManagerRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u := strings.TrimRight(s.cfg.ManagerURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if s.cfg.ManagerToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.ManagerToken)
	}
	return req, nil
}

func (s *CompanionServer) proxyManagerJSON(w http.ResponseWriter, ctx context.Context, method, path string, body []byte) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := s.newManagerRequest(ctx, method, path, rd)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_UNREACHABLE", err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	const maxProxyResp = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyResp+1))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_READ_ERROR", err.Error())
		return
	}
	if len(raw) > maxProxyResp {
		writeJSONError(w, http.StatusBadGateway, "RESPONSE_TOO_LARGE", "manager response exceeds 16 MiB companion proxy limit")
		return
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}

func decodeNodeList(raw []byte) ([]protocol.WorkerRecord, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var nodes []protocol.WorkerRecord
		if err := json.Unmarshal(trimmed, &nodes); err != nil {
			return nil, err
		}
		return nodes, nil
	}
	var env struct {
		Nodes   []protocol.WorkerRecord `json:"nodes"`
		Workers []protocol.WorkerRecord `json:"workers"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, err
	}
	if len(env.Nodes) > 0 {
		return env.Nodes, nil
	}
	return env.Workers, nil
}

func ensureLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid companion listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("companion server must bind strictly to loopback, refusing %q", addr)
	}
	return nil
}

func buildWSURL(baseURL, path string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported manager URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, protocol.APIError{
		Code:    errCode,
		Message: msg,
	})
}
