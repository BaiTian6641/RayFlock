// SPDX-License-Identifier: Apache-2.0
package wintray

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// MenuAction identifies a tray menu item triggered by the user.
type MenuAction uint16

const (
	ActionOpenMonitor MenuAction = 1001 + iota
	ActionOpenTray
	ActionCopyPIN
	ActionInstallBlender
	ActionToggleAutoStart
	ActionRestart
	ActionModeActive
	ActionModeIdleOnly
	ActionModeDrain
	ActionModePause
	ActionOpenPair
	ActionExit
)

// MenuItem describes one entry in the native Win32 popup tray menu.
type MenuItem struct {
	ID        MenuAction
	Label     string
	Enabled   bool
	Checked   bool
	Separator bool
}

// HealthSummary is parsed from Manager GET /api/v1/health.
type HealthSummary struct {
	Online       bool
	WorkersReady int
	WorkersTotal int
	TLSFP        string
}

// WorkerStateSummary is parsed from Worker Tray GET /tray/api/state.
type WorkerStateSummary struct {
	Online   bool
	WorkerID string
	Mode     string
}

// ReadCertFingerprintSHA256 reads a PEM certificate and returns its lowercase SHA-256 hex digest.
func ReadCertFingerprintSHA256(certPath string) string {
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:])
}

// PinnedHTTPClient creates an HTTP client that verifies the Manager leaf cert against expectedFP.
func PinnedHTTPClient(expectedFP string, timeout time.Duration) *http.Client {
	want := strings.ToLower(strings.TrimSpace(expectedFP))
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: true, // Verified strictly via VerifyPeerCertificate below.
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return errors.New("server presented no TLS certificate")
					}
					sum := sha256.Sum256(rawCerts[0])
					got := hex.EncodeToString(sum[:])
					if want != "" && got != want {
						return fmt.Errorf("TLS fingerprint mismatch: got %s, want %s", got, want)
					}
					return nil
				},
			},
		},
	}
}

// QueryManagerHealth fetches Manager health over pinned loopback TLS.
func QueryManagerHealth(ctx context.Context, certPath string) HealthSummary {
	fp := ReadCertFingerprintSHA256(certPath)
	if fp == "" {
		return HealthSummary{}
	}
	hc := PinnedHTTPClient(fp, 2*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1:8443/api/v1/health", nil)
	if err != nil {
		return HealthSummary{}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return HealthSummary{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return HealthSummary{}
	}
	var payload struct {
		WorkersReady int    `json:"workers_ready"`
		WorkersTotal int    `json:"workers_total"`
		TLSFP        string `json:"tls_fingerprint_sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return HealthSummary{}
	}
	return HealthSummary{
		Online:       true,
		WorkersReady: payload.WorkersReady,
		WorkersTotal: payload.WorkersTotal,
		TLSFP:        firstNonEmpty(payload.TLSFP, fp),
	}
}

// ReadTrayToken reads the per-user 0600 loopback tray API token from dataDir.
func ReadTrayToken(dataDir string) string {
	raw, err := os.ReadFile(filepath.Join(dataDir, "tray.token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// TrayDashboardURL builds the loopback Worker Tray Control UI URL with token when present.
func TrayDashboardURL(dataDir string) string {
	if tok := ReadTrayToken(dataDir); tok != "" {
		return "http://127.0.0.1:8445/?token=" + tok
	}
	return "http://127.0.0.1:8445"
}

// QueryWorkerTrayState fetches local Worker Tray state on 127.0.0.1:8445.
func QueryWorkerTrayState(ctx context.Context, token ...string) WorkerStateSummary {
	hc := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8445/tray/api/state", nil)
	if err != nil {
		return WorkerStateSummary{}
	}
	if len(token) > 0 && strings.TrimSpace(token[0]) != "" {
		req.Header.Set("X-RayFlock-Tray-Token", strings.TrimSpace(token[0]))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return WorkerStateSummary{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return WorkerStateSummary{}
	}
	var payload struct {
		WorkerID string `json:"worker_id"`
		Policy   struct {
			Mode string `json:"mode"`
		} `json:"policy"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return WorkerStateSummary{}
	}
	return WorkerStateSummary{
		Online:   true,
		WorkerID: payload.WorkerID,
		Mode:     payload.Policy.Mode,
	}
}

// SetWorkerTrayMode posts a policy mode update to the local Worker Tray server.
func SetWorkerTrayMode(ctx context.Context, mode string, token ...string) error {
	body, _ := json.Marshal(map[string]string{"mode": mode})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:8445/tray/api/policy", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if len(token) > 0 && strings.TrimSpace(token[0]) != "" {
		req.Header.Set("X-RayFlock-Tray-Token", strings.TrimSpace(token[0]))
	}
	hc := &http.Client{Timeout: 3 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("tray API HTTP %d", resp.StatusCode)
	}
	return nil
}

// DetectSiblingBinary locates rayflock.exe (or rayflock) next to the GUI executable or on PATH.
func DetectSiblingBinary(execPath string, names ...string) string {
	dir := filepath.Dir(execPath)
	for _, n := range names {
		cand := filepath.Join(dir, n)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	for _, n := range names {
		if found, err := exec.LookPath(n); err == nil {
			return found
		}
	}
	if len(names) > 0 {
		return filepath.Join(dir, names[0])
	}
	return ""
}

// DetectWindowsBlenderPaths finds installed Blender executables sorted newest-first.
func DetectWindowsBlenderPaths(programFilesRoots ...string) []string {
	var found []string
	for _, root := range programFilesRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(root, "Blender Foundation", "Blender *", "blender.exe"))
		for _, m := range matches {
			if info, err := os.Stat(m); err == nil && !info.IsDir() {
				found = append(found, m)
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(found)))
	return found
}

// ParsePairingPIN extracts the 6-digit pairing PIN from `rayflock token pin` stdout.
func ParsePairingPIN(stdout string) string {
	for _, line := range strings.Split(stdout, "\n") {
		if idx := strings.Index(line, "Pairing PIN:"); idx >= 0 {
			rest := strings.TrimSpace(line[idx+len("Pairing PIN:"):])
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return ""
}

// ExtractAdminTokenFromLog parses the bootstrap Admin Token printed by `rayflock up`.
func ExtractAdminTokenFromLog(logText string) string {
	for _, line := range strings.Split(logText, "\n") {
		if idx := strings.Index(line, "Admin Token:"); idx >= 0 {
			tok := strings.TrimSpace(line[idx+len("Admin Token:"):])
			if strings.HasPrefix(tok, "rf_adm_") {
				return tok
			}
		}
	}
	return ""
}

// PairRequest is submitted by the local Worker pairing wizard UI.
type PairRequest struct {
	ManagerURL string `json:"manager_url"`
	PIN        string `json:"pin"`
	TLSFP      string `json:"tls_fp"`
	WorkerID   string `json:"worker_id"`
}

// StartPairingWizardServer hosts a loopback-only pairing HTML page for Windows Worker onboarding.
func StartPairingWizardServer(defaultWorkerID string, onPair func(ctx context.Context, req PairRequest) error) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, pairingWizardHTML, defaultWorkerID)
	})
	mux.HandleFunc("POST /pair", func(w http.ResponseWriter, r *http.Request) {
		var req PairRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.ManagerURL) == "" || strings.TrimSpace(req.PIN) == "" {
			http.Error(w, "Manager URL and 6-digit PIN are required", http.StatusBadRequest)
			return
		}
		if err := onPair(r.Context(), req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return "http://" + ln.Addr().String(), stop, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

const pairingWizardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<title>Pair RayFlock Worker</title>
<style>
  body { margin: 0; font-family: "Segoe UI", system-ui, sans-serif; background: #0f1218; color: #e7ecf4; display: grid; place-items: center; min-height: 100vh; }
  .card { width: 460px; background: #171c26; border: 1px solid #2a3346; border-radius: 12px; padding: 24px 28px; box-shadow: 0 20px 50px rgba(0,0,0,0.45); }
  h1 { margin: 0 0 6px; font-size: 20px; }
  p { margin: 0 0 18px; font-size: 13px; color: #93a1b8; }
  label { display: block; font-size: 12px; color: #b8c4d8; margin: 12px 0 5px; }
  input { width: 100%%; box-sizing: border-box; padding: 9px 11px; border-radius: 7px; border: 1px solid #2e394f; background: #0d1118; color: #f1f5f9; font-size: 13px; }
  button { margin-top: 18px; width: 100%%; padding: 10px 14px; border: 0; border-radius: 8px; background: #2563eb; color: #fff; font-weight: 600; font-size: 14px; cursor: pointer; }
  button:disabled { opacity: 0.55; cursor: wait; }
  #msg { margin-top: 14px; font-size: 12px; min-height: 18px; color: #93c5fd; word-break: break-word; }
  #msg.err { color: #f87171; }
</style>
</head>
<body>
<div class="card">
  <h1>Pair RayFlock Worker</h1>
  <p>Enter the Manager URL and 6-digit PIN from RayFlock Controller to enroll this Windows workstation (User Session · OptiX + Vulkan EEVEE).</p>
  <form id="f">
    <label>Manager URL</label>
    <input id="mgr" placeholder="https://192.168.8.240:8443" required />
    <label>6-Digit Pairing PIN</label>
    <input id="pin" placeholder="e.g. 539615" required />
    <label>TLS TOFU Fingerprint (recommended)</label>
    <input id="fp" placeholder="64-char SHA-256 hex from Controller" />
    <label>Worker ID</label>
    <input id="wid" value="%s" />
    <button id="btn" type="submit">Pair &amp; Start Worker</button>
  </form>
  <div id="msg"></div>
</div>
<script>
document.getElementById('f').addEventListener('submit', async (e) => {
  e.preventDefault();
  const btn = document.getElementById('btn');
  const msg = document.getElementById('msg');
  btn.disabled = true;
  msg.className = '';
  msg.textContent = 'Enrolling worker...';
  try {
    const res = await fetch('/pair', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({
        manager_url: document.getElementById('mgr').value.trim(),
        pin: document.getElementById('pin').value.trim(),
        tls_fp: document.getElementById('fp').value.trim(),
        worker_id: document.getElementById('wid').value.trim()
      })
    });
    const data = await res.json();
    if (!res.ok || !data.ok) throw new Error(data.error || ('HTTP ' + res.status));
    msg.textContent = 'Paired and started! Opening Worker Control Panel...';
    setTimeout(() => { window.location.href = 'http://127.0.0.1:8445'; }, 1500);
  } catch (err) {
    msg.className = 'err';
    msg.textContent = 'Pairing failed: ' + err.message;
    btn.disabled = false;
  }
});
</script>
</body>
</html>
`
