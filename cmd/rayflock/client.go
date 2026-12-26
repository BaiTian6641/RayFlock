// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/discovery"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type clientConnOpts struct {
	ManagerURL   string
	Token        string
	CACertPath   string
	TLSFP        string
	InsecureTLS  bool
	InsecureHTTP bool
}

func (o *clientConnOpts) resolveToken() string {
	if strings.TrimSpace(o.Token) != "" {
		return strings.TrimSpace(o.Token)
	}
	return strings.TrimSpace(os.Getenv("RAYFLOCK_TOKEN"))
}

func (o *clientConnOpts) resolveManagerURL(ctx context.Context) (string, string, error) {
	raw := strings.TrimSpace(o.ManagerURL)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("RAYFLOCK_MANAGER"))
	}
	if raw != "" {
		return normalizeManagerURL(raw, o.InsecureHTTP), o.TLSFP, nil
	}

	resolver := &discovery.PeerResolver{
		Discoverer:  discovery.NewMDNSDiscoverer(true),
		DefaultPort: protocol.DefaultManagerPort,
		MDNSTimeout: 2 * time.Second,
	}
	peer, err := resolver.ResolvePrimary(ctx)
	if err != nil {
		return "", "", fmt.Errorf("no --manager specified and mDNS discovery found no RayFlock Manager: %w", err)
	}
	scheme := "https"
	if o.InsecureHTTP {
		scheme = "http"
	}
	tlsFP := o.TLSFP
	if tlsFP == "" {
		tlsFP = peer.TLSFingerprint
	}
	return fmt.Sprintf("%s://%s", scheme, peer.Address), tlsFP, nil
}

func normalizeManagerURL(raw string, insecureHTTP bool) string {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		scheme := "https"
		if insecureHTTP {
			scheme = "http"
		}
		s = scheme + "://" + s
	}
	return strings.TrimRight(s, "/")
}

// normalizeFingerprint normalizes SHA-256 TLS fingerprints (accepting "sha256:...", "AA:BB:...", or raw hex).
func normalizeFingerprint(fp string) string {
	s := strings.TrimSpace(strings.ToLower(fp))
	s = strings.TrimPrefix(s, "sha256:")
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

// buildHTTPClient builds an HTTP/2-capable client supporting custom CA certs,
// TOFU SHA-256 certificate fingerprint pinning, and optional insecure TLS for dev labs.
func buildHTTPClient(caCertPath, tlsFP string, insecureTLS bool, timeout time.Duration) (*http.Client, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if caCertPath != "" {
		pemBytes, err := os.ReadFile(caCertPath)
		if err != nil {
			return nil, fmt.Errorf("read CA cert %q: %w", caCertPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse CA cert PEM %q failed", caCertPath)
		}
		tlsCfg.RootCAs = pool
	}

	wantFP := normalizeFingerprint(tlsFP)
	if wantFP != "" {
		if len(wantFP) != 64 {
			return nil, fmt.Errorf("invalid TLS SHA-256 fingerprint %q (expected 64 hex chars)", tlsFP)
		}
		// TOFU pinning verifies leaf certificate DER SHA-256 directly even for self-signed Manager certs.
		if caCertPath == "" {
			tlsCfg.InsecureSkipVerify = true
		}
		tlsCfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("server presented no TLS certificate")
			}
			sum := sha256.Sum256(rawCerts[0])
			gotFP := hex.EncodeToString(sum[:])
			if subtle.ConstantTimeCompare([]byte(gotFP), []byte(wantFP)) != 1 {
				return fmt.Errorf("TLS TOFU fingerprint mismatch: got sha256:%s, want sha256:%s", gotFP, wantFP)
			}
			return nil
		}
	} else if insecureTLS {
		tlsCfg.InsecureSkipVerify = true
	}

	transport := &http.Transport{
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        32,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, nil
}

func doJSONRequest(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	token string,
	method string,
	endpoint string,
	reqBody any,
	respOut any,
) (int, []byte, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}

	u := strings.TrimRight(baseURL, "/") + endpoint
	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr protocol.APIError
		if json.Unmarshal(rawResp, &apiErr) == nil && apiErr.Code != "" {
			return resp.StatusCode, rawResp, fmt.Errorf("HTTP %d (%s): %s", resp.StatusCode, apiErr.Code, apiErr.Message)
		}
		return resp.StatusCode, rawResp, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return resp.StatusCode, rawResp, fmt.Errorf("decode response from %s: %w", endpoint, err)
		}
	}
	return resp.StatusCode, rawResp, nil
}

func buildManagerWSURL(baseURL, wsPath string) (string, error) {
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
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + wsPath
	return u.String(), nil
}

func writeJSONOut(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
