// SPDX-License-Identifier: Apache-2.0
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func newTokenCmd() *cobra.Command {
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Manage RayFlock bearer tokens, pairing PINs, and Ed25519 autoexec grants",
	}

	tokenCmd.AddCommand(
		newTokenCreateCmd(),
		newTokenListCmd(),
		newTokenRevokeCmd(),
		newTokenPINCmd(),
		newTokenKeygenCmd(),
		newTokenSignAutoexecCmd(),
	)
	return tokenCmd
}

func addConnFlags(cmd *cobra.Command, conn *clientConnOpts) {
	addManagerFlags(cmd, conn)
	cmd.Flags().StringVar(&conn.Token, "token", "", "Bearer auth token (env: RAYFLOCK_TOKEN)")
}

func addManagerFlags(cmd *cobra.Command, conn *clientConnOpts) {
	cmd.Flags().StringVar(&conn.ManagerURL, "manager", "", "Manager base URL or host:port (env: RAYFLOCK_MANAGER, otherwise mDNS)")
	cmd.Flags().StringVar(&conn.CACertPath, "ca-cert", "", "Path to custom TLS CA certificate PEM")
	cmd.Flags().StringVar(&conn.TLSFP, "tls-fp", "", "Expected Manager TLS leaf certificate SHA-256 fingerprint (TOFU)")
	cmd.Flags().BoolVar(&conn.InsecureTLS, "insecure-tls", false, "Skip CA validation for testing (TOFU pins still enforced)")
	cmd.Flags().BoolVar(&conn.InsecureHTTP, "insecure-http", false, "Use plain HTTP when scheme is omitted")
}

func newTokenCreateCmd() *cobra.Command {
	var conn clientConnOpts
	var role string
	var subject string
	var scopes []string
	var ttlStr string
	var singleUse bool
	var pubKeyB64 string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Mint a new admin, client, worker, or join bearer token on Manager",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := conn.httpClient(baseURL, tlsFP, 30*time.Second)
			if err != nil {
				return err
			}

			var ttlSeconds int64
			if ttlStr != "" {
				d, err := time.ParseDuration(ttlStr)
				if err != nil {
					return fmt.Errorf("invalid --ttl %q: %w", ttlStr, err)
				}
				ttlSeconds = int64(d.Seconds())
			}

			payload := map[string]any{
				"role":       role,
				"subject_id": subject,
				"scopes":     scopes,
				"single_use": singleUse,
			}
			if ttlSeconds > 0 {
				payload["ttl_seconds"] = ttlSeconds
			}
			if pubKeyB64 != "" {
				payload["pubkey_ed25519"] = pubKeyB64
			}

			var resp struct {
				Token       string                   `json:"token"`
				Record      protocol.AuthTokenRecord `json:"record"`
				PIN         string                   `json:"pin,omitempty"`
				PairingCode string                   `json:"pairing_code,omitempty"`
			}
			if _, _, err := doJSONRequest(ctx, hc, baseURL, conn.resolveToken(), http.MethodPost, "/api/v1/tokens", payload, &resp); err != nil {
				return err
			}
			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), resp)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Token created:\n")
			if tok := resp.Token; tok != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Token:   %s\n", tok)
			}
			if id := resp.Record.TokenID; id != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  ID:      %s\n", id)
			}
			if r := resp.Record.Role; r != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Role:    %s\n", r)
			}
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&role, "role", "client", "Token role: admin, client, join, or worker")
	cmd.Flags().StringVar(&subject, "subject", "cli-user", "Subject identifier for audit logs")
	cmd.Flags().StringSliceVar(&scopes, "scopes", nil, "Comma-separated token scopes")
	cmd.Flags().StringVar(&ttlStr, "ttl", "", "Optional token lifetime duration (e.g. 24h, 10m)")
	cmd.Flags().BoolVar(&singleUse, "single-use", false, "Mark token as single-use")
	cmd.Flags().StringVar(&pubKeyB64, "pubkey", "", "Optional base64-encoded Ed25519 public key")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON response")
	return cmd
}

func newTokenListCmd() *cobra.Command {
	var conn clientConnOpts
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List registered tokens on Manager (redacted)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := conn.httpClient(baseURL, tlsFP, 30*time.Second)
			if err != nil {
				return err
			}

			_, raw, err := doJSONRequest(ctx, hc, baseURL, conn.resolveToken(), http.MethodGet, "/api/v1/tokens", nil, nil)
			if err != nil {
				return err
			}
			if asJSON {
				var anyJSON any
				if err := json.Unmarshal(raw, &anyJSON); err == nil {
					return writeJSONOut(cmd.OutOrStdout(), anyJSON)
				}
				_, _ = cmd.OutOrStdout().Write(raw)
				return nil
			}

			var list []protocol.AuthTokenRecord
			if err := json.Unmarshal(raw, &list); err != nil {
				var env struct {
					Tokens []protocol.AuthTokenRecord `json:"tokens"`
				}
				if err2 := json.Unmarshal(raw, &env); err2 != nil {
					return err
				}
				list = env.Tokens
			}
			if len(list) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No tokens found.")
				return nil
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-28s %-10s %-18s %-20s %s\n", "TOKEN_ID", "ROLE", "PREFIX", "SUBJECT", "REVOKED")
			for _, rec := range list {
				revoked := "no"
				if rec.RevokedAt != nil {
					revoked = rec.RevokedAt.Format(time.RFC3339)
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-28s %-10s %-18s %-20s %s\n", rec.TokenID, rec.Role, rec.TokenPrefix, rec.SubjectID, revoked)
			}
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON response")
	return cmd
}

func newTokenRevokeCmd() *cobra.Command {
	var conn clientConnOpts

	cmd := &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke a token by ID on Manager",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := conn.httpClient(baseURL, tlsFP, 30*time.Second)
			if err != nil {
				return err
			}
			tokenID := strings.TrimSpace(args[0])
			if _, _, err := doJSONRequest(ctx, hc, baseURL, conn.resolveToken(), http.MethodDelete, "/api/v1/tokens/"+url.PathEscape(tokenID), nil, nil); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Revoked token %s\n", tokenID)
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	return cmd
}

func newTokenPINCmd() *cobra.Command {
	var conn clientConnOpts
	var subject string
	var ttlStr string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "pin",
		Short: "Request a short-lived 6-digit worker pairing PIN from Manager",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := conn.httpClient(baseURL, tlsFP, 30*time.Second)
			if err != nil {
				return err
			}
			d, err := time.ParseDuration(ttlStr)
			if err != nil || d <= 0 {
				return fmt.Errorf("invalid --ttl %q", ttlStr)
			}

			payload := map[string]any{
				"role":        "join",
				"subject_id":  subject,
				"single_use":  true,
				"with_pin":    true,
				"ttl_seconds": int64(d.Seconds()),
			}
			var resp map[string]any
			if _, _, err := doJSONRequest(ctx, hc, baseURL, conn.resolveToken(), http.MethodPost, "/api/v1/tokens", payload, &resp); err != nil {
				return err
			}
			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), resp)
			}
			if pin, ok := resp["pin"].(string); ok && pin != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Pairing PIN:  %s (valid %s)\n", pin, d)
			}
			if jt, ok := resp["token"].(string); ok && jt != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Join Token:   %s\n", jt)
			}
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&subject, "subject", "worker-pairing", "Subject label for the pairing PIN")
	cmd.Flags().StringVar(&ttlStr, "ttl", "10m", "PIN validity duration")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON response")
	return cmd
}

func newTokenKeygenCmd() *cobra.Command {
	var privOut string
	var pubOut string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate an Ed25519 keypair for Admin autoexec grant signing",
		RunE: func(cmd *cobra.Command, _ []string) error {
			pub, priv, err := auth.GenerateEd25519Keypair()
			if err != nil {
				return err
			}
			privHex := hex.EncodeToString(priv)
			pubHex := hex.EncodeToString(pub)
			pubB64 := base64.StdEncoding.EncodeToString(pub)
			privB64 := base64.StdEncoding.EncodeToString(priv)

			if privOut != "" {
				if err := os.MkdirAll(filepath.Dir(privOut), 0o700); err != nil {
					return err
				}
				if err := os.WriteFile(privOut, []byte(privHex+"\n"), 0o600); err != nil {
					return err
				}
				if runtime.GOOS != "windows" {
					_ = os.Chmod(privOut, 0o600)
				}
			}
			if pubOut != "" {
				if err := os.MkdirAll(filepath.Dir(pubOut), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(pubOut, []byte(pubB64+"\n"), 0o644); err != nil {
					return err
				}
			}

			out := map[string]string{
				"public_key_base64":  pubB64,
				"public_key_hex":     pubHex,
				"private_key_base64": privB64,
				"private_key_hex":    privHex,
			}
			if privOut != "" {
				out["private_key_file"] = privOut
			}
			if pubOut != "" {
				out["public_key_file"] = pubOut
			}
			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), out)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Ed25519 Public Key (base64): %s\n", pubB64)
			if privOut != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Private key written (0600):  %s\n", privOut)
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Ed25519 Private Key (hex):   %s\n", privHex)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&privOut, "priv-out", "", "Write Ed25519 private key (0600) to file")
	cmd.Flags().StringVar(&pubOut, "pub-out", "", "Write Ed25519 public key (base64) to file")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output keypair as JSON")
	return cmd
}

func newTokenSignAutoexecCmd() *cobra.Command {
	var manifestHash string
	var keyFile string
	var keyHex string
	var keyBase64 string
	var generateKey bool
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "sign-autoexec",
		Short: "Sign a manifest SHA-256 hash with an Admin Ed25519 key to authorize Blender --enable-autoexec",
		RunE: func(cmd *cobra.Command, _ []string) error {
			manifestHash = strings.ToLower(strings.TrimSpace(manifestHash))
			if !protocol.IsValidSHA256Hex(manifestHash) {
				return fmt.Errorf("invalid --manifest-hash %q: must be 64 lowercase hex chars", manifestHash)
			}

			privKey, err := loadOrGenerateEd25519PrivateKey(keyFile, keyHex, keyBase64, generateKey)
			if err != nil {
				return err
			}
			pubKey := privKey.Public().(ed25519.PublicKey)
			sig := auth.SignAutoexecGrant(privKey, manifestHash)

			res := map[string]string{
				"domain":            auth.AutoexecGrantDomain,
				"manifest_hash":     manifestHash,
				"signature_base64":  base64.StdEncoding.EncodeToString(sig),
				"signature_hex":     hex.EncodeToString(sig),
				"public_key_base64": base64.StdEncoding.EncodeToString(pubKey),
				"public_key_hex":    hex.EncodeToString(pubKey),
			}
			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), res)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Manifest Hash:    %s\n", manifestHash)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Grant Sig (b64):  %s\n", res["signature_base64"])
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Grant Sig (hex):  %s\n", res["signature_hex"])
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Public Key (b64): %s\n", res["public_key_base64"])
			return nil
		},
	}

	cmd.Flags().StringVar(&manifestHash, "manifest-hash", "", "64-char SHA-256 hex digest of the CAS asset manifest (required)")
	cmd.Flags().StringVar(&keyFile, "key", "", "Path to Admin Ed25519 private key file (hex, base64, or raw 32B seed / 64B key)")
	cmd.Flags().StringVar(&keyHex, "key-hex", "", "Admin Ed25519 private key in hex (64 or 128 hex chars)")
	cmd.Flags().StringVar(&keyBase64, "key-base64", "", "Admin Ed25519 private key in base64 (32B seed or 64B key)")
	cmd.Flags().BoolVar(&generateKey, "generate-key", false, "Generate an ephemeral Ed25519 keypair if no key is provided")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output grant signature as JSON")
	_ = cmd.MarkFlagRequired("manifest-hash")
	return cmd
}

func loadOrGenerateEd25519PrivateKey(keyFile, keyHex, keyBase64 string, generateKey bool) (ed25519.PrivateKey, error) {
	if keyFile != "" {
		raw, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("read private key %q: %w", keyFile, err)
		}
		if len(raw) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(raw), nil
		}
		if len(raw) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(raw), nil
		}
		s := strings.TrimSpace(string(raw))
		if b, err := hex.DecodeString(s); err == nil {
			return parseEd25519KeyBytes(b)
		}
		if b, err := base64.StdEncoding.DecodeString(s); err == nil {
			return parseEd25519KeyBytes(b)
		}
		return nil, fmt.Errorf("unsupported Ed25519 key format in %q", keyFile)
	}
	if keyHex != "" {
		b, err := hex.DecodeString(strings.TrimSpace(keyHex))
		if err != nil {
			return nil, fmt.Errorf("decode --key-hex: %w", err)
		}
		return parseEd25519KeyBytes(b)
	}
	if keyBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyBase64))
		if err != nil {
			return nil, fmt.Errorf("decode --key-base64: %w", err)
		}
		return parseEd25519KeyBytes(b)
	}
	if generateKey {
		_, priv, err := auth.GenerateEd25519Keypair()
		return priv, err
	}
	return nil, errors.New("must specify --key, --key-hex, --key-base64, or --generate-key")
}

func parseEd25519KeyBytes(b []byte) (ed25519.PrivateKey, error) {
	switch len(b) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(b), nil
	default:
		return nil, fmt.Errorf("invalid Ed25519 private key length %d (want 32B seed or 64B key)", len(b))
	}
}
