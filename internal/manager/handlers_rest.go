// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// --- Auth & error helpers ---

func (s *Server) authenticate(
	w http.ResponseWriter,
	r *http.Request,
	allowQueryToken bool,
	requiredScope string,
	allowedRoles ...protocol.Role,
) (protocol.Principal, bool) {
	rawToken := extractBearerToken(r, allowQueryToken)
	if rawToken == "" {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing bearer token")
		return protocol.Principal{}, false
	}

	principal, err := s.auth.VerifyBearer(r.Context(), rawToken, "")
	if err != nil {
		s.writeDomainError(w, err)
		return protocol.Principal{}, false
	}

	if len(allowedRoles) > 0 && !slices.Contains(allowedRoles, principal.Role) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN", fmt.Sprintf("role %q is not permitted for this endpoint", principal.Role))
		return protocol.Principal{}, false
	}

	// Admin tokens minted with "*" or "admin:*" have full control-plane access.
	if principal.Role == protocol.RoleAdmin {
		if requiredScope != "" && !principalHasAnyScope(principal.Scopes, "*", "admin:*", requiredScope) {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN", fmt.Sprintf("missing scope %q", requiredScope))
			return protocol.Principal{}, false
		}
		return principal, true
	}

	if requiredScope != "" {
		if _, err := s.auth.VerifyBearer(r.Context(), rawToken, requiredScope); err != nil {
			s.writeDomainError(w, err)
			return protocol.Principal{}, false
		}
	}
	return principal, true
}

func extractBearerToken(r *http.Request, allowQuery bool) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	if allowQuery {
		if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
			return tok
		}
	}
	return ""
}

func principalHasAnyScope(scopes []string, wants ...string) bool {
	for _, want := range wants {
		if want == "" {
			continue
		}
		for _, sc := range scopes {
			if sc == "*" || sc == want {
				return true
			}
			if strings.HasSuffix(sc, ":*") {
				prefix := strings.TrimSuffix(sc, "*")
				if strings.HasPrefix(want, prefix) {
					return true
				}
			}
		}
	}
	return false
}

func (s *Server) writeDomainError(w http.ResponseWriter, err error) {
	var apiErr *protocol.APIError
	if errors.As(err, &apiErr) {
		writeAPIError(w, http.StatusBadRequest, apiErr.Code, apiErr.Message)
		return
	}
	switch {
	case errors.Is(err, protocol.ErrUnauthorized):
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", err.Error())
	case errors.Is(err, protocol.ErrForbidden):
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN", err.Error())
	case errors.Is(err, protocol.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, protocol.ErrConflict):
		writeAPIError(w, http.StatusConflict, "CONFLICT", err.Error())
	case errors.Is(err, protocol.ErrStaleLease):
		writeAPIError(w, http.StatusConflict, "STALE_LEASE", err.Error())
	case errors.Is(err, protocol.ErrChecksumMismatch):
		writeAPIError(w, http.StatusBadRequest, "CHECKSUM_MISMATCH", err.Error())
	case errors.Is(err, protocol.ErrUnsupportedCodec):
		writeAPIError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_CODEC", err.Error())
	case errors.Is(err, protocol.ErrQuotaExceeded):
		writeAPIError(w, http.StatusTooManyRequests, "QUOTA_EXCEEDED", err.Error())
	case errors.Is(err, protocol.ErrInvalidPath),
		errors.Is(err, protocol.ErrPathCaseCollision),
		errors.Is(err, protocol.ErrInvalidRequest),
		errors.Is(err, protocol.ErrInvalidFrame):
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
	default:
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, protocol.APIError{
		Code:    code,
		Message: message,
	})
}

func decodeJSONBody(r *http.Request, maxBytes int64, dst any) error {
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBytes))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", protocol.ErrInvalidRequest, err)
	}
	return nil
}

// --- Health ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.now()

	workers, _ := s.store.ListWorkers(ctx, protocol.WorkerFilter{})
	jobs, _ := s.store.ListJobs(ctx, protocol.JobFilter{})
	sessions, _ := s.store.ListActiveSessions(ctx)

	readyWorkers := 0
	for _, wk := range workers {
		if wk.Status == protocol.WorkerReady {
			readyWorkers++
		}
	}
	runningJobs, queuedJobs := 0, 0
	for _, j := range jobs {
		switch j.State {
		case protocol.JobRunning, protocol.JobMerging:
			runningJobs++
		case protocol.JobQueued:
			queuedJobs++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":                 "ok",
		"manager_id":             s.cfg.ManagerID,
		"version":                s.cfg.Version,
		"tls_fingerprint_sha256": s.TLSFingerprintSHA256(),
		"uptime_seconds":         int64(now.Sub(s.startedAt).Seconds()),
		"workers_ready":          readyWorkers,
		"workers_total":          len(workers),
		"jobs_running":           runningJobs,
		"jobs_queued":            queuedJobs,
		"sessions_active":        len(sessions),
		"sqlite_wal":             true,
		"mdns_service":           protocol.MDNSServiceType + "." + protocol.MDNSDomain,
		"timestamp":              now,
	})
}

// --- Tokens ---

type createTokenRequest struct {
	Role          protocol.Role `json:"role"`
	SubjectID     string        `json:"subject_id"`
	Scopes        []string      `json:"scopes,omitempty"`
	SingleUse     bool          `json:"single_use,omitempty"`
	TTLSeconds    int64         `json:"ttl_seconds,omitempty"`
	PubKeyEd25519 []byte        `json:"pubkey_ed25519,omitempty"`
	WithPIN       *bool         `json:"with_pin,omitempty"`
}

type createTokenResponse struct {
	Token       string                   `json:"token"`
	PIN         string                   `json:"pin,omitempty"`
	PairingCode string                   `json:"pairing_code,omitempty"`
	Record      protocol.AuthTokenRecord `json:"record"`
}

func (s *Server) activeAdminKeysWithExpiry(ctx context.Context) ([][]byte, []int64, string) {
	tokens, err := s.store.ListTokens(ctx)
	if err != nil {
		s.logger.Warn("list admin signing keys", "error", err)
		return [][]byte{}, []int64{}, ""
	}
	now := s.now()
	// Track the latest expiry per unique Ed25519 public key (0 = non-expiring).
	type keyInfo struct {
		key      []byte
		expiryNS int64 // 0 means never expires
	}
	byKey := make(map[string]keyInfo)
	order := make([]string, 0)
	for _, t := range tokens {
		key := t.PubKeyEd25519
		if t.Role != protocol.RoleAdmin || t.RevokedAt != nil ||
			(t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)) ||
			len(key) != ed25519.PublicKeySize {
			continue
		}
		var exp int64
		if t.ExpiresAt != nil {
			exp = t.ExpiresAt.UTC().UnixNano()
		}
		k := string(key)
		if prev, exists := byKey[k]; !exists {
			order = append(order, k)
			byKey[k] = keyInfo{key: key, expiryNS: exp}
		} else if prev.expiryNS != 0 && (exp == 0 || exp > prev.expiryNS) {
			prev.expiryNS = exp
			byKey[k] = prev
		}
	}
	keys := make([][]byte, 0, len(order))
	expiries := make([]int64, 0, len(order))
	var sig strings.Builder
	for _, k := range order {
		info := byKey[k]
		keys = append(keys, info.key)
		expiries = append(expiries, info.expiryNS)
		_, _ = fmt.Fprintf(&sig, "%x:%d;", info.key, info.expiryNS)
	}
	return keys, expiries, sig.String()
}

func (s *Server) activeAdminPublicKeys(ctx context.Context) [][]byte {
	keys, _, _ := s.activeAdminKeysWithExpiry(ctx)
	return keys
}

// WorkerSigningKeys provides the embedded worker with the same trust set as a joining node.
func (s *Server) WorkerSigningKeys(ctx context.Context) []ed25519.PublicKey {
	keys := s.activeAdminPublicKeys(ctx)
	out := make([]ed25519.PublicKey, len(keys))
	for i, key := range keys {
		out[i] = key
	}
	return out
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "tokens:read", protocol.RoleAdmin); !ok {
		return
	}
	tokens, err := s.store.ListTokens(r.Context())
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if tokens == nil {
		tokens = []protocol.AuthTokenRecord{}
	}
	writeJSON(w, http.StatusOK, tokens)
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "tokens:write", protocol.RoleAdmin); !ok {
		return
	}

	var req createTokenRequest
	if err := decodeJSONBody(r, 1<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	if req.Role == "" || strings.TrimSpace(req.SubjectID) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "role and subject_id are required")
		return
	}
	if req.TTLSeconds < 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "ttl_seconds must be non-negative")
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second

	if req.Role == protocol.RoleJoin {
		wantPIN := req.WithPIN == nil || *req.WithPIN
		if wantPIN {
			if pinSvc, ok := s.auth.(pairingPINService); ok {
				pin, joinToken, rec, err := pinSvc.CreatePairingPIN(r.Context(), req.SubjectID, ttl)
				if err != nil {
					s.writeDomainError(w, err)
					return
				}
				pairingCode := pin
				if len(pin) == 6 {
					pairingCode = pin[:3] + "-" + pin[3:]
				}
				s.recordAuditEvent(r.Context(), "token", rec.TokenID, "token_minted", map[string]any{
					"role":       rec.Role,
					"subject_id": rec.SubjectID,
					"single_use": rec.SingleUse,
				})
				writeJSON(w, http.StatusCreated, createTokenResponse{
					Token:       joinToken,
					PIN:         pin,
					PairingCode: pairingCode,
					Record:      rec,
				})
				return
			}
		}
		req.SingleUse = true
	}

	if req.SingleUse && req.Role != protocol.RoleJoin {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "single_use is only supported for join tokens")
		return
	}

	minter, ok := s.auth.(tokenMinter)
	if !ok {
		writeAPIError(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", "authenticator does not support token minting")
		return
	}
	scopes := req.Scopes
	if len(scopes) == 0 {
		scopes = defaultScopesForRole(req.Role)
	}
	rawToken, rec, err := minter.MintTokenWithPubKey(
		r.Context(),
		req.Role,
		req.SubjectID,
		scopes,
		ttl,
		req.SingleUse,
		ed25519.PublicKey(req.PubKeyEd25519),
	)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.recordAuditEvent(r.Context(), "token", rec.TokenID, "token_minted", map[string]any{
		"role":       rec.Role,
		"subject_id": rec.SubjectID,
		"single_use": rec.SingleUse,
	})
	if rec.Role == protocol.RoleAdmin && len(rec.PubKeyEd25519) == ed25519.PublicKeySize {
		s.pushAdminKeys(r.Context(), nil)
	}
	writeJSON(w, http.StatusCreated, createTokenResponse{
		Token:  rawToken,
		Record: rec,
	})
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "tokens:write", protocol.RoleAdmin); !ok {
		return
	}
	tokenID := strings.TrimSpace(r.PathValue("id"))
	if tokenID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "token id is required")
		return
	}
	if err := s.store.RevokeToken(r.Context(), tokenID); err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.revokeWSToken(tokenID)
	s.recordAuditEvent(r.Context(), "token", tokenID, "token_revoked", map[string]any{})
	// RevokeToken returns no token metadata. Refresh from the authoritative list.
	s.pushAdminKeys(r.Context(), nil)
	w.WriteHeader(http.StatusNoContent)
}

func defaultScopesForRole(role protocol.Role) []string {
	switch role {
	case protocol.RoleAdmin:
		return []string{"*"}
	case protocol.RoleClient:
		return []string{"jobs:*", "sessions:*", "cas:*", "nodes:read", "events:read", "diagnostics:read"}
	case protocol.RoleWorker:
		return []string{"worker:connect", "tasks:execute", "cas:read", "cas:write", "sessions:execute"}
	case protocol.RoleJoin:
		return []string{"nodes:join"}
	default:
		return nil
	}
}

// --- Nodes / Workers ---

type nodeJoinRequest struct {
	JoinToken     string `json:"join_token,omitempty"`
	PIN           string `json:"pin,omitempty"`
	PairingCode   string `json:"pairing_code,omitempty"`
	WorkerID      string `json:"worker_id"`
	Hostname      string `json:"hostname,omitempty"`
	PubKeyEd25519 []byte `json:"pubkey_ed25519,omitempty"`
}

type nodeJoinResponse struct {
	AdminPublicKeys      [][]byte `json:"admin_public_keys,omitempty"`
	AdminKeyExpiries     []int64  `json:"admin_key_expiries,omitempty"`
	WorkerID             string   `json:"worker_id"`
	WorkerToken          string   `json:"worker_token"`
	Token                string   `json:"token"`
	ManagerID            string   `json:"manager_id"`
	TLSFingerprintSHA256 string   `json:"tls_fingerprint_sha256,omitempty"`
}

func (s *Server) handleNodeJoin(w http.ResponseWriter, r *http.Request) {
	var req nodeJoinRequest
	if err := decodeJSONBody(r, 1<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "worker_id is required")
		return
	}

	joinToken := strings.TrimSpace(req.JoinToken)
	if joinToken == "" {
		if hdrTok := extractBearerToken(r, false); strings.HasPrefix(hdrTok, protocol.TokenPrefixJoin) {
			joinToken = hdrTok
		}
	}

	pinRaw := strings.TrimSpace(req.PIN)
	if pinRaw == "" {
		pinRaw = strings.TrimSpace(req.PairingCode)
	}

	var (
		workerToken string
		err         error
	)
	switch {
	case joinToken != "":
		workerToken, err = s.auth.ExchangeJoinToken(r.Context(), joinToken, workerID, req.PubKeyEd25519)
	case pinRaw != "":
		cleanPIN := strings.ReplaceAll(strings.ReplaceAll(pinRaw, "-", ""), " ", "")
		pinSvc, ok := s.auth.(pairingPINService)
		if !ok {
			writeAPIError(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", "pairing PIN exchange not supported")
			return
		}
		workerToken, err = pinSvc.ExchangePairingPIN(r.Context(), cleanPIN, workerID, req.PubKeyEd25519)
	default:
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "join_token or 6-digit pin is required")
		return
	}
	if err != nil {
		s.writeDomainError(w, err)
		return
	}

	s.recordAuditEvent(r.Context(), "worker", workerID, "node_joined", map[string]any{
		"worker_id": workerID,
		"hostname":  req.Hostname,
	})

	adminKeys, adminExpiries, _ := s.activeAdminKeysWithExpiry(r.Context())
	writeJSON(w, http.StatusOK, nodeJoinResponse{
		AdminPublicKeys:      adminKeys,
		AdminKeyExpiries:     adminExpiries,
		WorkerID:             workerID,
		WorkerToken:          workerToken,
		Token:                workerToken,
		ManagerID:            s.cfg.ManagerID,
		TLSFingerprintSHA256: s.TLSFingerprintSHA256(),
	})
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "nodes:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}

	q := r.URL.Query()
	filter := protocol.WorkerFilter{
		Status:         protocol.WorkerStatus(strings.TrimSpace(q.Get("status"))),
		BlenderVersion: strings.TrimSpace(q.Get("blender_version")),
		Engine:         protocol.RenderEngine(strings.TrimSpace(q.Get("engine"))),
		OnlyReady:      strings.EqualFold(q.Get("only_ready"), "true") || q.Get("only_ready") == "1",
	}
	if rawVRAM := strings.TrimSpace(q.Get("min_vram_mb")); rawVRAM != "" {
		if v, err := strconv.ParseInt(rawVRAM, 10, 64); err == nil && v >= 0 {
			filter.MinVRAMMB = v
		}
	}

	workers, err := s.store.ListWorkers(r.Context(), filter)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if workers == nil {
		workers = []protocol.WorkerRecord{}
	}
	writeJSON(w, http.StatusOK, workers)
}

func (s *Server) handleUpdateNodePolicy(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r, false, "", protocol.RoleAdmin, protocol.RoleWorker)
	if !ok {
		return
	}
	workerID := strings.TrimSpace(r.PathValue("id"))
	if workerID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "worker id is required")
		return
	}

	var policy protocol.WorkerPolicy
	if principal.Role == protocol.RoleWorker {
		// Enrolled workers receive worker:connect, without cluster-wide nodes:write.
		if principal.SubjectID != workerID || !principalHasAnyScope(principal.Scopes, "worker:connect", "nodes:write") {
			s.writeDomainError(w, protocol.ErrForbidden)
			return
		}
		// Shadow admin fields to reject even an explicit null or empty object.
		var patch struct {
			protocol.WorkerPolicy
			ScheduleGrid json.RawMessage `json:"schedule_grid"`
			SharedMounts json.RawMessage `json:"shared_mounts"`
		}
		if err := decodeJSONBody(r, 1<<20, &patch); err != nil {
			s.writeDomainError(w, err)
			return
		}
		if patch.ScheduleGrid != nil || patch.SharedMounts != nil {
			s.writeDomainError(w, protocol.ErrForbidden)
			return
		}
		policy = patch.WorkerPolicy
		switch policy.Status {
		case "", protocol.WorkerReady, protocol.WorkerIdlePaused, protocol.WorkerDraining, protocol.WorkerDrained, protocol.WorkerOffline:
		case "READY":
			policy.Status = protocol.WorkerReady
		case "PAUSED_BY_USER":
			policy.Status = protocol.WorkerIdlePaused
		case "DRAINING":
			policy.Status = protocol.WorkerDraining
		case "DRAINED":
			policy.Status = protocol.WorkerDrained
		case "OFFLINE":
			policy.Status = protocol.WorkerOffline
		default:
			s.writeDomainError(w, protocol.ErrForbidden)
			return
		}
	} else {
		if !principalHasAnyScope(principal.Scopes, "admin:*", "nodes:write") {
			s.writeDomainError(w, protocol.ErrForbidden)
			return
		}
		if err := decodeJSONBody(r, 1<<20, &policy); err != nil {
			s.writeDomainError(w, err)
			return
		}
	}

	if err := s.store.SetWorkerPolicy(r.Context(), workerID, policy); err != nil {
		s.writeDomainError(w, err)
		return
	}
	updated, err := s.store.GetWorker(r.Context(), workerID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}

	// Best-effort live push to connected worker so policy takes effect immediately.
	_ = s.pushToWorker(workerID, protocol.WorkerServerMsg{
		Type:      "policy_update",
		Policy:    &policy,
		Timestamp: s.now(),
	})

	s.recordAuditEvent(r.Context(), "worker", workerID, "policy_updated", map[string]any{
		"status":                updated.Status,
		"local_override_mode":   updated.LocalOverrideMode,
		"vram_reserved_user_mb": updated.VRAMReservedUserMB,
		"allow_autoexec":        updated.AllowAutoexec,
	})

	writeJSON(w, http.StatusOK, updated)
}

// --- Diagnostics bundle ---

func (s *Server) handleDiagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "diagnostics:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	var buf bytes.Buffer
	if err := s.BuildDiagnosticsBundle(r.Context(), &buf); err != nil {
		s.writeDomainError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="rayflock-diagnostics.tar.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// --- CAS ---

type casMissingRequest struct {
	Hashes []string `json:"hashes"`
}

type casMissingResponse struct {
	Missing []string `json:"missing"`
	Present []string `json:"present"`
}

func (s *Server) handleCASMissing(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "cas:read", protocol.RoleAdmin, protocol.RoleClient, protocol.RoleWorker); !ok {
		return
	}
	var req casMissingRequest
	if err := decodeJSONBody(r, 8<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	missing, present, err := s.cas.CheckMissing(r.Context(), req.Hashes)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if missing == nil {
		missing = []string{}
	}
	if present == nil {
		present = []string{}
	}
	writeJSON(w, http.StatusOK, casMissingResponse{
		Missing: missing,
		Present: present,
	})
}

func (s *Server) handleCASPutBlob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "cas:write", protocol.RoleAdmin, protocol.RoleClient, protocol.RoleWorker); !ok {
		return
	}
	sha := strings.TrimSpace(r.PathValue("sha256"))
	if !protocol.IsValidSHA256Hex(sha) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid sha256 digest")
		return
	}

	codec, err := parseContentEncodingCodec(r.Header.Get("Content-Encoding"))
	if err != nil {
		s.writeDomainError(w, err)
		return
	}

	expectedSize, err := parseExpectedBlobSize(r, codec)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}

	meta, err := s.cas.PutStream(r.Context(), sha, expectedSize, codec, r.Body)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (s *Server) handleCASGetBlob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "cas:read", protocol.RoleAdmin, protocol.RoleClient, protocol.RoleWorker); !ok {
		return
	}
	sha := strings.TrimSpace(r.PathValue("sha256"))
	if !protocol.IsValidSHA256Hex(sha) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid sha256 digest")
		return
	}

	acceptZstd := acceptsEncoding(r.Header.Get("Accept-Encoding"), "zstd")
	rc, meta, outCodec, err := s.cas.OpenStream(r.Context(), sha, acceptZstd)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	ct := meta.MediaType
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-RayFlock-SHA256", meta.SHA256)
	w.Header().Set("X-RayFlock-Size", strconv.FormatInt(meta.SizeBytes, 10))
	w.Header().Set("X-RayFlock-Uncompressed-Size", strconv.FormatInt(meta.SizeBytes, 10))
	w.Header().Set("ETag", `"`+meta.SHA256+`"`)
	w.Header().Set("Cache-Control", "private, no-store")

	if outCodec == protocol.CodecZstd {
		w.Header().Set("Content-Encoding", "zstd")
		if meta.CompressedSizeBytes > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(meta.CompressedSizeBytes, 10))
		}
	} else if meta.SizeBytes >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	}

	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) handleCASInitUpload(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "cas:write", protocol.RoleAdmin, protocol.RoleClient, protocol.RoleWorker); !ok {
		return
	}
	var req protocol.InitUploadRequest
	if err := decodeJSONBody(r, 1<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	u, err := s.cas.InitChunkedUpload(r.Context(), req)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, u)
}

func (s *Server) handleCASPutChunk(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "cas:write", protocol.RoleAdmin, protocol.RoleClient, protocol.RoleWorker); !ok {
		return
	}
	uploadID := strings.TrimSpace(r.PathValue("upload_id"))
	idx, err := strconv.Atoi(strings.TrimSpace(r.PathValue("idx")))
	if err != nil || idx < 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid chunk index")
		return
	}
	codec, err := parseContentEncodingCodec(r.Header.Get("Content-Encoding"))
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	chunkSHA := strings.TrimSpace(r.Header.Get("X-RayFlock-Chunk-SHA256"))

	if err := s.cas.PutChunk(r.Context(), uploadID, idx, chunkSHA, codec, r.Body); err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"upload_id":   uploadID,
		"chunk_index": idx,
		"stored":      true,
	})
}

func (s *Server) handleCASCommitUpload(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "cas:write", protocol.RoleAdmin, protocol.RoleClient, protocol.RoleWorker); !ok {
		return
	}
	uploadID := strings.TrimSpace(r.PathValue("upload_id"))
	meta, err := s.cas.CommitChunkedUpload(r.Context(), uploadID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func parseContentEncodingCodec(raw string) (protocol.Codec, error) {
	ce := strings.ToLower(strings.TrimSpace(raw))
	switch ce {
	case "", "identity":
		return protocol.CodecIdentity, nil
	case "zstd":
		return protocol.CodecZstd, nil
	default:
		return "", fmt.Errorf("%w: unsupported Content-Encoding %q", protocol.ErrUnsupportedCodec, raw)
	}
}

func parseExpectedBlobSize(r *http.Request, codec protocol.Codec) (int64, error) {
	for _, hdr := range []string{"X-RayFlock-Uncompressed-Size", "X-RayFlock-Size"} {
		if raw := strings.TrimSpace(r.Header.Get(hdr)); raw != "" {
			sz, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || sz < 0 {
				return 0, fmt.Errorf("%w: invalid %s header %q", protocol.ErrInvalidRequest, hdr, raw)
			}
			return sz, nil
		}
	}
	// Content-Length represents uncompressed size only when transfer encoding is identity.
	if codec == protocol.CodecIdentity && r.ContentLength >= 0 {
		return r.ContentLength, nil
	}
	return 0, nil
}

func acceptsEncoding(headerVal, token string) bool {
	if headerVal == "" {
		return false
	}
	for _, part := range strings.Split(headerVal, ",") {
		enc, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), token) {
			return true
		}
	}
	return false
}

// --- Jobs & Render Sets ---

type jobDetailResponse struct {
	Job       protocol.Job        `json:"job"`
	Tasks     []protocol.Task     `json:"tasks"`
	Artifacts []protocol.Artifact `json:"artifacts"`
}

type pauseJobRequest struct {
	Mode protocol.StopMode `json:"mode,omitempty"`
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "jobs:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	q := r.URL.Query()
	filter := protocol.JobFilter{
		RenderSetID: strings.TrimSpace(q.Get("render_set_id")),
		CreatedBy:   strings.TrimSpace(q.Get("created_by")),
	}
	if rawStates := strings.TrimSpace(q.Get("state")); rawStates != "" {
		for _, part := range strings.Split(rawStates, ",") {
			if st := strings.TrimSpace(part); st != "" {
				filter.States = append(filter.States, protocol.JobState(st))
			}
		}
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			filter.Limit = n
		}
	}

	jobs, err := s.store.ListJobs(r.Context(), filter)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if jobs == nil {
		jobs = []protocol.Job{}
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r, false, "jobs:write", protocol.RoleAdmin, protocol.RoleClient)
	if !ok {
		return
	}
	var req protocol.CreateJobRequest
	if err := decodeJSONBody(r, 16<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	job, err := s.scheduler.SubmitJob(r.Context(), req, principal.SubjectID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "jobs:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	tasks, err := s.store.ListTasksByJob(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	artifacts, err := s.store.ListArtifacts(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	for i := range tasks {
		tasks[i].LeaseToken = ""
	}
	if tasks == nil {
		tasks = []protocol.Task{}
	}
	if artifacts == nil {
		artifacts = []protocol.Artifact{}
	}
	writeJSON(w, http.StatusOK, jobDetailResponse{
		Job:       job,
		Tasks:     tasks,
		Artifacts: artifacts,
	})
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "jobs:write", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := s.scheduler.CancelJob(r.Context(), jobID); err != nil {
		s.writeDomainError(w, err)
		return
	}
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handlePauseJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "jobs:write", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	mode := protocol.StopModeGraceful
	if r.Body != nil {
		var req pauseJobRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
			return
		}
		if req.Mode != "" {
			mode = req.Mode
		}
	}
	if err := s.scheduler.PauseJob(r.Context(), jobID, mode); err != nil {
		s.writeDomainError(w, err)
		return
	}
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleResumeJob(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "jobs:write", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	if err := s.scheduler.ResumeJob(r.Context(), jobID); err != nil {
		s.writeDomainError(w, err)
		return
	}
	job, err := s.store.GetJob(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleGetJobArtifact(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, true, "jobs:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	jobID := strings.TrimSpace(r.PathValue("id"))
	name := strings.TrimSpace(r.PathValue("name"))
	if jobID == "" || name == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "job id and artifact name are required")
		return
	}

	artifacts, err := s.store.ListArtifacts(r.Context(), jobID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	var matched *protocol.Artifact
	for i := range artifacts {
		if artifacts[i].Name == name || artifacts[i].ArtifactID == name {
			matched = &artifacts[i]
			break
		}
	}
	if matched == nil {
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "artifact not found")
		return
	}

	acceptZstd := acceptsEncoding(r.Header.Get("Accept-Encoding"), "zstd")
	rc, meta, outCodec, err := s.cas.OpenStream(r.Context(), matched.BlobSHA256, acceptZstd)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	ct := matched.ContentType
	if ct == "" {
		ct = meta.MediaType
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	safeName := filepath.Base(strings.ReplaceAll(matched.Name, "\\", "/"))
	safeName = strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(safeName)
	if safeName == "" || safeName == "." || safeName == "/" {
		safeName = "artifact.bin"
	}

	disp := "attachment"
	switch strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0])) {
	case "image/png", "image/jpeg", "image/webp":
		disp = "inline"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disp, safeName))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-RayFlock-SHA256", matched.BlobSHA256)
	w.Header().Set("X-RayFlock-Size", strconv.FormatInt(meta.SizeBytes, 10))
	if outCodec == protocol.CodecZstd {
		w.Header().Set("Content-Encoding", "zstd")
		if meta.CompressedSizeBytes > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(meta.CompressedSizeBytes, 10))
		}
	} else if meta.SizeBytes >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	}

	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) handleCreateRenderSet(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r, false, "jobs:write", protocol.RoleAdmin, protocol.RoleClient)
	if !ok {
		return
	}
	var req protocol.CreateRenderSetRequest
	if err := decodeJSONBody(r, 16<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	jobs, err := s.scheduler.SubmitRenderSet(r.Context(), req, principal.SubjectID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if jobs == nil {
		jobs = []protocol.Job{}
	}
	writeJSON(w, http.StatusCreated, jobs)
}

// --- Warm Sessions ---

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "sessions:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	sessions, err := s.store.ListActiveSessions(r.Context())
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if sessions == nil {
		sessions = []protocol.WarmSession{}
	}
	if tiles, ok := s.sessions.(tiledSessions); ok {
		for i := range sessions {
			tiles.SessionTiles(&sessions[i])
		}
	}
	writeJSON(w, http.StatusOK, sessions)
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r, false, "sessions:write", protocol.RoleAdmin, protocol.RoleClient)
	if !ok {
		return
	}
	var req protocol.CreateSessionRequest
	if err := decodeJSONBody(r, 4<<20, &req); err != nil {
		s.writeDomainError(w, err)
		return
	}
	req.Codec, ok = protocol.NormalizeFrameCodecName(req.Codec)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "UNSUPPORTED_CODEC", "unsupported live frame codec")
		return
	}
	sess, err := s.sessions.CreateSession(r.Context(), req, principal.SubjectID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.recordAuditEvent(r.Context(), "session", sess.SessionID, "session_created", map[string]any{
		"name":               sess.Name,
		"assigned_worker_id": sess.AssignedWorkerID,
		"engine":             sess.Engine,
	})
	writeJSON(w, http.StatusCreated, sess)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "sessions:read", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	sess, err := s.store.GetSession(r.Context(), sessionID)
	if err != nil {
		s.writeDomainError(w, err)
		return
	}
	if tiles, ok := s.sessions.(tiledSessions); ok {
		tiles.SessionTiles(&sess)
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleCloseSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r, false, "sessions:write", protocol.RoleAdmin, protocol.RoleClient); !ok {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	if err := s.sessions.CloseSession(r.Context(), sessionID, "closed by client"); err != nil {
		s.writeDomainError(w, err)
		return
	}
	s.recordAuditEvent(r.Context(), "session", sessionID, "session_closed", map[string]any{})
	sess, err := s.store.GetSession(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"session_id": sessionID,
			"state":      protocol.SessionClosed,
		})
		return
	}
	writeJSON(w, http.StatusOK, sess)
}
