// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/spf13/cobra"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	defaultChunkThresholdBytes int64 = 64 * 1024 * 1024
	defaultChunkSizeBytes      int64 = 16 * 1024 * 1024
)

func newRenderCmd() *cobra.Command {
	var conn clientConnOpts
	var manifestPath string
	var renderSetPath string
	var baseDir string
	var assets []string
	var jobName string
	var mode string
	var engine string
	var fidelity string
	var finalizer string
	var priority int
	var blenderVersion string
	var sceneName string
	var cameraName string
	var viewLayer string
	var frameStart int
	var frameEnd int
	var frameStep int
	var width int
	var height int
	var samples int
	var seed int
	var outputFormat string
	var denoisePolicy string
	var allowAutoexec bool
	var autoexecSigB64 string
	var autoexecSigner string
	var chunkThresholdBytes int64
	var chunkSizeBytes int64
	var noWait bool
	var pollInterval time.Duration
	var outputPath string
	var downloadDir string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "render [blend-or-manifest]",
		Short: "Upload scene assets to CAS, submit a render job or Render Set, track progress, and download output",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()

			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := conn.httpClient(baseURL, tlsFP, 60*time.Second)
			if err != nil {
				return err
			}
			tok := conn.resolveToken()

			// Branch A: Submit multi-variant Render Set JSON directly.
			if renderSetPath != "" {
				raw, err := os.ReadFile(renderSetPath)
				if err != nil {
					return fmt.Errorf("read --render-set %q: %w", renderSetPath, err)
				}
				var rsReq protocol.CreateRenderSetRequest
				if err := json.Unmarshal(raw, &rsReq); err != nil {
					return fmt.Errorf("decode render-set JSON: %w", err)
				}
				var jobs []protocol.Job
				_, respRaw, err := doJSONRequest(ctx, hc, baseURL, tok, http.MethodPost, "/api/v1/render-sets", rsReq, nil)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(respRaw, &jobs); err != nil {
					var env struct {
						Jobs []protocol.Job `json:"jobs"`
					}
					if err2 := json.Unmarshal(respRaw, &env); err2 == nil {
						jobs = env.Jobs
					}
				}
				if asJSON {
					return writeJSONOut(cmd.OutOrStdout(), jobs)
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Submitted Render Set %q (%d jobs):\n", rsReq.Name, len(jobs))
				for _, j := range jobs {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  - %s (%s) state=%s\n", j.JobID, j.Name, j.State)
				}
				return nil
			}

			inputPath := manifestPath
			if len(args) > 0 && inputPath == "" {
				inputPath = args[0]
			}
			if inputPath == "" {
				return errors.New("provide a .blend file, manifest .json file, or --render-set <file.json>")
			}

			// Prepare & upload missing blobs + manifest to Manager CAS.
			manifest, manifestHash, casHashes, uploadedCount, err := prepareAndUploadCAS(
				ctx, hc, baseURL, tok,
				inputPath, baseDir, assets, blenderVersion,
				chunkThresholdBytes, chunkSizeBytes,
			)
			if err != nil {
				return err
			}
			if !asJSON {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "CAS synced: manifest=%s (%d blobs uploaded, %d total hashes)\n",
					manifestHash[:12], uploadedCount, len(casHashes))
			}

			if jobName == "" {
				jobName = strings.TrimSuffix(filepath.Base(manifest.MainBlendPath), filepath.Ext(manifest.MainBlendPath))
			}
			if frameEnd < frameStart {
				frameEnd = frameStart
			}
			if frameStep <= 0 {
				frameStep = 1
			}
			if blenderVersion == "" {
				blenderVersion = manifest.BlenderVersion
			}

			var grantSig []byte
			if autoexecSigB64 != "" {
				grantSig, err = base64.StdEncoding.DecodeString(strings.TrimSpace(autoexecSigB64))
				if err != nil {
					return fmt.Errorf("decode --autoexec-sig base64: %w", err)
				}
			}

			req := protocol.CreateJobRequest{
				Name:             jobName,
				Mode:             protocol.JobMode(strings.ToUpper(mode)),
				Engine:           protocol.RenderEngine(strings.ToUpper(engine)),
				FidelityTier:     protocol.FidelityTier(strings.ToUpper(fidelity)),
				FinalizerProfile: protocol.FinalizerProfile(strings.ToUpper(finalizer)),
				Priority:         priority,
				BlenderVersion:   blenderVersion,
				ManifestHash:     manifestHash,
				AllowAutoexec:    allowAutoexec,
				AutoexecGrantSig: grantSig,
				AutoexecSignerID: autoexecSigner,
				Spec: protocol.JobSpec{
					SceneName:     sceneName,
					CameraName:    cameraName,
					ViewLayer:     viewLayer,
					FrameStart:    frameStart,
					FrameEnd:      frameEnd,
					FrameStep:     frameStep,
					ResolutionX:   width,
					ResolutionY:   height,
					Samples:       samples,
					Seed:          seed,
					OutputFormat:  strings.ToUpper(outputFormat),
					DenoisePolicy: strings.ToUpper(denoisePolicy),
					PreferCluster: strings.EqualFold(mode, string(protocol.JobModeStillClusterCycles)),
					CASHashes:     casHashes,
					Manifest:      &manifest,
				},
			}

			var created protocol.Job
			if _, _, err := doJSONRequest(ctx, hc, baseURL, tok, http.MethodPost, "/api/v1/jobs", req, &created); err != nil {
				return fmt.Errorf("submit job: %w", err)
			}
			if !asJSON {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Submitted job %s (%s) state=%s\n", created.JobID, created.Name, created.State)
			}

			finalJob := created
			var latestArtifacts []protocol.Artifact
			if !noWait {
				finalJob, latestArtifacts, err = waitForJobCompletion(ctx, hc, baseURL, tok, created.JobID, pollInterval, func(j protocol.Job) {
					if !asJSON {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  [%s] state=%s progress=%.1f%% samples=%d/%d frames=%d/%d\n",
							j.JobID, j.State, j.ProgressPct, j.CompletedSamples, j.TotalSamples, j.CompletedFrames, j.TotalFrames)
					}
				})
				if err != nil {
					return err
				}
			}

			var downloadedPath string
			if finalJob.State == protocol.JobCompleted && (outputPath != "" || downloadDir != "") {
				artifactName := selectFinalArtifactName(finalJob, latestArtifacts)
				dest := outputPath
				if dest == "" {
					if !protocol.IsSafeArtifactName(artifactName) {
						return fmt.Errorf("unsafe artifact name %q", artifactName)
					}
					dest = filepath.Join(downloadDir, artifactName)
				}
				if err := downloadJobArtifact(ctx, hc, baseURL, tok, finalJob.JobID, artifactName, dest); err != nil {
					return fmt.Errorf("download artifact %q: %w", artifactName, err)
				}
				downloadedPath = dest
				if !asJSON {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Downloaded final artifact %q -> %s\n", artifactName, dest)
				}
			}

			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), map[string]any{
					"job":             finalJob,
					"manifest_hash":   manifestHash,
					"uploaded_blobs":  uploadedCount,
					"downloaded_path": downloadedPath,
				})
			}
			if finalJob.State == protocol.JobFailed {
				return fmt.Errorf("job %s failed: %s %s", finalJob.JobID, finalJob.ErrorCode, finalJob.ErrorMessage)
			}
			if finalJob.State == protocol.JobCanceled {
				return fmt.Errorf("job %s was canceled", finalJob.JobID)
			}
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&manifestPath, "manifest", "", "Path to a pre-built RayFlock manifest JSON file")
	cmd.Flags().StringVar(&renderSetPath, "render-set", "", "Path to a CreateRenderSetRequest JSON file")
	cmd.Flags().StringVar(&baseDir, "base-dir", "", "Base directory for resolving local files referenced by a manifest")
	cmd.Flags().StringSliceVar(&assets, "asset", nil, "Additional local assets to include as virtual_path=local_path")
	cmd.Flags().StringVar(&jobName, "name", "", "Render job name")
	cmd.Flags().StringVar(&mode, "mode", string(protocol.JobModeStillClusterCycles), "Job mode: STILL_SINGLE, STILL_CLUSTER_CYCLES, or ANIMATION_POOL")
	cmd.Flags().StringVar(&engine, "engine", string(protocol.EngineCycles), "Render engine: CYCLES or BLENDER_EEVEE")
	cmd.Flags().StringVar(&fidelity, "fidelity", string(protocol.FidelityVisual), "Fidelity tier: PREVIEW, VISUAL, STRICT, or REFERENCE")
	cmd.Flags().StringVar(&finalizer, "finalizer", string(protocol.FinalizerNative), "Finalizer profile: NATIVE, REPLAY_VERIFIED, or LINEAR_MASTER")
	cmd.Flags().IntVar(&priority, "priority", 50, "Job scheduling priority [0..100]")
	cmd.Flags().StringVar(&blenderVersion, "blender-version", "5.3.1", "Target Blender version")
	cmd.Flags().StringVar(&sceneName, "scene", "", "Blender Scene name")
	cmd.Flags().StringVar(&cameraName, "camera", "", "Blender Camera name")
	cmd.Flags().StringVar(&viewLayer, "view-layer", "", "Blender ViewLayer name")
	cmd.Flags().IntVar(&frameStart, "frame-start", 1, "Start frame")
	cmd.Flags().IntVar(&frameEnd, "frame-end", 1, "End frame")
	cmd.Flags().IntVar(&frameStep, "frame-step", 1, "Frame step")
	cmd.Flags().IntVar(&width, "width", 1920, "Render width in pixels")
	cmd.Flags().IntVar(&height, "height", 1080, "Render height in pixels")
	cmd.Flags().IntVar(&samples, "samples", 128, "Cycles sample count")
	cmd.Flags().IntVar(&seed, "seed", 0, "Deterministic Cycles RNG seed")
	cmd.Flags().StringVar(&outputFormat, "format", "PNG", "Output format: PNG, OPEN_EXR, OPEN_EXR_MULTILAYER, WEBP")
	cmd.Flags().StringVar(&denoisePolicy, "denoise", "PRESERVE_SCENE", "Denoise policy: PRESERVE_SCENE, UNIFIED_OIDN, RAW_ONLY")
	cmd.Flags().BoolVar(&allowAutoexec, "allow-autoexec", false, "Request signed autoexec script execution")
	cmd.Flags().StringVar(&autoexecSigB64, "autoexec-sig", "", "Base64 Ed25519 signature from `rayflock token sign-autoexec`")
	cmd.Flags().StringVar(&autoexecSigner, "autoexec-signer", "", "Admin signer subject/token ID for autoexec grant")
	cmd.Flags().Int64Var(&chunkThresholdBytes, "chunk-threshold-bytes", defaultChunkThresholdBytes, "Blob size threshold (bytes) above which resumable chunked upload is used")
	cmd.Flags().Int64Var(&chunkSizeBytes, "chunk-size-bytes", defaultChunkSizeBytes, "Chunk size (bytes) for resumable chunked CAS uploads")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "Return immediately after submitting job")
	cmd.Flags().DurationVar(&pollInterval, "poll-interval", 1*time.Second, "Job status polling interval")
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Destination file path for the final rendered artifact")
	cmd.Flags().StringVar(&downloadDir, "download-dir", "", "Destination directory for final rendered artifact")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output structured JSON result")
	return cmd
}

func newLiveCmd() *cobra.Command {
	var conn clientConnOpts
	var sessionID string
	var manifestHash string
	var codec string
	var name string
	var blenderVersion string
	var engine string
	var preferredWorker string
	var resX int
	var resY int
	var diffFile string
	var diffJSON string
	var cameraLens float64
	var samples int
	var frame int
	var saveFramePath string
	var maxFrames int
	var timeout time.Duration
	var keepSession bool
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "live",
		Short: "Connect to a RayFlock Live warm viewport session, send declarative diffs, and monitor RFVF frames",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}

			baseURL, tlsFP, err := conn.resolveManagerURL(ctx)
			if err != nil {
				return err
			}
			hc, err := conn.httpClient(baseURL, tlsFP, 60*time.Second)
			if err != nil {
				return err
			}
			tok := conn.resolveToken()

			createdSession := false
			if sessionID != "" && cmd.Flags().Changed("codec") {
				return errors.New("--codec is only available when creating a session")
			}
			var sess protocol.WarmSession
			if sessionID == "" {
				if manifestHash == "" {
					return errors.New("must specify either --session <id> or --manifest-hash <64-hex>")
				}
				normalized, ok := protocol.NormalizeFrameCodecName(codec)
				if !ok {
					return fmt.Errorf("unsupported live frame codec %q", codec)
				}
				createReq := protocol.CreateSessionRequest{
					Codec:           normalized,
					Name:            name,
					ManifestHash:    manifestHash,
					BlenderVersion:  blenderVersion,
					Engine:          protocol.RenderEngine(strings.ToUpper(engine)),
					PreferredWorker: preferredWorker,
					ResolutionX:     resX,
					ResolutionY:     resY,
				}
				if _, _, err := doJSONRequest(ctx, hc, baseURL, tok, http.MethodPost, "/api/v1/sessions", createReq, &sess); err != nil {
					return fmt.Errorf("create live session: %w", err)
				}
				sessionID = sess.SessionID
				createdSession = true
				if !asJSON {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Live session created: %s (worker=%s, state=%s)\n",
						sess.SessionID, sess.AssignedWorkerID, sess.State)
				}
			} else {
				sess.SessionID = sessionID
				sess.Epoch = 1
			}

			if createdSession && !keepSession {
				defer func() {
					cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer ccancel()
					_, _, _ = doJSONRequest(cctx, hc, baseURL, tok, http.MethodDelete, "/api/v1/sessions/"+url.PathEscape(sessionID), nil, nil)
				}()
			}

			wsURL, err := buildManagerWSURL(baseURL, "/api/v1/ws/sessions/"+url.PathEscape(sessionID))
			if err != nil {
				return err
			}
			hdr := http.Header{}
			if tok != "" {
				hdr.Set("Authorization", "Bearer "+tok)
			}
			wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				HTTPClient: hc,
				HTTPHeader: hdr,
			})
			if err != nil {
				return fmt.Errorf("dial live session ws %s: %w", wsURL, err)
			}
			defer func() { _ = wsConn.Close(websocket.StatusNormalClosure, "live cli exit") }()
			wsConn.SetReadLimit(int64(protocol.RFVFHeaderSize + protocol.MaxFramePayloadBytes))

			// Optionally transmit a declarative SessionDiff (NEVER arbitrary Python!).
			var sentAt time.Time
			diffToSend, hasDiff, err := buildLiveDiff(cmd, sessionID, sess.Epoch, diffFile, diffJSON, cameraLens, samples, frame, resX, resY)
			if err != nil {
				return err
			}
			if hasDiff {
				rawDiff, err := json.Marshal(diffToSend)
				if err != nil {
					return err
				}
				sentAt = time.Now()
				if err := wsConn.Write(ctx, websocket.MessageText, rawDiff); err != nil {
					return fmt.Errorf("send SessionDiff: %w", err)
				}
				if !asJSON {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Sent declarative diff: class=%s epoch=%d rev=%d\n",
						diffToSend.Class, diffToSend.Epoch, diffToSend.Rev)
				}
			}

			type hudFrameSummary struct {
				Epoch         uint32 `json:"epoch"`
				Rev           uint64 `json:"rev"`
				SamplesDone   uint32 `json:"samples_done"`
				SamplesTarget uint32 `json:"samples_target"`
				Width         uint16 `json:"width"`
				Height        uint16 `json:"height"`
				Codec         uint8  `json:"codec"`
				Flags         uint8  `json:"flags"`
				ElapsedMS     uint32 `json:"elapsed_ms"`
				RTTMS         int64  `json:"rtt_ms"`
				PayloadBytes  int    `json:"payload_bytes"`
			}

			var (
				highEpoch     uint32
				highRev       uint64
				acceptedCount int
				staleDropped  int
				summaries     []hudFrameSummary
			)

			for maxFrames <= 0 || acceptedCount < maxFrames {
				msgType, data, err := wsConn.Read(ctx)
				if err != nil {
					if ctx.Err() != nil || websocket.CloseStatus(err) == websocket.StatusNormalClosure {
						break
					}
					return fmt.Errorf("read session ws: %w", err)
				}

				switch msgType {
				case websocket.MessageBinary:
					bf, decErr := protocol.DecodeBinaryFrame(data)
					if decErr != nil {
						continue
					}
					h := bf.Header
					// Strict monotonic (epoch, rev) guard: drop stale frames immediately.
					if h.Epoch < highEpoch || (h.Epoch == highEpoch && h.Rev < highRev) {
						staleDropped++
						continue
					}
					highEpoch = h.Epoch
					highRev = h.Rev
					acceptedCount++

					var rttMS int64
					if !sentAt.IsZero() {
						rttMS = time.Since(sentAt).Milliseconds()
					}
					if saveFramePath != "" && len(bf.Payload) > 0 {
						if err := os.MkdirAll(filepath.Dir(saveFramePath), 0o755); err == nil {
							_ = os.WriteFile(saveFramePath, bf.Payload, 0o644)
						}
					}

					sum := hudFrameSummary{
						Epoch:         h.Epoch,
						Rev:           h.Rev,
						SamplesDone:   h.SamplesDone,
						SamplesTarget: h.SamplesTarget,
						Width:         h.Width,
						Height:        h.Height,
						Codec:         h.Codec,
						Flags:         h.Flags,
						ElapsedMS:     h.ElapsedMS,
						RTTMS:         rttMS,
						PayloadBytes:  len(bf.Payload),
					}
					summaries = append(summaries, sum)
					if !asJSON {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "[RFVF] epoch=%d rev=%d samples=%d/%d %dx%d codec=0x%02x flags=0x%02x render=%dms rtt=%dms bytes=%d stale_dropped=%d\n",
							h.Epoch, h.Rev, h.SamplesDone, h.SamplesTarget, h.Width, h.Height, h.Codec, h.Flags, h.ElapsedMS, rttMS, len(bf.Payload), staleDropped)
					}

				case websocket.MessageText:
					var ev protocol.SessionEvent
					if json.Unmarshal(data, &ev) == nil && ev.Type != "" && !asJSON {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "[EVENT] type=%s state=%s epoch=%d rev=%d %s\n",
							ev.Type, ev.State, ev.Epoch, ev.Rev, ev.Message)
					}
				}
			}

			if asJSON {
				return writeJSONOut(cmd.OutOrStdout(), map[string]any{
					"session_id":    sessionID,
					"frames":        summaries,
					"accepted":      acceptedCount,
					"stale_dropped": staleDropped,
					"saved_frame":   saveFramePath,
				})
			}
			return nil
		},
	}

	addConnFlags(cmd, &conn)
	cmd.Flags().StringVar(&sessionID, "session", "", "Attach to an existing warm session ID")
	cmd.Flags().StringVar(&codec, "codec", "WEBP_SDR8", "New session frame codec (WEBP_SDR8, PNG_SDR8, RGBA8_RAW, RGBA16F_ZSTD)")
	cmd.Flags().StringVar(&manifestHash, "manifest-hash", "", "CAS manifest SHA-256 hash when creating a new live session")
	cmd.Flags().StringVar(&name, "name", "cli-live", "Session display name")
	cmd.Flags().StringVar(&blenderVersion, "blender-version", "5.3.1", "Target Blender version")
	cmd.Flags().StringVar(&engine, "engine", string(protocol.EngineCycles), "Render engine: CYCLES or BLENDER_EEVEE")
	cmd.Flags().StringVar(&preferredWorker, "worker", "", "Preferred worker ID")
	cmd.Flags().IntVar(&resX, "res-x", 1280, "Viewport width")
	cmd.Flags().IntVar(&resY, "res-y", 720, "Viewport height")
	cmd.Flags().StringVar(&diffFile, "diff", "", "Path to declarative SessionDiff JSON file")
	cmd.Flags().StringVar(&diffJSON, "diff-json", "", "Inline declarative SessionDiff JSON")
	cmd.Flags().Float64Var(&cameraLens, "camera-lens", 0, "Quick HOT camera lens_mm patch")
	cmd.Flags().IntVar(&samples, "samples", 0, "Quick HOT target sample count patch")
	cmd.Flags().IntVar(&frame, "frame", 0, "Quick WARM timeline frame patch")
	cmd.Flags().StringVar(&saveFramePath, "save-frame", "", "Save latest accepted RFVF frame payload to file")
	cmd.Flags().IntVar(&maxFrames, "max-frames", 0, "Stop after receiving N accepted RFVF frames (0 = until interrupted)")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "Optional maximum session monitor duration (e.g. 15s)")
	cmd.Flags().BoolVar(&keepSession, "keep-session", false, "Do not close created session on CLI exit")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output structured JSON summary")
	return cmd
}

func buildLiveDiff(
	cmd *cobra.Command,
	sessionID string,
	epoch uint64,
	diffFile, diffJSON string,
	cameraLens float64,
	samples, frame, resX, resY int,
) (protocol.SessionDiff, bool, error) {
	if epoch == 0 {
		epoch = 1
	}
	if diffFile != "" {
		raw, err := os.ReadFile(diffFile)
		if err != nil {
			return protocol.SessionDiff{}, false, fmt.Errorf("read --diff %q: %w", diffFile, err)
		}
		var d protocol.SessionDiff
		if err := json.Unmarshal(raw, &d); err != nil {
			return protocol.SessionDiff{}, false, fmt.Errorf("decode --diff JSON: %w", err)
		}
		if d.SessionID == "" {
			d.SessionID = sessionID
		}
		if d.Epoch == 0 {
			d.Epoch = epoch
		}
		if d.Rev == 0 {
			d.Rev = 1
		}
		if d.Class == "" {
			d.Class = protocol.DiffHot
		}
		return d, true, nil
	}
	if diffJSON != "" {
		var d protocol.SessionDiff
		if err := json.Unmarshal([]byte(diffJSON), &d); err != nil {
			return protocol.SessionDiff{}, false, fmt.Errorf("decode --diff-json: %w", err)
		}
		if d.SessionID == "" {
			d.SessionID = sessionID
		}
		if d.Epoch == 0 {
			d.Epoch = epoch
		}
		if d.Rev == 0 {
			d.Rev = 1
		}
		if d.Class == "" {
			d.Class = protocol.DiffHot
		}
		return d, true, nil
	}

	d := protocol.SessionDiff{
		SessionID: sessionID,
		Epoch:     epoch,
		Rev:       1,
		Class:     protocol.DiffHot,
	}
	changed := false
	if cmd.Flags().Changed("camera-lens") && cameraLens > 0 {
		d.Camera = &protocol.CameraPatch{
			MatrixWorld: [16]float64{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1},
			LensMM:      cameraLens,
			SensorWidth: 36.0,
			ClipStart:   0.1,
			ClipEnd:     1000.0,
		}
		changed = true
	}
	if cmd.Flags().Changed("samples") && samples > 0 {
		s := samples
		d.Samples = &s
		changed = true
	}
	if cmd.Flags().Changed("frame") {
		f := frame
		d.Frame = &f
		d.Class = protocol.DiffWarm
		changed = true
	}
	if changed && cmd.Flags().Changed("res-x") {
		rx := resX
		d.ResolutionX = &rx
	}
	if changed && cmd.Flags().Changed("res-y") {
		ry := resY
		d.ResolutionY = &ry
	}
	return d, changed, nil
}

type localBlobUpload struct {
	root      *os.Root
	localPath string
	sha256    string
	size      int64
}

func (b localBlobUpload) open() (*os.File, error) {
	if b.root != nil {
		return b.root.Open(b.localPath)
	}
	return os.Open(b.localPath)
}

// ValidateManifest has already checked the digest syntax and virtual paths.
// Keep both verification and upload confined to the selected staging root.
func resolveManifestBlob(root *os.Root, entry protocol.ManifestEntry) (localBlobUpload, error) {
	sha := entry.SHA256
	for _, path := range []string{
		filepath.Join("blobs", sha[:2], sha),
		filepath.Join("blobs", sha[:2], sha[2:4], sha),
		filepath.FromSlash(entry.VirtualPath),
	} {
		st, err := root.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return localBlobUpload{}, err
		}
		if !st.Mode().IsRegular() {
			return localBlobUpload{}, fmt.Errorf("%q is not a regular file", path)
		}
		blob := localBlobUpload{root: root, localPath: path, sha256: sha, size: entry.SizeBytes}
		f, err := blob.open()
		if err != nil {
			return localBlobUpload{}, err
		}
		got, size, err := hashFile(f)
		_ = f.Close()
		if err != nil {
			return localBlobUpload{}, err
		}
		if got != sha || size != entry.SizeBytes {
			return localBlobUpload{}, fmt.Errorf("SHA-256 or size mismatch for %q: got %s (%d bytes), expected %s (%d bytes)", path, got, size, sha, entry.SizeBytes)
		}
		return blob, nil
	}
	return localBlobUpload{}, fmt.Errorf("missing blob %s under %q", sha, root.Name())
}

// Tracer reports carry closure diagnostics in addition to the manifest.
// Preserve the original file bytes, including whitespace and extension fields,
// because the tracer and the autoexec signature cover that exact byte stream.
type tracedManifest struct {
	protocol.Manifest
	OK            *bool             `json:"ok"`
	MissingAssets []json.RawMessage `json:"missing_assets"`
	Preflight     struct {
		MissingFiles []json.RawMessage `json:"missing_files"`
	} `json:"preflight"`
}

func (m tracedManifest) checkClosure() error {
	if m.OK != nil && !*m.OK {
		return errors.New("asset tracer reported failure")
	}
	if len(m.MissingAssets) != 0 || len(m.Preflight.MissingFiles) != 0 {
		return errors.New("incomplete manifest: missing assets")
	}
	for _, note := range m.PreFlightNotes {
		if strings.HasPrefix(strings.TrimSpace(note), "MISSING:") {
			return fmt.Errorf("incomplete manifest: %s", note)
		}
	}
	return nil
}

func readTracedManifest(path string, root *os.Root) (protocol.Manifest, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return protocol.Manifest{}, nil, err
	}
	var report struct {
		tracedManifest
		ManifestPath   string          `json:"manifest_path"`
		ManifestHash   string          `json:"manifest_hash"`
		ManifestSHA256 string          `json:"manifest_sha256"`
		Inline         *tracedManifest `json:"manifest"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return protocol.Manifest{}, nil, err
	}
	if err := report.checkClosure(); err != nil {
		return protocol.Manifest{}, nil, err
	}
	m := report.tracedManifest
	if report.ManifestPath != "" {
		// A report can refer only to a file inside the chosen staging root.
		name := report.ManifestPath
		if filepath.IsAbs(name) {
			base, err := filepath.Abs(root.Name())
			if err != nil {
				return protocol.Manifest{}, nil, err
			}
			name, err = filepath.Rel(base, name)
			if err != nil {
				return protocol.Manifest{}, nil, err
			}
		}
		raw, err = root.ReadFile(name)
		if err != nil {
			return protocol.Manifest{}, nil, err
		}
		sum := sha256.Sum256(raw)
		for _, d := range []string{report.ManifestHash, report.ManifestSHA256} {
			if d != "" && !strings.EqualFold(d, hex.EncodeToString(sum[:])) {
				return protocol.Manifest{}, nil, errors.New("tracer manifest SHA-256 mismatch")
			}
		}
		m = tracedManifest{}
		if err := json.Unmarshal(raw, &m); err != nil {
			return protocol.Manifest{}, nil, err
		}
		if err := m.checkClosure(); err != nil {
			return protocol.Manifest{}, nil, err
		}
	}
	if report.Inline != nil {
		if err := report.Inline.checkClosure(); err != nil {
			return protocol.Manifest{}, nil, err
		}
		if !protocol.ManifestsEqual(report.Inline.Manifest, m.Manifest) {
			return protocol.Manifest{}, nil, errors.New("tracer report differs from manifest file")
		}
	}
	return m.Manifest, raw, protocol.ValidateManifest(m.Manifest)
}

func prepareAndUploadCAS(
	ctx context.Context,
	hc *http.Client,
	baseURL string,
	token string,
	inputPath string,
	baseDir string,
	extraAssets []string,
	blenderVersion string,
	chunkThreshold int64,
	chunkSize int64,
) (protocol.Manifest, string, []string, int, error) {
	if chunkThreshold <= 0 {
		chunkThreshold = defaultChunkThresholdBytes
	}
	if chunkSize <= 0 {
		chunkSize = defaultChunkSizeBytes
	}

	var manifest protocol.Manifest
	var manifestBytes []byte
	localBySHA := make(map[string]localBlobUpload)

	if strings.EqualFold(filepath.Ext(inputPath), ".json") {
		if baseDir == "" {
			baseDir = filepath.Dir(inputPath)
		}
		root, err := os.OpenRoot(baseDir)
		if err != nil {
			return protocol.Manifest{}, "", nil, 0, err
		}
		defer func() { _ = root.Close() }()
		manifest, manifestBytes, err = readTracedManifest(inputPath, root)
		if err != nil {
			return protocol.Manifest{}, "", nil, 0, fmt.Errorf("read manifest %q: %w", inputPath, err)
		}
		for _, e := range manifest.Entries {
			blob, err := resolveManifestBlob(root, e)
			if err != nil {
				return protocol.Manifest{}, "", nil, 0, fmt.Errorf("manifest entry %q: %w", e.VirtualPath, err)
			}
			localBySHA[e.SHA256] = blob
		}
	} else {
		// Single .blend file + optional --asset virtual=local extras.
		mainSHA, mainSize, err := sha256File(inputPath)
		if err != nil {
			return protocol.Manifest{}, "", nil, 0, fmt.Errorf("hash %q: %w", inputPath, err)
		}
		mainVirtual := filepath.Base(inputPath)
		if !strings.HasSuffix(strings.ToLower(mainVirtual), ".blend") {
			mainVirtual += ".blend"
		}
		mainVirtual, err = protocol.SanitizeVirtualPath(mainVirtual)
		if err != nil {
			return protocol.Manifest{}, "", nil, 0, err
		}

		entries := []protocol.ManifestEntry{
			{
				VirtualPath: mainVirtual,
				SHA256:      mainSHA,
				SizeBytes:   mainSize,
				Category:    "blend",
			},
		}
		localBySHA[mainSHA] = localBlobUpload{
			localPath: inputPath,
			sha256:    mainSHA,
			size:      mainSize,
		}

		for _, spec := range extraAssets {
			vpath, lpath, ok := strings.Cut(spec, "=")
			if !ok {
				lpath = spec
				vpath = "cas/" + filepath.Base(spec)
			}
			vpath, err := protocol.SanitizeVirtualPath(vpath)
			if err != nil {
				return protocol.Manifest{}, "", nil, 0, fmt.Errorf("asset %q: %w", spec, err)
			}
			sha, sz, err := sha256File(lpath)
			if err != nil {
				return protocol.Manifest{}, "", nil, 0, fmt.Errorf("hash asset %q: %w", lpath, err)
			}
			entries = append(entries, protocol.ManifestEntry{
				VirtualPath: vpath,
				SHA256:      sha,
				SizeBytes:   sz,
				Category:    "cache",
			})
			localBySHA[sha] = localBlobUpload{
				localPath: lpath,
				sha256:    sha,
				size:      sz,
			}
		}

		manifest = protocol.Manifest{
			SchemaVersion:  1,
			MainBlendPath:  mainVirtual,
			BlenderVersion: blenderVersion,
			Entries:        entries,
		}
		if err := protocol.ValidateManifest(manifest); err != nil {
			return protocol.Manifest{}, "", nil, 0, err
		}
		manifestBytes, err = json.Marshal(manifest)
		if err != nil {
			return protocol.Manifest{}, "", nil, 0, err
		}
	}

	mSum := sha256.Sum256(manifestBytes)
	manifestHash := hex.EncodeToString(mSum[:])

	hashSet := map[string]bool{manifestHash: true}
	for _, e := range manifest.Entries {
		hashSet[e.SHA256] = true
	}
	allHashes := make([]string, 0, len(hashSet))
	for h := range hashSet {
		allHashes = append(allHashes, h)
	}
	sort.Strings(allHashes)

	var missingResp struct {
		Missing []string `json:"missing"`
		Present []string `json:"present"`
	}
	if _, _, err := doJSONRequest(ctx, hc, baseURL, token, http.MethodPost, "/api/v1/cas/missing", map[string]any{"hashes": allHashes}, &missingResp); err != nil {
		return protocol.Manifest{}, "", nil, 0, fmt.Errorf("check missing CAS blobs: %w", err)
	}

	missingSet := make(map[string]bool, len(missingResp.Missing))
	for _, h := range missingResp.Missing {
		missingSet[h] = true
	}

	uploadedCount := 0
	for _, h := range allHashes {
		if !missingSet[h] || h == manifestHash {
			continue
		}
		item, ok := localBySHA[h]
		if !ok {
			return protocol.Manifest{}, "", nil, 0, fmt.Errorf("missing CAS blob %s not available locally (pass --base-dir)", h)
		}
		if item.size > chunkThreshold {
			if err := uploadFileChunkedZstd(ctx, hc, baseURL, token, item, chunkSize); err != nil {
				return protocol.Manifest{}, "", nil, 0, err
			}
		} else {
			if err := uploadFileSingleZstd(ctx, hc, baseURL, token, item); err != nil {
				return protocol.Manifest{}, "", nil, 0, err
			}
		}
		uploadedCount++
	}

	if missingSet[manifestHash] {
		if err := uploadBytesSingleZstd(ctx, hc, baseURL, token, manifestBytes, manifestHash, "application/json"); err != nil {
			return protocol.Manifest{}, "", nil, 0, err
		}
		uploadedCount++
	}

	return manifest, manifestHash, allHashes, uploadedCount, nil
}

func uploadFileSingleZstd(ctx context.Context, hc *http.Client, baseURL, token string, blob localBlobUpload) error {
	sha, size := blob.sha256, blob.size
	f, err := blob.open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	pr, pw := io.Pipe()
	go func() {
		zw, zerr := zstd.NewWriter(pw, zstd.WithEncoderConcurrency(1))
		if zerr != nil {
			_ = pw.CloseWithError(zerr)
			return
		}
		if _, cerr := io.Copy(zw, f); cerr != nil {
			_ = zw.Close()
			_ = pw.CloseWithError(cerr)
			return
		}
		if cerr := zw.Close(); cerr != nil {
			_ = pw.CloseWithError(cerr)
			return
		}
		_ = pw.Close()
	}()

	u := strings.TrimRight(baseURL, "/") + "/api/v1/cas/blobs/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, pr)
	if err != nil {
		_ = pr.Close()
		return err
	}
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", size))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := transferClient(hc).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("upload blob %s HTTP %d: %s", sha[:12], resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func uploadBytesSingleZstd(ctx context.Context, hc *http.Client, baseURL, token string, data []byte, sha, contentType string) error {
	var comp bytes.Buffer
	zw, err := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}

	u := strings.TrimRight(baseURL, "/") + "/api/v1/cas/blobs/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(comp.Bytes()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", len(data)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := transferClient(hc).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("upload manifest blob HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func uploadFileChunkedZstd(ctx context.Context, hc *http.Client, baseURL, token string, blob localBlobUpload, chunkSize int64) error {
	targetSHA, totalSize := blob.sha256, blob.size
	initReq := protocol.InitUploadRequest{
		TargetSHA256: targetSHA,
		TotalSize:    totalSize,
		ChunkSize:    chunkSize,
		Codec:        protocol.CodecZstd,
		MediaType:    "application/octet-stream",
	}
	var upload protocol.ChunkedUpload
	if _, _, err := doJSONRequest(ctx, hc, baseURL, token, http.MethodPost, "/api/v1/cas/uploads", initReq, &upload); err != nil {
		return fmt.Errorf("init chunked upload: %w", err)
	}
	if upload.ChunkSize > 0 {
		chunkSize = upload.ChunkSize
	}
	totalChunks := upload.TotalChunks
	if totalChunks <= 0 {
		totalChunks = int((totalSize + chunkSize - 1) / chunkSize)
	}
	received := make(map[int]bool, len(upload.ReceivedChunks))
	for _, idx := range upload.ReceivedChunks {
		received[idx] = true
	}

	f, err := blob.open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, chunkSize)
	for idx := 0; idx < totalChunks; idx++ {
		if received[idx] {
			continue
		}
		offset := int64(idx) * chunkSize
		remain := totalSize - offset
		readLen := chunkSize
		if remain < readLen {
			readLen = remain
		}
		chunk := buf[:readLen]
		if _, err := io.ReadFull(io.NewSectionReader(f, offset, readLen), chunk); err != nil {
			return fmt.Errorf("read chunk %d: %w", idx, err)
		}
		csum := sha256.Sum256(chunk)
		chunkSHA := hex.EncodeToString(csum[:])

		var comp bytes.Buffer
		zw, err := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return err
		}
		if _, err := zw.Write(chunk); err != nil {
			_ = zw.Close()
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}

		putURL := fmt.Sprintf("%s/api/v1/cas/uploads/%s/chunks/%d", strings.TrimRight(baseURL, "/"), url.PathEscape(upload.UploadID), idx)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(comp.Bytes()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Encoding", "zstd")
		req.Header.Set("X-RayFlock-Chunk-SHA256", chunkSHA)
		req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", len(chunk)))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := transferClient(hc).Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			_ = resp.Body.Close()
			return fmt.Errorf("upload chunk %d HTTP %d: %s", idx, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		_ = resp.Body.Close()
	}

	commitPath := fmt.Sprintf("/api/v1/cas/uploads/%s/commit", url.PathEscape(upload.UploadID))
	if _, _, err := doJSONRequest(ctx, commitClient(hc), baseURL, token, http.MethodPost, commitPath, nil, nil); err != nil {
		return fmt.Errorf("commit chunked upload: %w", err)
	}
	return nil
}

func waitForJobCompletion(
	ctx context.Context,
	hc *http.Client,
	baseURL string,
	token string,
	jobID string,
	pollInterval time.Duration,
	onUpdate func(protocol.Job),
) (protocol.Job, []protocol.Artifact, error) {
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	var lastState protocol.JobState
	var lastPct float64 = -1

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		j, arts, err := fetchJobDetail(ctx, hc, baseURL, token, jobID)
		if err != nil {
			return protocol.Job{}, nil, err
		}
		if j.State != lastState || j.ProgressPct != lastPct {
			lastState = j.State
			lastPct = j.ProgressPct
			if onUpdate != nil {
				onUpdate(j)
			}
		}
		switch j.State {
		case protocol.JobCompleted, protocol.JobFailed, protocol.JobCanceled:
			return j, arts, nil
		}

		select {
		case <-ctx.Done():
			return j, arts, ctx.Err()
		case <-ticker.C:
		}
	}
}

func fetchJobDetail(ctx context.Context, hc *http.Client, baseURL, token, jobID string) (protocol.Job, []protocol.Artifact, error) {
	_, raw, err := doJSONRequest(ctx, hc, baseURL, token, http.MethodGet, "/api/v1/jobs/"+url.PathEscape(jobID), nil, nil)
	if err != nil {
		return protocol.Job{}, nil, err
	}
	// Support either bare Job JSON or envelope {"job": ..., "artifacts": [...]}.
	var env struct {
		Job       *protocol.Job       `json:"job"`
		Artifacts []protocol.Artifact `json:"artifacts"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && env.Job != nil && env.Job.JobID != "" {
		return *env.Job, env.Artifacts, nil
	}
	var direct protocol.Job
	if err := json.Unmarshal(raw, &direct); err != nil {
		return protocol.Job{}, nil, err
	}
	return direct, env.Artifacts, nil
}

func selectFinalArtifactName(job protocol.Job, artifacts []protocol.Artifact) string {
	for _, a := range artifacts {
		if a.Kind == protocol.ArtifactFinalOutput && a.Name != "" {
			return a.Name
		}
	}
	for _, a := range artifacts {
		if a.ArtifactID == job.FinalArtifactID && a.Name != "" {
			return a.Name
		}
	}
	if len(artifacts) > 0 && artifacts[len(artifacts)-1].Name != "" {
		return artifacts[len(artifacts)-1].Name
	}
	if job.FinalArtifactID != "" {
		return job.FinalArtifactID
	}
	switch strings.ToUpper(job.Spec.OutputFormat) {
	case "OPEN_EXR", "OPEN_EXR_MULTILAYER":
		return "final.exr"
	case "WEBP":
		return "final.webp"
	default:
		return "final.png"
	}
}

func downloadJobArtifact(ctx context.Context, hc *http.Client, baseURL, token, jobID, artifactName, destPath string) error {
	endpoint := fmt.Sprintf("%s/api/v1/jobs/%s/artifacts/%s",
		strings.TrimRight(baseURL, "/"),
		url.PathEscape(jobID),
		url.PathEscape(artifactName),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := transferClient(hc).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".rf-artifact-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	return hashFile(f)
}

func hashFile(f *os.File) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
