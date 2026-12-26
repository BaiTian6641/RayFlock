// SPDX-License-Identifier: Apache-2.0
package auth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func newTestAuth(t *testing.T) (*auth.Service, *store.SQLiteStore, *testutil.FakeClock) {
	t.Helper()
	clk := testutil.NewFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	st, err := store.Open(filepath.Join(t.TempDir(), "auth.db"), store.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := auth.NewService(st, auth.WithClock(clk.Now))
	return svc, st, clk
}

func TestMintAndVerifyBearerLifecycle(t *testing.T) {
	svc, st, clk := newTestAuth(t)
	ctx := context.Background()

	cases := []struct {
		role   protocol.Role
		prefix string
		scopes []string
	}{
		{protocol.RoleAdmin, protocol.TokenPrefixAdmin, []string{"*"}},
		{protocol.RoleWorker, protocol.TokenPrefixWorker, []string{"worker:connect", "tasks:*"}},
		{protocol.RoleClient, protocol.TokenPrefixClient, []string{"jobs:read", "jobs:write"}},
		{protocol.RoleJoin, protocol.TokenPrefixJoin, []string{"nodes:join"}},
	}

	for _, tc := range cases {
		raw, rec, err := svc.MintToken(ctx, tc.role, "subj-"+string(tc.role), tc.scopes, time.Hour, tc.role == protocol.RoleJoin)
		if err != nil {
			t.Fatalf("MintToken(%s): %v", tc.role, err)
		}
		if !strings.HasPrefix(raw, tc.prefix) {
			t.Fatalf("role %s token %q missing prefix %q", tc.role, raw, tc.prefix)
		}
		if !strings.HasPrefix(raw, rec.TokenPrefix) || len(rec.TokenPrefix) >= len(raw) {
			t.Fatalf("stored prefix %q invalid relative to raw token length %d", rec.TokenPrefix, len(raw))
		}
		wantHash := sha256.Sum256([]byte(raw))
		if !bytes.Equal(rec.TokenHash, wantHash[:]) {
			t.Fatalf("stored hash does not match sha256(rawToken)")
		}
		// Ensure plaintext raw token is NEVER stored in DB prefix.
		stored, err := st.LookupTokenByPrefix(ctx, rec.TokenPrefix)
		if err != nil || len(stored) != 1 || stored[0].TokenPrefix == raw {
			t.Fatalf("unexpected stored record: %+v err=%v", stored, err)
		}
	}

	// Verify scopes, expiry, and revocation.
	cliRaw, cliRec, err := svc.MintToken(ctx, protocol.RoleClient, "artist-1", []string{"jobs:read", "sessions:*"}, 10*time.Minute, false)
	if err != nil {
		t.Fatalf("MintToken client: %v", err)
	}

	p, err := svc.VerifyBearer(ctx, cliRaw, "jobs:read")
	if err != nil || p.SubjectID != "artist-1" || p.Role != protocol.RoleClient {
		t.Fatalf("VerifyBearer valid: %+v err=%v", p, err)
	}
	if _, err := svc.VerifyBearer(ctx, cliRaw, "sessions:create"); err != nil {
		t.Fatalf("wildcard namespace scope sessions:* should authorize sessions:create: %v", err)
	}
	if _, err := svc.VerifyBearer(ctx, cliRaw, "tokens:mint"); !errors.Is(err, protocol.ErrForbidden) {
		t.Fatalf("missing scope expected ErrForbidden, got %v", err)
	}
	if _, err := svc.VerifyBearer(ctx, cliRaw+"tampered", "jobs:read"); !errors.Is(err, protocol.ErrUnauthorized) {
		t.Fatalf("tampered token expected ErrUnauthorized, got %v", err)
	}

	// Expiry check.
	clk.Advance(11 * time.Minute)
	if _, err := svc.VerifyBearer(ctx, cliRaw, "jobs:read"); !errors.Is(err, protocol.ErrUnauthorized) {
		t.Fatalf("expired token expected ErrUnauthorized, got %v", err)
	}

	// Revocation check on non-expiring admin token.
	admRaw, admRec, err := svc.MintToken(ctx, protocol.RoleAdmin, "root", []string{"*"}, 0, false)
	if err != nil {
		t.Fatalf("MintToken admin: %v", err)
	}
	if _, err := svc.VerifyBearer(ctx, admRaw, "anything:goes"); err != nil {
		t.Fatalf("admin wildcard failed: %v", err)
	}
	if err := st.RevokeToken(ctx, admRec.TokenID); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if _, err := svc.VerifyBearer(ctx, admRaw, "anything:goes"); !errors.Is(err, protocol.ErrUnauthorized) {
		t.Fatalf("revoked token expected ErrUnauthorized, got %v", err)
	}
	_ = cliRec
}

func TestPairingPINAndConcurrentJoinExchange(t *testing.T) {
	svc, _, clk := newTestAuth(t)
	ctx := context.Background()

	// PIN format check.
	for i := 0; i < 20; i++ {
		pin, err := auth.GeneratePairingPIN()
		if err != nil || len(pin) != 6 {
			t.Fatalf("GeneratePairingPIN: %q err=%v", pin, err)
		}
		for _, ch := range pin {
			if ch < '0' || ch > '9' {
				t.Fatalf("non-digit in PIN %q", pin)
			}
		}
	}

	// CreatePairingPIN + ExchangePairingPIN works once and rejects replay.
	pin, _, _, err := svc.CreatePairingPIN(ctx, "lan-worker", 5*time.Minute)
	if err != nil {
		t.Fatalf("CreatePairingPIN: %v", err)
	}
	wPub, _, err := auth.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair: %v", err)
	}
	wrkToken, err := svc.ExchangePairingPIN(ctx, pin, "worker-rtx4000", wPub)
	if err != nil || !strings.HasPrefix(wrkToken, protocol.TokenPrefixWorker) {
		t.Fatalf("ExchangePairingPIN: token=%q err=%v", wrkToken, err)
	}
	if _, err := svc.ExchangePairingPIN(ctx, pin, "worker-replay", wPub); !errors.Is(err, protocol.ErrUnauthorized) {
		t.Fatalf("replayed PIN expected ErrUnauthorized, got %v", err)
	}
	p, err := svc.VerifyBearer(ctx, wrkToken, "tasks:execute")
	if err != nil || p.SubjectID != "worker-rtx4000" || p.Role != protocol.RoleWorker {
		t.Fatalf("VerifyBearer on exchanged worker token: %+v err=%v", p, err)
	}

	// Expired PIN rejected.
	expPin, _, _, err := svc.CreatePairingPIN(ctx, "exp", time.Minute)
	if err != nil {
		t.Fatalf("CreatePairingPIN exp: %v", err)
	}
	clk.Advance(2 * time.Minute)
	if _, err := svc.ResolvePairingPIN(ctx, expPin); !errors.Is(err, protocol.ErrUnauthorized) {
		t.Fatalf("expired PIN expected ErrUnauthorized, got %v", err)
	}

	// 16 goroutines racing to exchange the SAME single-use join token -> EXACTLY 1 succeeds!
	joinRaw, _, err := svc.MintToken(ctx, protocol.RoleJoin, "race-join", []string{"nodes:join"}, time.Hour, true)
	if err != nil {
		t.Fatalf("MintToken join: %v", err)
	}

	const racers = 16
	var (
		wg        sync.WaitGroup
		startGate = make(chan struct{})
		wins      atomic.Int32
		unauths   atomic.Int32
	)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			tok, err := svc.ExchangeJoinToken(ctx, joinRaw, "worker-race", wPub)
			if err == nil && strings.HasPrefix(tok, protocol.TokenPrefixWorker) {
				wins.Add(1)
				return
			}
			if errors.Is(err, protocol.ErrUnauthorized) {
				unauths.Add(1)
			}
		}(i)
	}
	close(startGate)
	wg.Wait()

	if wins.Load() != 1 || unauths.Load() != racers-1 {
		t.Fatalf("expected exactly 1 win and %d unauthorized, got wins=%d unauths=%d", racers-1, wins.Load(), unauths.Load())
	}
}

func TestAutoexecEd25519GrantVerification(t *testing.T) {
	svc, st, clk := newTestAuth(t)
	ctx := context.Background()

	adminPub, adminPriv, err := auth.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair: %v", err)
	}
	_, otherPriv, _ := auth.GenerateEd25519Keypair()

	_, adminRec, err := svc.MintTokenWithPubKey(ctx, protocol.RoleAdmin, "admin-alice", []string{"*"}, time.Hour, false, adminPub)
	if err != nil {
		t.Fatalf("MintTokenWithPubKey admin: %v", err)
	}
	// Non-admin client with a key MUST NOT be authorized to sign autoexec grants.
	cliPub, cliPriv, _ := auth.GenerateEd25519Keypair()
	_, _, err = svc.MintTokenWithPubKey(ctx, protocol.RoleClient, "client-bob", []string{"*"}, time.Hour, false, cliPub)
	if err != nil {
		t.Fatalf("MintTokenWithPubKey client: %v", err)
	}

	manifestHash := testutil.SHA256Hex([]byte("hero-scene-manifest"))
	sig := auth.SignAutoexecGrant(adminPriv, manifestHash)

	// Valid by subjectID and by tokenID.
	if err := svc.VerifyAutoexecGrant(ctx, manifestHash, sig, "admin-alice"); err != nil {
		t.Fatalf("VerifyAutoexecGrant(subjectID) failed: %v", err)
	}
	if err := svc.VerifyAutoexecGrant(ctx, manifestHash, sig, adminRec.TokenID); err != nil {
		t.Fatalf("VerifyAutoexecGrant(tokenID) failed: %v", err)
	}

	// Wrong manifest hash must fail.
	otherManifest := testutil.SHA256Hex([]byte("different-manifest"))
	if err := svc.VerifyAutoexecGrant(ctx, otherManifest, sig, "admin-alice"); !errors.Is(err, protocol.ErrForbidden) {
		t.Fatalf("wrong manifest expected ErrForbidden, got %v", err)
	}

	// Wrong private key must fail.
	badSig := auth.SignAutoexecGrant(otherPriv, manifestHash)
	if err := svc.VerifyAutoexecGrant(ctx, manifestHash, badSig, "admin-alice"); !errors.Is(err, protocol.ErrForbidden) {
		t.Fatalf("wrong key expected ErrForbidden, got %v", err)
	}

	// Non-admin signer must fail even with a valid Ed25519 signature.
	cliSig := auth.SignAutoexecGrant(cliPriv, manifestHash)
	if err := svc.VerifyAutoexecGrant(ctx, manifestHash, cliSig, "client-bob"); !errors.Is(err, protocol.ErrForbidden) {
		t.Fatalf("non-admin signer expected ErrForbidden, got %v", err)
	}

	// Revoked admin token invalidates grant immediately.
	if err := st.RevokeToken(ctx, adminRec.TokenID); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if err := svc.VerifyAutoexecGrant(ctx, manifestHash, sig, "admin-alice"); !errors.Is(err, protocol.ErrForbidden) {
		t.Fatalf("revoked admin expected ErrForbidden, got %v", err)
	}

	// Expired admin token invalidates grant.
	_, _, err = svc.MintTokenWithPubKey(ctx, protocol.RoleAdmin, "admin-temp", []string{"*"}, time.Minute, false, adminPub)
	if err != nil {
		t.Fatalf("MintTokenWithPubKey temp: %v", err)
	}
	clk.Advance(2 * time.Minute)
	if err := svc.VerifyAutoexecGrant(ctx, manifestHash, sig, "admin-temp"); !errors.Is(err, protocol.ErrForbidden) {
		t.Fatalf("expired admin expected ErrForbidden, got %v", err)
	}
}
