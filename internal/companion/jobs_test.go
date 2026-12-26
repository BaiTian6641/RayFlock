// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestCompanionJobGetCancelAndDownload(t *testing.T) {
	pngPayload := []byte("\x89PNG\r\n\x1a\nFAKE_RENDER_OUTPUT_BYTES_1234567890")
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	zstdPayload := enc.EncodeAll(pngPayload, nil)
	_ = enc.Close()

	frame1 := 1
	canceled := false
	mgr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/jobs/job-42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job": protocol.Job{
					JobID:            "job-42",
					State:            protocol.JobCompleted,
					ProgressPct:      100,
					CompletedSamples: 128,
					TotalSamples:     128,
					FinalArtifactID:  "art-final",
				},
				"tasks": []protocol.Task{},
				"artifacts": []protocol.Artifact{{
					ArtifactID:  "art-final",
					JobID:       "job-42",
					Kind:        protocol.ArtifactFinalOutput,
					Name:        "frame-1.png",
					FrameNum:    &frame1,
					ContentType: "image/png",
					SizeBytes:   int64(len(pngPayload)),
				}},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/jobs/job-42":
			canceled = true
			_ = json.NewEncoder(w).Encode(protocol.Job{JobID: "job-42", State: protocol.JobCanceled})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/jobs/job-42/artifacts/art-final":
			w.Header().Set("Content-Type", "image/png")
			if r.Header.Get("Accept-Encoding") == "zstd" {
				w.Header().Set("Content-Encoding", "zstd")
				_, _ = w.Write(zstdPayload)
			} else {
				_, _ = w.Write(pngPayload)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer mgr.Close()

	srv, err := NewCompanionServer(Config{
		ManagerURL:   mgr.URL,
		ManagerToken: "rf_cli_test",
		ListenAddr:   "127.0.0.1:0",
		IPCToken:     "ipc-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := srv.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	base := "http://" + ep.Address
	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequest(method, base+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer ipc-secret")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. GET /ipc/v1/jobs/{id}
	resp := doReq(http.MethodGet, "/ipc/v1/jobs/job-42", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET job status = %d, want 200", resp.StatusCode)
	}
	var detail struct {
		Job       protocol.Job        `json:"job"`
		Artifacts []protocol.Artifact `json:"artifacts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if detail.Job.FinalArtifactID != "art-final" || len(detail.Artifacts) != 1 {
		t.Fatalf("unexpected job detail: %+v", detail)
	}

	// 2. POST /ipc/v1/jobs/{id}/download ("final" auto-resolve + zstd decompression + nested dir)
	outFile := filepath.Join(t.TempDir(), "nested", "render_0001.png")
	resp = doReq(http.MethodPost, "/ipc/v1/jobs/job-42/download", DownloadArtifactRequest{
		ArtifactName: "final",
		DestPath:     outFile,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d, want 200", resp.StatusCode)
	}
	var dl DownloadArtifactResponse
	if err := json.NewDecoder(resp.Body).Decode(&dl); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !dl.OK || dl.Bytes != int64(len(pngPayload)) || dl.DestPath != outFile {
		t.Fatalf("unexpected download response: %+v", dl)
	}
	got, err := os.ReadFile(outFile)
	if err != nil || !bytes.Equal(got, pngPayload) {
		t.Fatalf("downloaded bytes mismatch: err=%v len=%d", err, len(got))
	}

	// 3. Reject relative path, traversal, and symlink targets.
	for _, bad := range []string{"relative/out.png", t.TempDir() + "/../escape.png"} {
		resp = doReq(http.MethodPost, "/ipc/v1/jobs/job-42/download", DownloadArtifactRequest{
			ArtifactName: "art-final",
			DestPath:     bad,
		})
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad dest %q status = %d, want 400", bad, resp.StatusCode)
		}
	}
	symTarget := filepath.Join(t.TempDir(), "real.png")
	symLink := filepath.Join(t.TempDir(), "link.png")
	if err := os.Symlink(symTarget, symLink); err == nil {
		resp = doReq(http.MethodPost, "/ipc/v1/jobs/job-42/download", DownloadArtifactRequest{
			ArtifactName: "art-final",
			DestPath:     symLink,
		})
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("symlink dest status = %d, want 400", resp.StatusCode)
		}
	}

	// 4. POST /ipc/v1/jobs/{id}/cancel
	resp = doReq(http.MethodPost, "/ipc/v1/jobs/job-42/cancel", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !canceled {
		t.Fatalf("cancel failed: status=%d canceled=%v", resp.StatusCode, canceled)
	}
}
