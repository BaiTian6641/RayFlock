// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// DownloadArtifactRequest instructs Companion to stream a Manager job artifact
// directly onto the local filesystem atomically for Blender Image Editor reload.
type DownloadArtifactRequest struct {
	ArtifactName string `json:"artifact_name,omitempty"`
	DestPath     string `json:"dest_path"`
}

// DownloadArtifactResponse reports the completed atomic download metadata.
type DownloadArtifactResponse struct {
	OK           bool   `json:"ok"`
	JobID        string `json:"job_id"`
	ArtifactName string `json:"artifact_name"`
	DestPath     string `json:"dest_path"`
	ContentType  string `json:"content_type"`
	Bytes        int64  `json:"bytes"`
}

func validateJobIDParam(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return "", errors.New("invalid job id")
	}
	return id, nil
}

func validateDownloadDest(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("destination path contains NUL byte")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || !filepath.IsAbs(raw) {
		return "", errors.New("destination path must be absolute")
	}
	for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", errors.New("destination path must not contain '..' segments")
		}
	}
	cleaned := filepath.Clean(raw)
	if !filepath.IsAbs(cleaned) || cleaned == string(filepath.Separator) || cleaned == filepath.VolumeName(cleaned)+string(filepath.Separator) {
		return "", errors.New("destination path must name a file")
	}
	if info, err := os.Lstat(cleaned); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("refusing to overwrite symlink destination")
		}
		if info.IsDir() {
			return "", errors.New("destination path is a directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return cleaned, nil
}

func (s *CompanionServer) handleJobGet(w http.ResponseWriter, r *http.Request) {
	jobID, err := validateJobIDParam(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JOB_ID", err.Error())
		return
	}
	s.proxyManagerJSON(w, r.Context(), http.MethodGet, "/api/v1/jobs/"+url.PathEscape(jobID), nil)
}

func (s *CompanionServer) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	jobID, err := validateJobIDParam(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JOB_ID", err.Error())
		return
	}
	s.proxyManagerJSON(w, r.Context(), http.MethodDelete, "/api/v1/jobs/"+url.PathEscape(jobID), nil)
}

func (s *CompanionServer) handleJobDownload(w http.ResponseWriter, r *http.Request) {
	jobID, err := validateJobIDParam(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JOB_ID", err.Error())
		return
	}
	var req DownloadArtifactRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	dest, err := validateDownloadDest(req.DestPath)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_DEST_PATH", err.Error())
		return
	}

	artifactName := strings.TrimSpace(req.ArtifactName)
	if artifactName == "" || strings.EqualFold(artifactName, "final") {
		resolved, status, code, msg := s.resolveFinalArtifactName(r.Context(), jobID)
		if status != 0 {
			writeJSONError(w, status, code, msg)
			return
		}
		artifactName = resolved
	}
	if strings.ContainsAny(artifactName, "/\\\x00") || artifactName == "." || artifactName == ".." {
		writeJSONError(w, http.StatusBadRequest, "INVALID_ARTIFACT", "invalid artifact name")
		return
	}

	artPath := "/api/v1/jobs/" + url.PathEscape(jobID) + "/artifacts/" + url.PathEscape(artifactName)
	mreq, err := s.newManagerRequest(r.Context(), http.MethodGet, artPath, nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	mreq.Header.Set("Accept-Encoding", "zstd")

	resp, err := s.httpClient.Do(mreq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "MANAGER_UNREACHABLE", err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		writeJSONError(w, resp.StatusCode, "DOWNLOAD_FAILED", fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw))))
		return
	}

	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "zstd") {
		dec, derr := zstd.NewReader(resp.Body)
		if derr != nil {
			writeJSONError(w, http.StatusBadGateway, "DECOMPRESS_ERROR", derr.Error())
			return
		}
		defer dec.Close()
		reader = dec
	}

	parentDir := filepath.Dir(dest)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "MKDIR_FAILED", err.Error())
		return
	}
	// Re-check destination after parent creation to reject symlink races.
	if info, err := os.Lstat(dest); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			writeJSONError(w, http.StatusBadRequest, "INVALID_DEST_PATH", "destination must not be a symlink or directory")
			return
		}
	}

	tmp, err := os.CreateTemp(parentDir, ".rayflock-dl-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "TEMPFILE_FAILED", err.Error())
		return
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()

	written, err := io.Copy(tmp, reader)
	if err != nil {
		_ = tmp.Close()
		writeJSONError(w, http.StatusBadGateway, "WRITE_FAILED", err.Error())
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		writeJSONError(w, http.StatusInternalServerError, "SYNC_FAILED", err.Error())
		return
	}
	if err := tmp.Close(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "CLOSE_FAILED", err.Error())
		return
	}
	_ = os.Chmod(tmpName, 0o644)
	if err := os.Rename(tmpName, dest); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "RENAME_FAILED", err.Error())
		return
	}
	cleanupTmp = false

	writeJSON(w, http.StatusOK, DownloadArtifactResponse{
		OK:           true,
		JobID:        jobID,
		ArtifactName: artifactName,
		DestPath:     dest,
		ContentType:  resp.Header.Get("Content-Type"),
		Bytes:        written,
	})
}

func (s *CompanionServer) resolveFinalArtifactName(ctx context.Context, jobID string) (string, int, string, string) {
	req, err := s.newManagerRequest(ctx, http.MethodGet, "/api/v1/jobs/"+url.PathEscape(jobID), nil)
	if err != nil {
		return "", http.StatusInternalServerError, "INTERNAL", err.Error()
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", http.StatusBadGateway, "MANAGER_UNREACHABLE", err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", resp.StatusCode, "JOB_LOOKUP_FAILED", strings.TrimSpace(string(raw))
	}
	var detail struct {
		Job       protocol.Job        `json:"job"`
		Artifacts []protocol.Artifact `json:"artifacts"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&detail); err != nil {
		return "", http.StatusBadGateway, "DECODE_ERROR", err.Error()
	}
	if detail.Job.FinalArtifactID != "" {
		return detail.Job.FinalArtifactID, 0, "", ""
	}
	for i := len(detail.Artifacts) - 1; i >= 0; i-- {
		a := detail.Artifacts[i]
		if a.Kind == protocol.ArtifactFinalOutput || a.Kind == protocol.ArtifactFrameOutput {
			if a.ArtifactID != "" {
				return a.ArtifactID, 0, "", ""
			}
			if a.Name != "" {
				return a.Name, 0, "", ""
			}
		}
	}
	return "", http.StatusNotFound, "ARTIFACT_NOT_READY", "no completed render output artifact is available yet"
}
