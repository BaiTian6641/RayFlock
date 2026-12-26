// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"runtime"
	"strings"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

var (
	reRayFlockToken = regexp.MustCompile(`\brf_(?:adm|wrk|cli|join|ipc)_[A-Za-z0-9_\-]{6,}`)
	reBearerHeader  = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*["']?\s*bearer\s+|bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	rePEMPrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reUnixHomePath  = regexp.MustCompile(`/(Users|home)/[^/\s"',}]+`)
	reWinHomePath   = regexp.MustCompile(`(?i)[a-z]:[/\\]+Users[/\\]+[^/\\\r\n"',}]+`)
	reURLUserInfo   = regexp.MustCompile(`://[^/\s?#"']+@`)
	reCookieHeader  = regexp.MustCompile(`(?i)\b(?:set-)?cookie\s*[:=][^\r\n]*`)
	rePairingPIN    = regexp.MustCompile(`(?i)(\b(?:pin|joinpin|pairing_code)\b[\\'"]*\s*[:=]\s*[\\'"]*)[0-9]{3}[- ]?[0-9]{3}\b`)
)

var sensitiveJSONKeys = map[string]bool{
	"token":               true,
	"worker_token":        true,
	"join_token":          true,
	"bearer":              true,
	"token_hash":          true,
	"authorization":       true,
	"password":            true,
	"secret":              true,
	"private_key":         true,
	"privkey":             true,
	"pubkey_ed25519":      true,
	"autoexec_grant_sig":  true,
	"pin":                 true,
	"pairing_code":        true,
	"api_key":             true,
	"cookie":              true,
	"set_cookie":          true,
	"lease_token":         true,
	"access_token":        true,
	"refresh_token":       true,
	"client_secret":       true,
	"ipc_token":           true,
	"companion_token":     true,
	"admin_token":         true,
	"proxy_authorization": true,
}

func isSensitiveKey(key string) bool {
	key = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
	return sensitiveJSONKeys[key] || strings.HasSuffix(key, "_token") || strings.HasSuffix(key, "_password")
}

// BuildDiagnosticsBundle generates a strictly redacted tar.gz diagnostics archive
// for `GET /api/v1/diagnostics/bundle` (`rayflock doctor`).
// All bearer tokens, Authorization headers, token hashes, private keys, and
// sensitive user filesystem paths are scrubbed before serialization.
func (s *Server) BuildDiagnosticsBundle(ctx context.Context, w io.Writer) error {
	now := s.now()

	workers, err := s.store.ListWorkers(ctx, protocol.WorkerFilter{})
	if err != nil {
		return fmt.Errorf("diagnostics list workers: %w", err)
	}
	jobs, err := s.store.ListJobs(ctx, protocol.JobFilter{Limit: 500})
	if err != nil {
		return fmt.Errorf("diagnostics list jobs: %w", err)
	}
	sessions, err := s.store.ListActiveSessions(ctx)
	if err != nil {
		return fmt.Errorf("diagnostics list sessions: %w", err)
	}
	tokens, err := s.store.ListTokens(ctx)
	if err != nil {
		return fmt.Errorf("diagnostics list tokens: %w", err)
	}
	auditEvents, err := s.store.ListAuditEvents(ctx, "", "", 500)
	if err != nil {
		return fmt.Errorf("diagnostics list audit events: %w", err)
	}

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
	activeTokensByRole := map[string]int{}
	for _, tok := range tokens {
		if tok.RevokedAt == nil && (tok.ExpiresAt == nil || now.Before(*tok.ExpiresAt)) {
			activeTokensByRole[string(tok.Role)]++
		}
	}

	summaryDoc := map[string]any{
		"generated_at":           now,
		"redacted":               true,
		"manager_id":             s.cfg.ManagerID,
		"version":                s.cfg.Version,
		"uptime_seconds":         int64(now.Sub(s.startedAt).Seconds()),
		"insecure_http":          s.cfg.InsecureHTTP,
		"tls_fingerprint_sha256": s.TLSFingerprintSHA256(),
		"mdns_enabled":           s.cfg.EnableMDNS,
		"mdns_service":           protocol.MDNSServiceType + "." + protocol.MDNSDomain,
		"workers_total":          len(workers),
		"workers_ready":          readyWorkers,
		"jobs_total":             len(jobs),
		"jobs_running":           runningJobs,
		"jobs_queued":            queuedJobs,
		"sessions_active":        len(sessions),
		"event_subscribers":      s.events.SubscriberCount(),
		"active_tokens_by_role":  activeTokensByRole,
	}

	sanitizedWorkers := make([]protocol.WorkerRecord, len(workers))
	for i, wk := range workers {
		sanitizedWorkers[i] = s.redactWorker(wk)
	}

	sanitizedJobs := make([]protocol.Job, len(jobs))
	for i, j := range jobs {
		sanitizedJobs[i] = s.redactJob(j)
	}

	sanitizedAudit := make([]protocol.AuditEvent, len(auditEvents))
	for i, ev := range auditEvents {
		ev.Payload = s.redactJSONRaw(ev.Payload)
		ev.EntityID = s.redactText(ev.EntityID)
		sanitizedAudit[i] = ev
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	runtimeDoc := map[string]any{
		"generated_at":     now,
		"go_version":       runtime.Version(),
		"goos":             runtime.GOOS,
		"goarch":           runtime.GOARCH,
		"num_cpu":          runtime.NumCPU(),
		"num_goroutine":    runtime.NumGoroutine(),
		"uptime_seconds":   int64(now.Sub(s.startedAt).Seconds()),
		"heap_alloc_bytes": mem.HeapAlloc,
		"heap_sys_bytes":   mem.HeapSys,
		"num_gc":           mem.NumGC,
		"sqlite_wal":       true,
	}

	files := []struct {
		name string
		data any
	}{
		{name: "summary.json", data: summaryDoc},
		{name: "workers.json", data: sanitizedWorkers},
		{name: "jobs.json", data: sanitizedJobs},
		{name: "audit_events.json", data: sanitizedAudit},
		{name: "runtime.json", data: runtimeDoc},
	}

	gz := gzip.NewWriter(w)
	gz.Name = "rayflock-diagnostics.tar"
	gz.ModTime = now
	tw := tar.NewWriter(gz)

	for _, f := range files {
		// Typed secrets, tags and audit payloads are already scrubbed. Walk the
		// remaining text as JSON values so header redaction cannot corrupt JSON.
		raw, err := json.Marshal(f.data)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return fmt.Errorf("marshal diagnostics %s: %w", f.name, err)
		}
		var buf bytes.Buffer
		if err := json.Indent(&buf, s.redactJSONRaw(raw), "", "  "); err != nil {
			return fmt.Errorf("format diagnostics %s: %w", f.name, err)
		}
		buf.WriteByte('\n')
		scrubbed := buf.Bytes()
		hdr := &tar.Header{
			Name:    f.name,
			Mode:    0o644,
			Size:    int64(len(scrubbed)),
			ModTime: now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return fmt.Errorf("write tar header %s: %w", f.name, err)
		}
		if _, err := tw.Write(scrubbed); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return fmt.Errorf("write tar body %s: %w", f.name, err)
		}
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return fmt.Errorf("close diagnostics tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("close diagnostics gzip: %w", err)
	}
	return nil
}

func (s *Server) redactWorker(w protocol.WorkerRecord) protocol.WorkerRecord {
	if len(w.BlenderRuntimes) > 0 {
		rts := make([]protocol.BlenderRuntimeInfo, len(w.BlenderRuntimes))
		for i, rt := range w.BlenderRuntimes {
			if rt.BinaryPath != "" {
				base := path.Base(strings.ReplaceAll(rt.BinaryPath, "\\", "/"))
				rt.BinaryPath = "<redacted>/" + base
			}
			rts[i] = rt
		}
		w.BlenderRuntimes = rts
	}
	if len(w.SharedMounts) > 0 {
		mounts := make(map[string]string, len(w.SharedMounts))
		for k := range w.SharedMounts {
			mounts[k] = "<redacted_mount>"
		}
		w.SharedMounts = mounts
	}
	return w
}

func (s *Server) redactJob(j protocol.Job) protocol.Job {
	j.AutoexecGrantSig = nil
	j.ErrorMessage = s.redactText(j.ErrorMessage)
	j.CreatedBy = s.redactText(j.CreatedBy)
	if len(j.Spec.Tags) > 0 {
		tags := make(map[string]string, len(j.Spec.Tags))
		for k, v := range j.Spec.Tags {
			if isSensitiveKey(k) {
				tags[k] = "[REDACTED]"
			} else {
				tags[k] = s.redactText(v)
			}
		}
		j.Spec.Tags = tags
	}
	return j
}

func (s *Server) redactJSONRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	var parsed any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return json.RawMessage(`"[REDACTED]"`)
	}
	scrubbed := s.redactAny(parsed)
	out, err := json.Marshal(scrubbed)
	if err != nil {
		return json.RawMessage("{}")
	}
	return out
}

func (s *Server) redactAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			k = s.redactText(k)
			if isSensitiveKey(k) {
				out[k] = "[REDACTED]"
			} else {
				out[k] = s.redactAny(val)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = s.redactAny(item)
		}
		return out
	case string:
		return s.redactText(x)
	default:
		return v
	}
}

func (s *Server) redactText(in string) string {
	if in == "" {
		return in
	}
	out := in
	if s.cfg.DataDir != "" {
		out = strings.ReplaceAll(out, s.cfg.DataDir, "<data_dir>")
	}
	return RedactText(out)
}

// RedactText applies RayFlock's diagnostics redaction rules to an arbitrary string.
func RedactText(in string) string {
	if in == "" {
		return in
	}
	out := rePEMPrivateKey.ReplaceAllString(in, "[REDACTED_PRIVATE_KEY]")
	out = reRayFlockToken.ReplaceAllString(out, "[REDACTED_TOKEN]")
	out = reBearerHeader.ReplaceAllString(out, "Bearer [REDACTED]")
	out = reURLUserInfo.ReplaceAllString(out, "://[REDACTED]@")
	out = reCookieHeader.ReplaceAllString(out, "Cookie: [REDACTED]")
	out = rePairingPIN.ReplaceAllString(out, "${1}[REDACTED]")
	out = reUnixHomePath.ReplaceAllString(out, "/$1/<redacted>")
	out = reWinHomePath.ReplaceAllString(out, "C:/Users/<redacted>")
	return out
}
