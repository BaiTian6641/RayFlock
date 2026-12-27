// SPDX-License-Identifier: Apache-2.0
package tray

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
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
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// EnsureToken loads an existing per-user loopback tray token or creates one with mode 0600.
func EnsureToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(raw)); len(tok) >= 32 {
			return tok, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf[:])
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tok, nil
}

// TrayServerConfig configures the loopback-only HTTP Worker Tray Control Dashboard & API.
type TrayServerConfig struct {
	// ListenAddr must bind strictly to loopback (default "127.0.0.1:0").
	ListenAddr string
	// APIToken optionally protects /tray/api/* requests via Bearer token or X-RayFlock-Tray-Token.
	// When empty, loopback binding + Origin CSRF protection remain enforced.
	APIToken string
}

// TrayServer serves the cross-platform owner-first Worker Tray Control UI & JSON API
// exclusively on loopback (127.0.0.1 / localhost).
type TrayServer struct {
	ctrl *TrayController
	cfg  TrayServerConfig

	mu        sync.Mutex
	listener  net.Listener
	server    *http.Server
	addr      string
	closeOnce sync.Once
}

// NewTrayServer constructs a TrayServer backed by ctrl.
func NewTrayServer(ctrl *TrayController, cfg TrayServerConfig) (*TrayServer, error) {
	if ctrl == nil {
		return nil, errors.New("tray server requires non-nil TrayController")
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	if err := ensureLoopbackListenAddr(cfg.ListenAddr); err != nil {
		return nil, err
	}
	return &TrayServer{
		ctrl: ctrl,
		cfg:  cfg,
	}, nil
}

// Start binds the loopback TCP listener and starts serving the Tray Control Dashboard & API.
func (s *TrayServer) Start(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return "", fmt.Errorf("tray server listen %q: %w", s.cfg.ListenAddr, err)
	}

	mux := s.buildMux()
	srv := &http.Server{
		Handler:           s.securityMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.mu.Lock()
	s.listener = ln
	s.server = srv
	s.addr = ln.Addr().String()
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

	return "http://" + ln.Addr().String(), nil
}

// URL returns the active loopback dashboard base URL (e.g. "http://127.0.0.1:54321").
func (s *TrayServer) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.addr == "" {
		return ""
	}
	return "http://" + s.addr
}

// Close gracefully shuts down the Tray HTTP server.
func (s *TrayServer) Close() error {
	var firstErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		srv := s.server
		s.mu.Unlock()
		if srv != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := srv.Shutdown(sctx); err != nil {
				firstErr = err
			}
		}
	})
	return firstErr
}

func (s *TrayServer) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleDashboard)
	mux.HandleFunc("GET /tray/api/state", s.handleGetState)
	mux.HandleFunc("GET /tray/api/policy", s.handleGetPolicy)
	mux.HandleFunc("PUT /tray/api/policy", s.handleUpdatePolicy)
	mux.HandleFunc("POST /tray/api/policy", s.handleUpdatePolicy)
	mux.HandleFunc("POST /tray/api/drain", s.handleDrain)
	mux.HandleFunc("POST /tray/api/pause", s.handlePause)
	mux.HandleFunc("POST /tray/api/resume", s.handleResume)
	return mux
}

func (s *TrayServer) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Prevent cross-origin browser CSRF against local loopback tray API.
		if origin := r.Header.Get("Origin"); origin != "" {
			if !isLoopbackOrigin(origin) {
				writeJSONError(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "cross-origin requests to local tray are forbidden")
				return
			}
		}

		// Optional token protection for /tray/api/* endpoints.
		if s.cfg.APIToken != "" && strings.HasPrefix(r.URL.Path, "/tray/api/") {
			provided := extractTrayToken(r)
			if subtle.ConstantTimeCompare([]byte(provided), []byte(s.cfg.APIToken)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid tray API token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *TrayServer) handleDashboard(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, trayDashboardHTML)
}

func (s *TrayServer) handleGetState(w http.ResponseWriter, r *http.Request) {
	snap := s.ctrl.Snapshot(r.Context())
	writeJSON(w, http.StatusOK, snap)
}

func (s *TrayServer) handleGetPolicy(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.ctrl.Policy())
}

func (s *TrayServer) handleUpdatePolicy(w http.ResponseWriter, r *http.Request) {
	var patch TrayPolicyPatch
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&patch); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	updated, err := s.ctrl.UpdatePolicy(r.Context(), patch)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *TrayServer) handleDrain(w http.ResponseWriter, r *http.Request) {
	pol, err := s.ctrl.Drain(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DRAIN_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "draining",
		"policy": pol,
	})
}

func (s *TrayServer) handlePause(w http.ResponseWriter, r *http.Request) {
	pol, err := s.ctrl.Pause(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "PAUSE_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "paused",
		"policy": pol,
	})
}

func (s *TrayServer) handleResume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode TrayMode `json:"mode,omitempty"`
	}
	if r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if len(bytesTrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
				return
			}
		}
	}
	pol, err := s.ctrl.Resume(r.Context(), body.Mode)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "RESUME_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": string(pol.Mode),
		"policy": pol,
	})
}

func extractTrayToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if tok := strings.TrimSpace(r.Header.Get("X-RayFlock-Tray-Token")); tok != "" {
		return tok
	}
	return strings.TrimSpace(r.URL.Query().Get("token"))
}

func ensureLoopbackListenAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid tray listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("tray server must bind strictly to loopback (127.0.0.1/localhost), refusing %q", addr)
	}
	return nil
}

func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, protocol.APIError{
		Code:    errCode,
		Message: msg,
	})
}
