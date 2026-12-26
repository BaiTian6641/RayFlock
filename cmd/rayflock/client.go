// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/discovery"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type clientConnOpts struct {
	DataDir      string
	OnTrustError func(error)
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

// Serialize read/compare/write across processes, including simultaneous first
// connections. Closing the separate lock file releases the OS lock after rename.
func checkManagerPin(dir, address, advertised, actual string) error {
	if dir == "" {
		return errors.New("cannot locate RayFlock configuration directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, "known_managers.json")
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := lockFile(lock); err != nil {
		return err
	}
	known := make(map[string]string)
	data, err := readPrivateFile(path)
	if err == nil {
		if json.Unmarshal(data, &known) != nil || known == nil {
			return fmt.Errorf("invalid TOFU store %q", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if saved, ok := known[address]; ok {
		if actual != saved {
			return fmt.Errorf("TOFU fingerprint mismatch for %s: got %s, stored %s", address, actual, saved)
		}
	}
	if advertised != "" && actual != advertised {
		return fmt.Errorf("TOFU fingerprint mismatch for %s: got %s, expected %s", address, actual, advertised)
	}
	if known[address] == actual {
		return nil
	}
	known[address] = actual
	return writePrivateJSON(path, known)
}

func (o clientConnOpts) httpClient(baseURL, tlsFP string, timeout time.Duration) (*http.Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("expected HTTP or HTTPS Manager URL without embedded credentials")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if o.CACertPath != "" {
		pemBytes, err := os.ReadFile(o.CACertPath)
		if err != nil {
			return nil, fmt.Errorf("read CA cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse CA cert PEM %q failed", o.CACertPath)
		}
		tlsCfg.RootCAs = pool
	}
	if u.Scheme == "https" {
		want := normalizeFingerprint(tlsFP)
		if tlsFP != "" && !protocol.IsValidSHA256Hex(want) {
			return nil, errors.New("invalid TLS SHA-256 fingerprint (expected 64 hex chars)")
		}
		port := u.Port()
		if port == "" {
			port = "443"
		}
		addr := net.JoinHostPort(strings.ToLower(u.Hostname()), port)
		dir := o.DataDir
		if dir == "" {
			dir = configDir()
		}
		// Managers normally use self-signed certificates. VerifyConnection
		// runs before any HTTP headers are sent, including on WS reconnects.
		tlsCfg.InsecureSkipVerify = o.CACertPath == "" || o.InsecureTLS
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server presented no TLS certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			err := checkManagerPin(dir, addr, want, hex.EncodeToString(sum[:]))
			if err != nil && o.OnTrustError != nil {
				o.OnTrustError(err)
			}
			return err
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = tlsCfg
	transport.ForceAttemptHTTP2 = true
	transport.MaxIdleConns = 32
	transport.IdleConnTimeout = 60 * time.Second
	transport.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		// A redirect must never send a credential to a different authority
		// or downgrade a pinned HTTPS connection to plaintext.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// Share the pinned transport (including its dial and TLS handshake limits)
// and redirect policy. The request context bounds the lifetime of the body.
func transferClient(control *http.Client) *http.Client {
	stream := *control
	stream.Timeout = 0
	return &stream
}

// commitClient extends ResponseHeaderTimeout for server-side chunked CAS commit
// verification and zstd recompression of multi-GB blobs while preserving TLS pins.
func commitClient(control *http.Client) *http.Client {
	c := transferClient(control)
	if base, ok := c.Transport.(*http.Transport); ok {
		tr := base.Clone()
		if tr.ResponseHeaderTimeout < 10*time.Minute {
			tr.ResponseHeaderTimeout = 10 * time.Minute
		}
		c.Transport = tr
	}
	return c
}

// Companion accepts one client for both JSON calls and streaming requests.
// Keep the control client's total deadline off blob bodies, chunk commits, and WS upgrades.
type companionTransport struct {
	control *http.Client
	commit  http.RoundTripper
}

func (t companionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.Contains(req.URL.Path, "/cas/uploads/") {
		return t.commit.RoundTrip(req)
	}
	if req.Method == http.MethodPut || req.Header.Get("Upgrade") != "" || strings.Contains(req.URL.Path, "/cas/blobs/") {
		return t.control.Transport.RoundTrip(req)
	}
	return t.control.Do(req)
}

func companionClient(control *http.Client) *http.Client {
	stream := transferClient(control)
	stream.Transport = companionTransport{control: control, commit: commitClient(control).Transport}
	return stream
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
	defer func() { _ = resp.Body.Close() }()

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
