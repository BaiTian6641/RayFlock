// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/discovery"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/scheduler"
	"github.com/BaiTian6641/RayFlock/internal/session"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/web"
)

const spaContentSecurityPolicy = "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self' ws: wss:; font-src 'self' data:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"

// Optional extension interfaces satisfied by RayFlock's concrete subsystems.
type tokenMinter interface {
	MintToken(ctx context.Context, role protocol.Role, subjectID string, scopes []string, ttl time.Duration, singleUse bool) (string, protocol.AuthTokenRecord, error)
	MintTokenWithPubKey(ctx context.Context, role protocol.Role, subjectID string, scopes []string, ttl time.Duration, singleUse bool, pubKeyEd25519 ed25519.PublicKey) (string, protocol.AuthTokenRecord, error)
}

type pairingPINService interface {
	CreatePairingPIN(ctx context.Context, subjectID string, ttl time.Duration) (pin string, joinToken string, rec protocol.AuthTokenRecord, err error)
	ExchangePairingPIN(ctx context.Context, pin string, workerID string, pubKeyEd25519 []byte) (string, error)
}

type workerConnDisconnector interface {
	OnWorkerDisconnectedConn(ctx context.Context, id string, push chan<- protocol.WorkerServerMsg)
}

type workerLinkRegistrar interface {
	RegisterWorkerLink(workerID string, push chan<- protocol.WorkerServerMsg)
}

type workerFrameSender interface {
	HandleWorkerFrameFrom(workerID, sessionID string, rawFrame []byte) bool
}

type workerSessionEventHandler interface {
	HandleWorkerEvent(ctx context.Context, worker string, ev protocol.SessionEvent) error
}

type tiledSessions interface {
	workerSessionEventHandler
	LeasedSession(workerID string) string
	SessionTiles(*protocol.WarmSession)
}

type sessionExpirer interface {
	ExpireStaleSessions(ctx context.Context) ([]protocol.WarmSession, error)
}

type orphanSessionCleaner interface {
	ExpireAllActiveSessions(ctx context.Context, now time.Time) ([]protocol.WarmSession, error)
}

type workerPusher interface {
	PushWorker(id string, msg protocol.WorkerServerMsg) error
}

type workerConn struct {
	workerID string
	connGen  uint64
	push     chan protocol.WorkerServerMsg
	cancel   context.CancelFunc

	liveBusy atomic.Bool // lock-free mirror of active/pending/draining session state for Scheduler

	mu             sync.RWMutex
	activeSession  string
	pendingSession string
	// More than one start/stop can be queued before the first close arrives.
	drainingSessions map[string]bool
}

func (wc *workerConn) updateLiveBusyLocked() {
	wc.liveBusy.Store(wc.activeSession != "" || wc.pendingSession != "" || len(wc.drainingSessions) > 0)
}

// RFVF has no session identifier. Neither a stop request nor an empty
// heartbeat proves that the previous stream's last frame has been read.
// Hold mu across enqueue and route changes so failed pushes leave no barrier.
func (wc *workerConn) enqueue(msg protocol.WorkerServerMsg) error {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	select {
	case wc.push <- msg:
	default:
		return fmt.Errorf("%w: worker %s outbound queue full", protocol.ErrConflict, wc.workerID)
	}
	var sid string
	if msg.Session != nil {
		sid = msg.Session.SessionID
	}
	current := wc.activeSession
	if current == "" {
		current = wc.pendingSession
	}
	switch msg.Type {
	case "start_session", "session_resync":
		wc.pendingSession = sid
		if sid == current {
			wc.activeSession = ""
			wc.updateLiveBusyLocked()
			return nil
		}
	case "stop_session":
		if sid != "" && sid != current {
			return nil
		}
		wc.pendingSession = ""
	default:
		return nil
	}
	if current != "" {
		if wc.drainingSessions == nil {
			wc.drainingSessions = make(map[string]bool)
		}
		wc.drainingSessions[current] = true
		wc.activeSession = ""
	}
	wc.updateLiveBusyLocked()
	return nil
}

// Caller holds wc.mu. With no pending command, a worker can resume its
// existing assignment after reconnecting.
func (wc *workerConn) canActivate(sid string) bool {
	return len(wc.drainingSessions) == 0 &&
		(wc.pendingSession == "" || wc.pendingSession == sid) &&
		(wc.activeSession == "" || wc.activeSession == sid)
}

// acknowledgeSession is called only by the ordered WebSocket reader. Never
// remember an early ready/heartbeat for promotion after a later close.
func (wc *workerConn) acknowledgeSession(sid string) bool {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if sid == "" {
		if wc.activeSession != "" {
			wc.pendingSession, wc.activeSession = wc.activeSession, ""
		}
		wc.updateLiveBusyLocked()
		return true
	}
	if !wc.canActivate(sid) {
		return false
	}
	wc.activeSession, wc.pendingSession = sid, ""
	wc.updateLiveBusyLocked()
	return true
}

func (wc *workerConn) endSession(sid string, closed bool) {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	if closed {
		delete(wc.drainingSessions, sid)
	}
	if wc.activeSession == sid {
		wc.activeSession = ""
	}
	if wc.pendingSession == sid {
		wc.pendingSession = ""
	}
	wc.updateLiveBusyLocked()
}

func (wc *workerConn) snapshotSessionIDs() []string {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	seen := make(map[string]struct{})
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	add(wc.activeSession)
	add(wc.pendingSession)
	for id := range wc.drainingSessions {
		add(id)
	}
	return ids
}

func (wc *workerConn) getActiveSession() string {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	return wc.activeSession
}

func (wc *workerConn) isLiveBusy() bool {
	return wc.liveBusy.Load()
}

// Server is the RayFlock Manager control plane exposing REST, WebSockets,
// self-signed ECDSA P-256 TLS, mDNS advertisement, background maintenance loops,
// and the embedded zero-CDN RayFlock Monitor SPA.
type Server struct {
	cfg        Config
	store      contracts.Store
	ownsStore  bool
	auth       contracts.Authenticator
	cas        contracts.BlobStore
	scheduler  contracts.Scheduler
	sessions   contracts.SessionCoordinator
	advertiser discovery.Advertiser
	events     *EventHub
	logger     *slog.Logger
	nowFn      func() time.Time
	startedAt  time.Time

	tlsMat  *tlsMaterial
	webFS   fs.FS
	handler http.Handler

	mu         sync.Mutex
	started    bool
	stopped    bool
	boundAddr  string
	httpSrv    *http.Server
	runCancel  context.CancelFunc
	mdnsActive bool

	wg   sync.WaitGroup
	wsWG sync.WaitGroup

	adminKeysMu   sync.Mutex
	lastAdminKeys string
	workerMu      sync.RWMutex
	nextConnGen   uint64
	workers       map[string]*workerConn
	workerConns   sync.Map // lock-free workerID -> *workerConn mirror for Scheduler.isWorkerLiveBusy

	wsTokMu  sync.Mutex
	wsTokSeq atomic.Uint64
	wsTokens map[string]map[uint64]context.CancelFunc
}

func (s *Server) bindWSToken(parent context.Context, p protocol.Principal) (context.Context, context.CancelFunc) {
	var ctx context.Context
	var baseCancel context.CancelFunc
	if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
		ctx, baseCancel = context.WithDeadline(parent, *p.ExpiresAt)
	} else {
		ctx, baseCancel = context.WithCancel(parent)
	}
	if p.TokenID == "" {
		return ctx, baseCancel
	}
	id := s.wsTokSeq.Add(1)
	s.wsTokMu.Lock()
	if s.wsTokens == nil {
		s.wsTokens = make(map[string]map[uint64]context.CancelFunc)
	}
	if s.wsTokens[p.TokenID] == nil {
		s.wsTokens[p.TokenID] = make(map[uint64]context.CancelFunc)
	}
	s.wsTokens[p.TokenID][id] = baseCancel
	s.wsTokMu.Unlock()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			s.wsTokMu.Lock()
			if m := s.wsTokens[p.TokenID]; m != nil {
				delete(m, id)
				if len(m) == 0 {
					delete(s.wsTokens, p.TokenID)
				}
			}
			s.wsTokMu.Unlock()
			baseCancel()
		})
	}
}

func (s *Server) revokeWSToken(tokenID string) {
	if tokenID == "" {
		return
	}
	s.wsTokMu.Lock()
	cancels := s.wsTokens[tokenID]
	delete(s.wsTokens, tokenID)
	s.wsTokMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Server) disconnectStaleWorker(ctx context.Context, workerID string) {
	s.workerMu.RLock()
	wc := s.workers[workerID]
	s.workerMu.RUnlock()
	if wc == nil {
		return
	}
	// Recheck DB status before canceling so a fresh reconnection is not torn down.
	if rec, err := s.store.GetWorker(ctx, workerID); err == nil && rec.Status != protocol.WorkerOffline {
		return
	}
	wc.cancel()
	s.unregisterWorkerConn(workerID, wc.connGen)
}

// NewServer constructs and wires a RayFlock Manager server. Any nil subsystem
// in cfg (Store, Auth, CAS, Scheduler, Sessions) is automatically instantiated
// against cfg.DataDir.
func NewServer(cfg Config) (*Server, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}

	s := &Server{
		cfg:       cfg,
		logger:    cfg.Logger,
		nowFn:     cfg.Clock,
		startedAt: cfg.Clock(),
		events:    NewEventHub(defaultEventSubBuffer),
		workers:   make(map[string]*workerConn),
	}

	cleanupOnErr := func() {
		if s.ownsStore && s.store != nil {
			_ = s.store.Close()
		}
	}

	// 1. Store (dual-pool SQLite WAL)
	if cfg.Store != nil {
		s.store = cfg.Store
	} else {
		dbPath := filepath.Join(cfg.DataDir, "rayflock.db")
		st, err := store.Open(dbPath, store.WithClock(cfg.Clock))
		if err != nil {
			return nil, fmt.Errorf("open manager sqlite store: %w", err)
		}
		s.store = st
		s.ownsStore = true
	}

	// 2. Auth
	if cfg.Auth != nil {
		s.auth = cfg.Auth
	} else {
		s.auth = auth.NewService(s.store, auth.WithClock(cfg.Clock))
	}

	// 3. CAS BlobStore
	if cfg.CAS != nil {
		s.cas = cfg.CAS
	} else {
		casStore, err := cas.New(cas.Config{
			RootDir:      filepath.Join(cfg.DataDir, "cas"),
			MaxDiskBytes: cfg.CASMaxDiskBytes,
			GracePeriod:  cfg.CASGracePeriod,
			Now:          cfg.Clock,
		}, s.store)
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("init manager cas store: %w", err)
		}
		s.cas = casStore
	}

	// 4. Scheduler
	if cfg.Scheduler != nil {
		s.scheduler = cfg.Scheduler
	} else {
		s.scheduler = scheduler.New(
			s.store,
			s.auth,
			scheduler.WithCAS(s.cas),
			scheduler.WithClock(cfg.Clock),
			scheduler.WithInterval(cfg.SchedulerInterval),
			scheduler.WithEvents(s.onSchedulerEvent),
			scheduler.WithWorkerBusy(s.isWorkerLiveBusy),
		)
	}

	// 5. SessionCoordinator
	if cfg.Sessions != nil {
		s.sessions = cfg.Sessions
	} else {
		s.sessions = session.New(
			s.store,
			s.pushToWorker,
			session.WithCAS(s.cas),
			session.WithClock(cfg.Clock),
			session.WithLeaseTTL(cfg.SessionLeaseTTL),
			session.WithCoalesceWindow(cfg.SessionCoalesceWindow),
			session.WithSnapshotHashes(s.resolveManifestHashes),
		)
	}

	// 6. Optional mDNS advertiser
	if cfg.Advertiser != nil {
		s.advertiser = cfg.Advertiser
	} else if cfg.EnableMDNS {
		s.advertiser = discovery.NewMDNSAdvertiser(true)
	}

	// 7. TLS certificate generation / loading
	if !cfg.InsecureHTTP {
		mat, err := loadOrGenerateTLS(cfg, cfg.Clock())
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("init manager tls: %w", err)
		}
		s.tlsMat = mat
	}

	// 8. Embedded Web Monitor SPA assets
	webFS, err := web.Assets()
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("load embedded web assets: %w", err)
	}
	s.webFS = webFS

	// 9. Build HTTP/WS router
	s.handler = s.buildHandler()
	return s, nil
}

// Handler returns the root http.Handler serving all REST, WebSocket, and SPA routes.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Addr returns the actual bound network address (host:port) once Start has succeeded,
// or the configured ListenAddr before Start.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.boundAddr != "" {
		return s.boundAddr
	}
	return s.cfg.ListenAddr
}

// URL returns the base HTTP or HTTPS URL for the bound Manager listener.
func (s *Server) URL() string {
	scheme := "https"
	if s.cfg.InsecureHTTP {
		scheme = "http"
	}
	return scheme + "://" + s.Addr()
}

// ManagerID returns the stable Manager instance identifier.
func (s *Server) ManagerID() string {
	return s.cfg.ManagerID
}

// TLSFingerprintSHA256 returns the lowercase 64-hex SHA-256 fingerprint of the
// Manager's leaf TLS certificate for TOFU pinning and mDNS TXT `tls_fp` records,
// or an empty string when running with InsecureHTTP=true.
func (s *Server) TLSFingerprintSHA256() string {
	if s.tlsMat == nil {
		return ""
	}
	return s.tlsMat.fingerprint
}

// CertPEM returns a copy of the Manager's PEM-encoded TLS certificate (nil if InsecureHTTP).
func (s *Server) CertPEM() []byte {
	if s.tlsMat == nil || len(s.tlsMat.certPEM) == 0 {
		return nil
	}
	out := make([]byte, len(s.tlsMat.certPEM))
	copy(out, s.tlsMat.certPEM)
	return out
}

// EventHub returns the live WebSocket cluster event hub.
func (s *Server) EventHub() *EventHub {
	return s.events
}

// Store returns the Manager's backing contracts.Store.
func (s *Server) Store() contracts.Store {
	return s.store
}

// CAS returns the Manager's backing contracts.BlobStore.
func (s *Server) CAS() contracts.BlobStore {
	return s.cas
}

// BootstrapAdminToken mints and returns an initial admin bearer token (`rf_adm_...`)
// when no active admin token exists in the Store yet. If an active admin token already
// exists, it returns ("", nil) without creating a duplicate.
func (s *Server) BootstrapAdminToken(ctx context.Context) (string, error) {
	tokens, err := s.store.ListTokens(ctx)
	if err != nil {
		return "", fmt.Errorf("list tokens for bootstrap: %w", err)
	}
	now := s.now()
	for _, t := range tokens {
		if t.Role != protocol.RoleAdmin {
			continue
		}
		if t.RevokedAt != nil {
			continue
		}
		if t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) {
			continue
		}
		return "", nil
	}

	minter, ok := s.auth.(tokenMinter)
	if !ok {
		return "", errors.New("authenticator does not support token minting")
	}
	raw, rec, err := minter.MintToken(ctx, protocol.RoleAdmin, "bootstrap-admin", []string{"*"}, 0, false)
	if err != nil {
		return "", fmt.Errorf("mint bootstrap admin token: %w", err)
	}
	s.recordAuditEvent(ctx, "token", rec.TokenID, "token_bootstrapped", map[string]any{
		"role":       rec.Role,
		"subject_id": rec.SubjectID,
	})
	return raw, nil
}

// CreateStartupPairingPIN mints a short-lived 6-digit pairing PIN directly on the
// Manager's active authenticator so `rayflock worker --pin <PIN>` succeeds against
// this live Server instance.
func (s *Server) CreateStartupPairingPIN(ctx context.Context, subjectID string, ttl time.Duration) (string, error) {
	pinner, ok := s.auth.(pairingPINService)
	if !ok {
		return "", errors.New("authenticator does not support pairing PINs")
	}
	pin, _, rec, err := pinner.CreatePairingPIN(ctx, subjectID, ttl)
	if err != nil {
		return "", err
	}
	s.recordAuditEvent(ctx, "token", rec.TokenID, "pairing_pin_created", map[string]any{
		"role":       rec.Role,
		"subject_id": rec.SubjectID,
	})
	return pin, nil
}

// Start binds the Manager listener, launches the HTTP/TLS server, Scheduler loop,
// periodic maintenance loops (CAS GC, stale session expiry, stale worker sweep),
// and optional mDNS advertisement. Start returns once the listener is accepting
// connections; call Shutdown to stop cleanly.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("manager server already started")
	}
	if s.stopped {
		return errors.New("manager server already shut down")
	}

	rawLn, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", s.cfg.ListenAddr, err)
	}
	s.serveLocked(ctx, rawLn)
	return nil
}

func (s *Server) serveLocked(ctx context.Context, rawLn net.Listener) {
	boundAddr := rawLn.Addr().String()
	port := protocol.DefaultManagerPort
	if tcpAddr, ok := rawLn.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		port = tcpAddr.Port
	}

	ln := rawLn
	if !s.cfg.InsecureHTTP && s.tlsMat != nil {
		ln = tls.NewListener(rawLn, s.tlsMat.config)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return runCtx },
	}
	if !s.cfg.InsecureHTTP && s.tlsMat != nil {
		httpSrv.TLSConfig = s.tlsMat.config
	}

	s.started = true
	s.boundAddr = boundAddr
	s.httpSrv = httpSrv
	s.runCancel = runCancel

	// Clean up orphaned warm_sessions left over from a prior Manager process.
	if cleaner, ok := s.store.(orphanSessionCleaner); ok {
		if expired, err := cleaner.ExpireAllActiveSessions(runCtx, s.now()); err != nil {
			s.logger.Warn("startup orphan session cleanup failed", "error", err)
		} else if len(expired) > 0 {
			s.logger.Info("expired orphaned warm sessions on startup", "count", len(expired))
		}
	}

	// Optional mDNS service announcement.
	if s.cfg.EnableMDNS && s.advertiser != nil {
		ad := discovery.Advertisement{
			InstanceName:   "rayflock-" + s.cfg.ManagerID,
			ManagerID:      s.cfg.ManagerID,
			Version:        s.cfg.Version,
			TLSFingerprint: s.TLSFingerprintSHA256(),
			Port:           port,
		}
		if err := s.advertiser.Start(runCtx, ad); err != nil {
			s.logger.Warn("mdns advertisement failed; continuing without mDNS", "error", err)
		} else {
			s.mdnsActive = true
		}
	}

	// Background goroutine 1: HTTP/TLS Server
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("manager http server exited", "error", err)
		}
	}()

	// Background goroutine 2: Scheduler dispatch loop
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.scheduler.RunLoop(runCtx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.logger.Warn("scheduler loop exited", "error", err)
		}
	}()

	// Background goroutine 3: Periodic CAS GC, stale session expiry, and offline worker sweep
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.maintenanceLoop(runCtx)
	}()
}

// Shutdown gracefully stops the Manager HTTP/TLS server, active WebSockets,
// background loops, mDNS advertiser, and internally opened Store.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	runCancel := s.runCancel
	httpSrv := s.httpSrv
	mdnsActive := s.mdnsActive
	s.mdnsActive = false
	s.mu.Unlock()

	var errs []error

	if runCancel != nil {
		runCancel()
	}

	s.events.Close()
	s.cancelAllWorkerConns()

	if mdnsActive && s.advertiser != nil {
		if err := s.advertiser.Stop(); err != nil {
			errs = append(errs, err)
		}
	}

	if httpSrv != nil {
		if err := httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = httpSrv.Close()
			errs = append(errs, err)
		}
	}

	s.wg.Wait()
	s.wsWG.Wait()

	if s.ownsStore && s.store != nil {
		if err := s.store.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (s *Server) maintenanceLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.MaintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runMaintenanceOnce(ctx)
		}
	}
}

func (s *Server) runMaintenanceOnce(ctx context.Context) {
	now := s.now()

	// 1. Expire stale warm sessions and release CAS pins.
	if expirer, ok := s.sessions.(sessionExpirer); ok {
		if expired, err := expirer.ExpireStaleSessions(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn("expire stale sessions", "error", err)
		} else if len(expired) > 0 {
			for _, sess := range expired {
				s.recordAuditEvent(ctx, "session", sess.SessionID, "session_expired", map[string]any{
					"worker_id": sess.AssignedWorkerID,
				})
			}
		}
	} else {
		if expired, err := s.store.ExpireStaleSessions(ctx, now); err != nil && ctx.Err() == nil {
			s.logger.Warn("expire stale sessions", "error", err)
		} else if len(expired) > 0 {
			for _, sess := range expired {
				s.recordAuditEvent(ctx, "session", sess.SessionID, "session_expired", map[string]any{
					"worker_id": sess.AssignedWorkerID,
				})
			}
		}
	}

	// 2. Mark stale workers offline if heartbeat expired.
	cutoff := now.Add(-s.cfg.WorkerHeartbeatTimeout)
	if offlineIDs, err := s.store.MarkStaleWorkersOffline(ctx, cutoff); err != nil && ctx.Err() == nil {
		s.logger.Warn("mark stale workers offline", "error", err)
	} else {
		for _, id := range offlineIDs {
			s.disconnectStaleWorker(ctx, id)
			s.recordAuditEvent(ctx, "worker", id, "worker_stale_offline", map[string]any{
				"cutoff": cutoff,
			})
		}
	}

	// 3. Pin-safe CAS garbage collection.
	if reclaimed, deleted, err := s.cas.RunGC(ctx, now); err != nil && ctx.Err() == nil {
		s.logger.Warn("cas gc failed", "error", err)
	} else if deleted > 0 {
		s.recordAuditEvent(ctx, "cas", "gc", "cas_gc_completed", map[string]any{
			"deleted_count":   deleted,
			"reclaimed_bytes": reclaimed,
		})
	}

	// 4. Push updated Admin Ed25519 trust set to connected workers when natural token expiry occurs.
	s.refreshAdminKeysIfChanged(ctx)
}

func (s *Server) now() time.Time {
	return s.nowFn().UTC()
}

func (s *Server) onSchedulerEvent(ev protocol.AuditEvent) {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = s.now()
	}
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage("{}")
	}
	// Persist durable state transitions; keep high-frequency progress streaming in memory only.
	if ev.EventType != "task_progress" {
		_ = s.store.AppendAuditEvent(context.Background(), ev)
	}
	s.events.Publish(ev)
}

func (s *Server) recordAuditEvent(ctx context.Context, entityType, entityID, eventType string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil || string(raw) == "null" {
		raw = []byte("{}")
	}
	ev := protocol.AuditEvent{
		EntityType: entityType,
		EntityID:   entityID,
		EventType:  eventType,
		Payload:    raw,
		CreatedAt:  s.now(),
	}
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	_ = s.store.AppendAuditEvent(ctx, ev)
	s.events.Publish(ev)
}

func (s *Server) resolveManifestHashes(ctx context.Context, manifestHash string) ([]string, error) {
	rc, _, _, err := s.cas.OpenStream(ctx, manifestHash, false)
	if err != nil {
		if errors.Is(err, protocol.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	raw, err := io.ReadAll(io.LimitReader(rc, 32<<20))
	if err != nil {
		return nil, err
	}
	var m protocol.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil
	}
	out := make([]string, 0, len(m.Entries))
	for _, e := range m.Entries {
		if protocol.IsValidSHA256Hex(e.SHA256) {
			out = append(out, e.SHA256)
		}
	}
	return out, nil
}

// --- Worker connection registry ---

// Serialize admin key snapshot, single authoritative UpsertWorker, registry insertion,
// and Scheduler link binding under the strict lock hierarchy adminKeysMu -> workerMu -> scheduler.mu:
//   1. Worker record is written ONCE strictly before hello_ack is enqueued (so REST self-policy
//      calls triggered by hello_ack find the row and are never overwritten by a duplicate upsert).
//   2. No concurrent token revocation can slip between snapshotting hello_ack and
//      inserting wc into s.workers.
//   3. hello_ack is enqueued strictly before Scheduler sees wc.push (preceding any assign_task).
//   4. Any live sessions held by a superseded connection that the replacement did not resume
//      are captured before replacement and retired outside workerMu.
func (s *Server) registerWorkerConn(ctx context.Context, rec protocol.WorkerRecord, wc *workerConn) {
	s.adminKeysMu.Lock()
	keys, expiries, sig := s.activeAdminKeysWithExpiry(ctx)
	s.lastAdminKeys = sig
	helloAck := protocol.WorkerServerMsg{
		Type:             "hello_ack",
		AdminPublicKeys:  keys,
		AdminKeyExpiries: expiries,
		Timestamp:        s.now(),
	}

	s.workerMu.Lock()
	if err := s.store.UpsertWorker(ctx, rec); err != nil {
		s.workerMu.Unlock()
		s.adminKeysMu.Unlock()
		s.logger.Error("register worker upsert failed", "worker_id", rec.WorkerID, "error", err)
		wc.cancel()
		return
	}
	if err := wc.enqueue(helloAck); err != nil {
		s.workerMu.Unlock()
		s.adminKeysMu.Unlock()
		wc.cancel()
		return
	}
	s.nextConnGen++
	wc.connGen = s.nextConnGen
	var superseded []string
	if prev := s.workers[rec.WorkerID]; prev != nil {
		for _, sid := range prev.snapshotSessionIDs() {
			if sid != "" && sid != rec.ActiveSessionID {
				superseded = append(superseded, sid)
			}
		}
		prev.cancel()
	}
	s.workers[rec.WorkerID] = wc
	s.workerConns.Store(rec.WorkerID, wc)
	if linker, ok := s.scheduler.(workerLinkRegistrar); ok {
		linker.RegisterWorkerLink(rec.WorkerID, wc.push)
	} else {
		s.scheduler.OnWorkerConnected(ctx, rec, wc.push)
	}
	s.workerMu.Unlock()
	s.adminKeysMu.Unlock()

	if len(superseded) > 0 {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.closeSessionIDsOnDisconnect(closeCtx, rec.WorkerID, superseded)
	}
}

func (s *Server) unregisterWorkerConn(workerID string, connGen uint64) bool {
	s.workerMu.Lock()
	wc := s.workers[workerID]
	if wc == nil || wc.connGen != connGen {
		s.workerMu.Unlock()
		return false
	}
	delete(s.workers, workerID)
	s.workerConns.Delete(workerID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if fenced, ok := s.scheduler.(workerConnDisconnector); ok {
		fenced.OnWorkerDisconnectedConn(ctx, workerID, wc.push)
	} else {
		s.scheduler.OnWorkerDisconnected(ctx, workerID)
	}
	// Capture the exact session IDs belonging to THIS disconnected generation BEFORE
	// releasing workerMu so a subsequent replacement connection's new session can never be closed.
	orphanIDs := s.snapshotWorkerSessionIDs(ctx, workerID, wc)
	s.workerMu.Unlock()

	s.closeSessionIDsOnDisconnect(ctx, workerID, orphanIDs)
	return true
}

func (s *Server) snapshotWorkerSessionIDs(ctx context.Context, workerID string, wc *workerConn) []string {
	seen := make(map[string]struct{})
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	for _, id := range wc.snapshotSessionIDs() {
		add(id)
	}
	if active, err := s.store.ListActiveSessions(ctx); err == nil {
		for _, sess := range active {
			if sess.AssignedWorkerID == workerID {
				add(sess.SessionID)
			}
		}
	}
	return ids
}

func (s *Server) closeSessionIDsOnDisconnect(ctx context.Context, workerID string, sessionIDs []string) {
	if s.sessions == nil || len(sessionIDs) == 0 {
		return
	}
	for _, sid := range sessionIDs {
		if tiles, ok := s.sessions.(tiledSessions); ok && tiles.LeasedSession(workerID) == sid {
			// Route a lost connection through the same per-worker termination
			// path as a Blender exit. Only losing the primary closes the grid.
			sess, err := s.store.GetSession(ctx, sid)
			if err == nil {
				err = tiles.HandleWorkerEvent(ctx, workerID, protocol.SessionEvent{Type: "closed", SessionID: sid,
					Epoch: sess.Epoch, Rev: sess.LatestRev, Message: "worker disconnected"})
			}
			if err != nil {
				s.logger.Warn("detach tiled worker", "worker_id", workerID, "session_id", sid, "error", err)
			}
			continue
		}
		if cerr := s.sessions.CloseSession(ctx, sid, "assigned worker disconnected"); cerr != nil {
			s.logger.Warn("close session on worker disconnect", "worker_id", workerID, "session_id", sid, "error", cerr)
		} else {
			s.recordAuditEvent(ctx, "session", sid, "session_closed", map[string]any{
				"worker_id": workerID,
				"reason":    "assigned worker disconnected",
			})
		}
	}
}

// Lock-free check called by Scheduler while holding Scheduler.mu; never acquires workerMu.
func (s *Server) isWorkerLiveBusy(workerID string) bool {
	if tiles, ok := s.sessions.(tiledSessions); ok && tiles.LeasedSession(workerID) != "" {
		return true
	}
	v, ok := s.workerConns.Load(workerID)
	if !ok {
		return false
	}
	wc, ok := v.(*workerConn)
	return ok && wc != nil && wc.liveBusy.Load()
}

// Viewport frames carry no session ID. Recheck the authoritative assignment even for
// cached IDs, since ownership can change after hello or a heartbeat.
func (s *Server) workerOwnsSession(ctx context.Context, workerID, sessionID string) bool {
	if workerID == "" || sessionID == "" {
		return false
	}
	sess, err := s.store.GetSession(ctx, sessionID)
	return err == nil && s.sessionMember(sess, workerID) &&
		sess.State != protocol.SessionClosed && sess.State != protocol.SessionExpired
}

func (s *Server) sessionMember(sess protocol.WarmSession, workerID string) bool {
	if sess.AssignedWorkerID == workerID {
		return true
	}
	tiles, ok := s.sessions.(tiledSessions)
	return ok && tiles.LeasedSession(workerID) == sess.SessionID
}

func (s *Server) cancelAllWorkerConns() {
	s.workerMu.Lock()
	conns := make([]*workerConn, 0, len(s.workers))
	for _, wc := range s.workers {
		conns = append(conns, wc)
	}
	s.workerMu.Unlock()

	for _, wc := range conns {
		if wc.cancel != nil {
			wc.cancel()
		}
	}
}

func (s *Server) pushToWorker(workerID string, msg protocol.WorkerServerMsg) error {
	s.workerMu.RLock()
	defer s.workerMu.RUnlock()
	wc := s.workers[workerID]

	if wc == nil {
		if p, ok := s.scheduler.(workerPusher); ok {
			return p.PushWorker(workerID, msg)
		}
		return protocol.ErrNotFound
	}

	if msg.Timestamp.IsZero() {
		msg.Timestamp = s.now()
	}

	if msg.Type == "assign_task" && wc.isLiveBusy() {
		return fmt.Errorf("%w: worker %s live session active or draining", protocol.ErrConflict, workerID)
	}
	if msg.Type == "start_session" || msg.Type == "session_resync" {
		if msg.Session == nil || !s.workerOwnsSession(context.Background(), workerID, msg.Session.SessionID) {
			return protocol.ErrForbidden
		}
	}
	return wc.enqueue(msg)
}

// Serialize snapshot and delivery so a racing hello cannot undo a revocation.
// A nil target refreshes every connected worker; a non-nil target may be enqueued
// directly before registerWorkerConn so hello_ack always precedes assign_task.
func (s *Server) pushAdminKeys(ctx context.Context, target *workerConn) {
	s.adminKeysMu.Lock()
	defer s.adminKeysMu.Unlock()
	keys, expiries, sig := s.activeAdminKeysWithExpiry(ctx)
	s.lastAdminKeys = sig
	msg := protocol.WorkerServerMsg{
		Type:             "hello_ack",
		AdminPublicKeys:  keys,
		AdminKeyExpiries: expiries,
		Timestamp:        s.now(),
	}
	if target != nil {
		if err := target.enqueue(msg); err != nil {
			target.cancel()
		}
		return
	}
	s.workerMu.RLock()
	defer s.workerMu.RUnlock()
	for _, wc := range s.workers {
		if err := wc.enqueue(msg); err != nil {
			// Force a fresh hello rather than leave a stale trust set in use.
			wc.cancel()
		}
	}
}

// Hold adminKeysMu across snapshot generation AND delivery so concurrent revocations
// and maintenance expiry refreshes cannot reorder older trust sets over newer ones.
func (s *Server) refreshAdminKeysIfChanged(ctx context.Context) {
	s.adminKeysMu.Lock()
	defer s.adminKeysMu.Unlock()
	keys, expiries, sig := s.activeAdminKeysWithExpiry(ctx)
	if sig == s.lastAdminKeys {
		return
	}
	s.lastAdminKeys = sig
	msg := protocol.WorkerServerMsg{
		Type:             "hello_ack",
		AdminPublicKeys:  keys,
		AdminKeyExpiries: expiries,
		Timestamp:        s.now(),
	}
	s.workerMu.RLock()
	defer s.workerMu.RUnlock()
	for _, wc := range s.workers {
		if err := wc.enqueue(msg); err != nil {
			wc.cancel()
		}
	}
}

// --- HTTP/WS router & embedded SPA ---

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// Health (public)
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)

	// Tokens (admin)
	mux.HandleFunc("GET /api/v1/tokens", s.handleListTokens)
	mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", s.handleRevokeToken)

	// Nodes / Workers
	mux.HandleFunc("POST /api/v1/nodes/join", s.handleNodeJoin)
	mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	mux.HandleFunc("PUT /api/v1/nodes/{id}/policy", s.handleUpdateNodePolicy)

	// Diagnostics bundle
	mux.HandleFunc("GET /api/v1/diagnostics/bundle", s.handleDiagnosticsBundle)

	// CAS
	mux.HandleFunc("POST /api/v1/cas/missing", s.handleCASMissing)
	mux.HandleFunc("PUT /api/v1/cas/blobs/{sha256}", s.handleCASPutBlob)
	mux.HandleFunc("GET /api/v1/cas/blobs/{sha256}", s.handleCASGetBlob)
	mux.HandleFunc("POST /api/v1/cas/uploads", s.handleCASInitUpload)
	mux.HandleFunc("PUT /api/v1/cas/uploads/{upload_id}/chunks/{idx}", s.handleCASPutChunk)
	mux.HandleFunc("POST /api/v1/cas/uploads/{upload_id}/commit", s.handleCASCommitUpload)

	// Jobs & Render Sets
	mux.HandleFunc("GET /api/v1/jobs", s.handleListJobs)
	mux.HandleFunc("POST /api/v1/jobs", s.handleCreateJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", s.handleCancelJob)
	mux.HandleFunc("POST /api/v1/jobs/{id}/pause", s.handlePauseJob)
	mux.HandleFunc("POST /api/v1/jobs/{id}/resume", s.handleResumeJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}/artifacts/{name}", s.handleGetJobArtifact)
	mux.HandleFunc("POST /api/v1/render-sets", s.handleCreateRenderSet)

	// Warm Live-Viewport Sessions
	mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.handleCloseSession)

	// WebSockets
	mux.HandleFunc("GET /api/v1/ws/worker", s.handleWorkerWS)
	mux.HandleFunc("GET /api/v1/ws/events", s.handleEventsWS)
	mux.HandleFunc("GET /api/v1/ws/sessions/{id}", s.handleSessionWS)

	// Embedded Web Monitor SPA + /api/* 404 fallback
	mux.Handle("/", s.spaHandler())

	return s.securityHeadersMiddleware(mux)
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) spaHandler() http.Handler {
	fileServer := http.FileServer(http.FS(s.webFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never serve SPA HTML for unknown /api/* routes.
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api" {
			writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "API endpoint not found")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeAPIError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
			return
		}

		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", spaContentSecurityPolicy)

		clean := path.Clean("/" + r.URL.Path)
		trimmed := strings.TrimPrefix(clean, "/")

		if trimmed != "" && trimmed != "index.html" {
			if fi, err := fs.Stat(s.webFS, trimmed); err == nil && !fi.IsDir() {
				if strings.HasPrefix(trimmed, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		// Serve index.html for `/` and all SPA client-side routes (/nodes, /jobs, /live, /admin, ...).
		indexBytes, err := fs.ReadFile(s.webFS, "index.html")
		if err != nil {
			http.Error(w, "embedded web UI unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(indexBytes)
		}
	})
}
