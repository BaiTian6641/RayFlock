// SPDX-License-Identifier: Apache-2.0
package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	// AutoexecGrantDomain provides domain separation for Ed25519 autoexec signatures.
	AutoexecGrantDomain = "rayflock:autoexec-grant:v1:"

	tokenSecretBytes   = 32 // 256 bits of cryptographic entropy
	tokenPrefixRandLen = 8  // 8 base64url chars (~48 bits) beyond role prefix
	defaultPINTL       = 10 * time.Minute
)

var defaultWorkerScopes = []string{
	"worker:connect",
	"tasks:execute",
	"cas:read",
	"cas:write",
	"sessions:execute",
}

// Compile-time assertion that Service implements contracts.Authenticator.
var _ contracts.Authenticator = (*Service)(nil)

// Option configures an auth Service.
type Option func(*Service)

// WithClock injects a deterministic clock (e.g. testutil.FakeClock.Now).
func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.nowFn = now
		}
	}
}

type pinEntry struct {
	pinHash   [32]byte
	joinToken string
	tokenID   string
	expiresAt time.Time
}

// Service implements bearer token minting/verification, 6-digit pairing PINs,
// atomic single-use join token exchange, and Ed25519 autoexec grant verification.
type Service struct {
	store contracts.Store
	nowFn func() time.Time

	pinMu   sync.Mutex
	pins    map[string]pinEntry // keyed by tokenID; PIN matched via constant-time hash compare
}

// NewService constructs an auth Service backed by st.
func NewService(st contracts.Store, opts ...Option) *Service {
	s := &Service{
		store: st,
		nowFn: func() time.Time { return time.Now().UTC() },
		pins:  make(map[string]pinEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

// RolePrefix returns the canonical RayFlock token prefix for a given role.
func RolePrefix(role protocol.Role) (string, error) {
	switch role {
	case protocol.RoleAdmin:
		return protocol.TokenPrefixAdmin, nil
	case protocol.RoleWorker:
		return protocol.TokenPrefixWorker, nil
	case protocol.RoleClient:
		return protocol.TokenPrefixClient, nil
	case protocol.RoleJoin:
		return protocol.TokenPrefixJoin, nil
	default:
		return "", fmt.Errorf("%w: unsupported role %q", protocol.ErrInvalidRequest, role)
	}
}

// ExtractTokenPrefix validates the role prefix and extracts the indexable short prefix.
func ExtractTokenPrefix(rawToken string) (prefix string, role protocol.Role, err error) {
	rawToken = strings.TrimSpace(rawToken)
	var rolePref string
	switch {
	case strings.HasPrefix(rawToken, protocol.TokenPrefixAdmin):
		rolePref = protocol.TokenPrefixAdmin
		role = protocol.RoleAdmin
	case strings.HasPrefix(rawToken, protocol.TokenPrefixWorker):
		rolePref = protocol.TokenPrefixWorker
		role = protocol.RoleWorker
	case strings.HasPrefix(rawToken, protocol.TokenPrefixClient):
		rolePref = protocol.TokenPrefixClient
		role = protocol.RoleClient
	case strings.HasPrefix(rawToken, protocol.TokenPrefixJoin):
		rolePref = protocol.TokenPrefixJoin
		role = protocol.RoleJoin
	default:
		return "", "", protocol.ErrUnauthorized
	}

	minLen := len(rolePref) + tokenPrefixRandLen
	if len(rawToken) < minLen {
		return "", "", protocol.ErrUnauthorized
	}
	return rawToken[:minLen], role, nil
}

// MintToken generates a high-entropy opaque bearer token for the given role and
// stores ONLY its SHA-256 hash and short prefix in the underlying Store.
func (s *Service) MintToken(
	ctx context.Context,
	role protocol.Role,
	subjectID string,
	scopes []string,
	ttl time.Duration,
	singleUse bool,
) (string, protocol.AuthTokenRecord, error) {
	return s.MintTokenWithPubKey(ctx, role, subjectID, scopes, ttl, singleUse, nil)
}

// MintTokenWithPubKey mints a token like MintToken and optionally binds an Ed25519
// public key (used for admin autoexec grant verification or worker node identity).
func (s *Service) MintTokenWithPubKey(
	ctx context.Context,
	role protocol.Role,
	subjectID string,
	scopes []string,
	ttl time.Duration,
	singleUse bool,
	pubKeyEd25519 ed25519.PublicKey,
) (string, protocol.AuthTokenRecord, error) {
	rolePref, err := RolePrefix(role)
	if err != nil {
		return "", protocol.AuthTokenRecord{}, err
	}
	if strings.TrimSpace(subjectID) == "" {
		return "", protocol.AuthTokenRecord{}, fmt.Errorf("%w: subject_id is required", protocol.ErrInvalidRequest)
	}
	if len(pubKeyEd25519) > 0 && len(pubKeyEd25519) != ed25519.PublicKeySize {
		return "", protocol.AuthTokenRecord{}, fmt.Errorf("%w: invalid Ed25519 public key length %d", protocol.ErrInvalidRequest, len(pubKeyEd25519))
	}

	secretBytes := make([]byte, tokenSecretBytes)
	if _, err := rand.Read(secretBytes); err != nil {
		return "", protocol.AuthTokenRecord{}, fmt.Errorf("generate token entropy: %w", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(secretBytes)
	rawToken := rolePref + secret
	tokenPrefix := rawToken[:len(rolePref)+tokenPrefixRandLen]
	hash := sha256.Sum256([]byte(rawToken))

	idBytes := make([]byte, 12)
	if _, err := rand.Read(idBytes); err != nil {
		return "", protocol.AuthTokenRecord{}, fmt.Errorf("generate token_id: %w", err)
	}
	now := s.now()

	var expiresAt *time.Time
	if ttl > 0 {
		exp := now.Add(ttl)
		expiresAt = &exp
	}

	scopesCopy := make([]string, len(scopes))
	copy(scopesCopy, scopes)

	var pubCopy []byte
	if len(pubKeyEd25519) > 0 {
		pubCopy = make([]byte, len(pubKeyEd25519))
		copy(pubCopy, pubKeyEd25519)
	}

	rec := protocol.AuthTokenRecord{
		TokenID:       "tok_" + hex.EncodeToString(idBytes),
		TokenPrefix:   tokenPrefix,
		TokenHash:     hash[:],
		Role:          role,
		SubjectID:     subjectID,
		Scopes:        scopesCopy,
		PubKeyEd25519: pubCopy,
		SingleUse:     singleUse,
		ExpiresAt:     expiresAt,
		CreatedAt:     now,
	}

	if err := s.store.CreateToken(ctx, rec); err != nil {
		return "", protocol.AuthTokenRecord{}, err
	}
	return rawToken, rec, nil
}

// GeneratePairingPIN generates a cryptographically uniform 6-digit numeric pairing PIN ("000000".."999999").
func GeneratePairingPIN() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("generate pairing PIN: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// CreatePairingPIN mints a short-lived single-use rf_join_ token and binds a 6-digit
// pairing PIN to it for ergonomic LAN onboarding (`rayflock worker join --pin 123456`).
func (s *Service) CreatePairingPIN(
	ctx context.Context,
	subjectID string,
	ttl time.Duration,
) (pin string, joinToken string, rec protocol.AuthTokenRecord, err error) {
	if ttl <= 0 {
		ttl = defaultPINTL
	}
	if strings.TrimSpace(subjectID) == "" {
		subjectID = "worker-pairing"
	}

	joinToken, rec, err = s.MintToken(ctx, protocol.RoleJoin, subjectID, []string{"nodes:join"}, ttl, true)
	if err != nil {
		return "", "", protocol.AuthTokenRecord{}, err
	}

	pin, err = GeneratePairingPIN()
	if err != nil {
		_ = s.store.RevokeToken(ctx, rec.TokenID)
		return "", "", protocol.AuthTokenRecord{}, err
	}

	exp := s.now().Add(ttl)
	if rec.ExpiresAt != nil {
		exp = *rec.ExpiresAt
	}

	s.pinMu.Lock()
	s.pruneExpiredPINsLocked(s.now())
	s.pins[rec.TokenID] = pinEntry{
		pinHash:   sha256.Sum256([]byte(pin)),
		joinToken: joinToken,
		tokenID:   rec.TokenID,
		expiresAt: exp,
	}
	s.pinMu.Unlock()

	return pin, joinToken, rec, nil
}

// ResolvePairingPIN validates and atomically consumes a 6-digit pairing PIN,
// returning its bound single-use rf_join_ token.
func (s *Service) ResolvePairingPIN(ctx context.Context, pin string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	pin = strings.TrimSpace(pin)
	if len(pin) != 6 {
		return "", protocol.ErrUnauthorized
	}
	for i := 0; i < 6; i++ {
		if pin[i] < '0' || pin[i] > '9' {
			return "", protocol.ErrUnauthorized
		}
	}

	wantHash := sha256.Sum256([]byte(pin))
	now := s.now()

	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	s.pruneExpiredPINsLocked(now)

	var matchedKey string
	var matchedToken string
	for k, entry := range s.pins {
		if subtle.ConstantTimeCompare(entry.pinHash[:], wantHash[:]) == 1 {
			if now.Before(entry.expiresAt) {
				matchedKey = k
				matchedToken = entry.joinToken
			}
		}
	}
	if matchedKey == "" {
		return "", protocol.ErrUnauthorized
	}
	delete(s.pins, matchedKey)
	return matchedToken, nil
}

// ExchangePairingPIN consumes a 6-digit pairing PIN and atomically exchanges its
// underlying join token for a long-lived worker bearer credential.
func (s *Service) ExchangePairingPIN(
	ctx context.Context,
	pin string,
	workerID string,
	pubKeyEd25519 []byte,
) (string, error) {
	joinToken, err := s.ResolvePairingPIN(ctx, pin)
	if err != nil {
		return "", err
	}
	return s.ExchangeJoinToken(ctx, joinToken, workerID, pubKeyEd25519)
}

func (s *Service) pruneExpiredPINsLocked(now time.Time) {
	for k, e := range s.pins {
		if !now.Before(e.expiresAt) {
			delete(s.pins, k)
		}
	}
}

// VerifyBearer validates an opaque bearer token against the Store using constant-time
// SHA-256 comparison, enforces revocation/expiration/single-use rules, and checks requiredScope.
func (s *Service) VerifyBearer(ctx context.Context, rawToken string, requiredScope string) (protocol.Principal, error) {
	prefix, expectedRole, err := ExtractTokenPrefix(rawToken)
	if err != nil {
		return protocol.Principal{}, protocol.ErrUnauthorized
	}

	rec, err := s.lookupVerifiedToken(ctx, rawToken, prefix)
	if err != nil {
		return protocol.Principal{}, err
	}
	if rec.Role != expectedRole {
		return protocol.Principal{}, protocol.ErrUnauthorized
	}

	now := s.now()
	if rec.RevokedAt != nil {
		return protocol.Principal{}, protocol.ErrUnauthorized
	}
	if rec.ExpiresAt != nil && !now.Before(*rec.ExpiresAt) {
		return protocol.Principal{}, protocol.ErrUnauthorized
	}
	if rec.SingleUse && rec.UsedAt != nil {
		return protocol.Principal{}, protocol.ErrUnauthorized
	}

	if requiredScope != "" && !hasScope(rec.Scopes, requiredScope) {
		return protocol.Principal{}, fmt.Errorf("%w: missing scope %q", protocol.ErrForbidden, requiredScope)
	}

	scopesCopy := make([]string, len(rec.Scopes))
	copy(scopesCopy, rec.Scopes)
	return protocol.Principal{
		TokenID:   rec.TokenID,
		Role:      rec.Role,
		SubjectID: rec.SubjectID,
		Scopes:    scopesCopy,
		ExpiresAt: rec.ExpiresAt,
	}, nil
}

// ExchangeJoinToken atomically validates and consumes a single-use rf_join_ token
// and mints a long-lived rf_wrk_ bearer token bound to workerID and pubKeyEd25519.
func (s *Service) ExchangeJoinToken(
	ctx context.Context,
	joinToken string,
	workerID string,
	pubKeyEd25519 []byte,
) (string, error) {
	if strings.TrimSpace(workerID) == "" {
		return "", fmt.Errorf("%w: worker_id is required", protocol.ErrInvalidRequest)
	}
	if len(pubKeyEd25519) > 0 && len(pubKeyEd25519) != ed25519.PublicKeySize {
		return "", fmt.Errorf("%w: invalid Ed25519 public key length", protocol.ErrInvalidRequest)
	}

	prefix, role, err := ExtractTokenPrefix(joinToken)
	if err != nil || role != protocol.RoleJoin {
		return "", protocol.ErrUnauthorized
	}

	rec, err := s.lookupVerifiedToken(ctx, joinToken, prefix)
	if err != nil {
		return "", err
	}
	now := s.now()
	if rec.Role != protocol.RoleJoin || rec.RevokedAt != nil {
		return "", protocol.ErrUnauthorized
	}
	if rec.ExpiresAt != nil && !now.Before(*rec.ExpiresAt) {
		return "", protocol.ErrUnauthorized
	}
	if rec.UsedAt != nil {
		return "", protocol.ErrUnauthorized
	}

	// Atomically consume single-use join token via BEGIN IMMEDIATE conditional UPDATE.
	if err := s.store.MarkTokenUsed(ctx, rec.TokenID, now); err != nil {
		if errors.Is(err, protocol.ErrConflict) || errors.Is(err, protocol.ErrNotFound) {
			return "", protocol.ErrUnauthorized
		}
		return "", err
	}

	// Remove any lingering PIN pointing to this tokenID.
	s.pinMu.Lock()
	delete(s.pins, rec.TokenID)
	s.pinMu.Unlock()

	workerToken, _, err := s.MintTokenWithPubKey(
		ctx,
		protocol.RoleWorker,
		workerID,
		defaultWorkerScopes,
		0,
		false,
		ed25519.PublicKey(pubKeyEd25519),
	)
	if err != nil {
		return "", fmt.Errorf("mint worker token: %w", err)
	}
	return workerToken, nil
}

// GenerateEd25519Keypair creates a new Ed25519 signing keypair for admin autoexec grants or worker identity.
func GenerateEd25519Keypair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

func autoexecGrantPayload(manifestHash string) []byte {
	return []byte(AutoexecGrantDomain + strings.ToLower(strings.TrimSpace(manifestHash)))
}

// SignAutoexecGrant produces a domain-separated Ed25519 signature authorizing
// Blender script auto-execution for the exact manifestHash.
func SignAutoexecGrant(privKey ed25519.PrivateKey, manifestHash string) []byte {
	return ed25519.Sign(privKey, autoexecGrantPayload(manifestHash))
}

// VerifyAutoexecGrant verifies grantSig over manifestHash using an active (non-revoked,
// unexpired) admin signer's registered Ed25519 public key in the Store.
func (s *Service) VerifyAutoexecGrant(ctx context.Context, manifestHash string, grantSig []byte, signerID string) error {
	if strings.TrimSpace(manifestHash) == "" || strings.TrimSpace(signerID) == "" {
		return fmt.Errorf("%w: manifestHash and signerID are required", protocol.ErrForbidden)
	}
	if len(grantSig) != ed25519.SignatureSize {
		return fmt.Errorf("%w: invalid autoexec Ed25519 signature size", protocol.ErrForbidden)
	}

	tokens, err := s.store.ListTokens(ctx)
	if err != nil {
		return err
	}

	now := s.now()
	payload := autoexecGrantPayload(manifestHash)
	for _, t := range tokens {
		if t.Role != protocol.RoleAdmin {
			continue
		}
		if t.SubjectID != signerID && t.TokenID != signerID {
			continue
		}
		if t.RevokedAt != nil {
			continue
		}
		if t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) {
			continue
		}
		if len(t.PubKeyEd25519) != ed25519.PublicKeySize {
			continue
		}
		if ed25519.Verify(ed25519.PublicKey(t.PubKeyEd25519), payload, grantSig) {
			return nil
		}
	}
	return fmt.Errorf("%w: invalid or unauthorized autoexec grant for signer %q", protocol.ErrForbidden, signerID)
}

func (s *Service) lookupVerifiedToken(ctx context.Context, rawToken, prefix string) (protocol.AuthTokenRecord, error) {
	candidates, err := s.store.LookupTokenByPrefix(ctx, prefix)
	if err != nil {
		return protocol.AuthTokenRecord{}, err
	}
	wantHash := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))

	var matched protocol.AuthTokenRecord
	found := false
	for _, cand := range candidates {
		if len(cand.TokenHash) == sha256.Size &&
			subtle.ConstantTimeCompare(cand.TokenHash, wantHash[:]) == 1 {
			matched = cand
			found = true
		}
	}
	if !found {
		return protocol.AuthTokenRecord{}, protocol.ErrUnauthorized
	}
	return matched, nil
}

func hasScope(scopes []string, required string) bool {
	for _, sc := range scopes {
		if sc == "*" || sc == required {
			return true
		}
		if strings.HasSuffix(sc, ":*") {
			prefix := strings.TrimSuffix(sc, "*")
			if strings.HasPrefix(required, prefix) {
				return true
			}
		}
	}
	return false
}
