// SPDX-License-Identifier: Apache-2.0
package security_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repo root (go.mod) from %s", wd)
		}
		dir = parent
	}
}

func resolveBlenderBinary(t *testing.T) string {
	t.Helper()
	var candidates []string
	if envBin := strings.TrimSpace(os.Getenv("BLENDER_EXE")); envBin != "" {
		candidates = append(candidates, envBin)
	}
	candidates = append(candidates, "/Applications/Blender.app/Contents/MacOS/Blender")
	if p, err := exec.LookPath("blender"); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	if os.Getenv("RAYFLOCK_REQUIRE_BLENDER") == "1" {
		t.Fatal("RAYFLOCK_REQUIRE_BLENDER=1 but Blender binary was not found")
	}
	t.Skip("Blender binary not installed; skipping real Blender autoexec penetration test")
	return ""
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type testManagerHarness struct {
	srv        *manager.Server
	store      *store.SQLiteStore
	authSvc    *auth.Service
	adminToken string
	client     *http.Client
}

func startTestManager(t *testing.T) *testManagerHarness {
	t.Helper()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "rayflock.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	authSvc := auth.NewService(st)
	srv, err := manager.NewServer(manager.Config{
		ListenAddr:   "127.0.0.1:0",
		DataDir:      dataDir,
		InsecureHTTP: true,
		EnableMDNS:   false,
		Store:        st,
		Auth:         authSvc,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("manager.NewServer: %v", err)
	}

	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("manager.Server.Start: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = st.Close()
	})

	adminToken, err := srv.BootstrapAdminToken(ctx)
	if err != nil || adminToken == "" {
		t.Fatalf("BootstrapAdminToken: token=%q err=%v", adminToken, err)
	}

	return &testManagerHarness{
		srv:        srv,
		store:      st,
		authSvc:    authSvc,
		adminToken: adminToken,
		client:     &http.Client{Timeout: 10 * time.Second},
	}
}

func (h *testManagerHarness) doJSON(
	t *testing.T,
	method string,
	path string,
	bearer string,
	body any,
) (int, []byte, http.Header) {
	t.Helper()
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reqBody = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, h.srv.URL()+path, reqBody)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp.StatusCode, respBytes, resp.Header
}

// TestSecurityDisableAutoexecBlocksMaliciousBlend proves:
//  1. A real .blend fixture containing BOTH an embedded Text datablock (`autorun_exploit.py`,
//     `use_module = True`) AND a scripted object location Driver (`__import__('pathlib')...`)
//     genuinely executes both exploits when Blender runs with `--enable-autoexec` (positive control).
//  2. Executing that malicious .blend via RayFlock's real `worker.SubprocessBlenderExecutor`
//     (`AllowAutoexec: false`) renders cleanly AND blocks BOTH the autorun script AND the driver
//     expression (NEITHER canary file exists).
//  3. Manager `POST /api/v1/jobs` with `allow_autoexec: true` REJECTS missing signature,
//     wrong-manifest Ed25519 signature, non-admin signature, and tampered signature (HTTP 403),
//     and ACCEPTS a valid Admin Ed25519 signature over `manifest_hash` (HTTP 201).
func TestSecurityDisableAutoexecBlocksMaliciousBlend(t *testing.T) {
	blenderBin := resolveBlenderBinary(t)
	root := repoRoot(t)
	builderScript := filepath.Join(root, "blender", "security_fixtures", "build_malicious_blend.py")
	if _, err := os.Stat(builderScript); err != nil {
		t.Fatalf("missing malicious blend builder script %s: %v", builderScript, err)
	}

	tmpDir := t.TempDir()

	buildMalicious := func(name, canaryText, canaryDriver string) string {
		blendPath := filepath.Join(tmpDir, name)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(
			ctx,
			blenderBin,
			"--background",
			"--factory-startup",
			"--disable-autoexec",
			"--python-exit-code", "1",
			"--python", builderScript,
			"--",
			"--output", blendPath,
			"--canary-text", canaryText,
			"--canary-driver", canaryDriver,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("build_malicious_blend.py failed: %v\noutput:\n%s", err, string(out))
		}
		if _, err := os.Stat(canaryText); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("autorun canary unexpectedly created during fixture build: %s", canaryText)
		}
		if _, err := os.Stat(canaryDriver); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("driver canary unexpectedly created during fixture build: %s", canaryDriver)
		}
		return blendPath
	}

	// --- Step 1: Positive control (prove fixture truly triggers BOTH exploits when autoexec is enabled) ---
	ctrlCanaryText := filepath.Join(tmpDir, "canary_autorun_control.txt")
	ctrlCanaryDriver := filepath.Join(tmpDir, "canary_driver_control.txt")
	ctrlBlend := buildMalicious("malicious_control.blend", ctrlCanaryText, ctrlCanaryDriver)
	{
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(
			ctx,
			blenderBin,
			"--background",
			"--factory-startup",
			"--enable-autoexec",
			ctrlBlend,
			"--render-output", filepath.Join(tmpDir, "ctrl_out_"),
			"--render-frame", "1",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("positive control render failed: %v\n%s", err, string(out))
		}
		if _, err := os.Stat(ctrlCanaryText); err != nil {
			t.Fatalf("positive control expected Text autorun canary to be created, err=%v\n%s", err, string(out))
		}
		if _, err := os.Stat(ctrlCanaryDriver); err != nil {
			t.Fatalf("positive control expected Driver canary to be created, err=%v\n%s", err, string(out))
		}
	}

	// --- Step 2: Verify BuildBlenderArgs & ScrubChildEnv security invariants ---
	builtArgs := worker.BuildBlenderArgs("/tmp/scene.blend", "/tmp/render.py", false, []string{"--spec", "s.json"})
	joinedArgs := strings.Join(builtArgs, " ")
	for _, flag := range []string{"--background", "--factory-startup", "--disable-autoexec"} {
		if !strings.Contains(joinedArgs, flag) {
			t.Fatalf("BuildBlenderArgs(allowAutoexec=false) missing %q: %v", flag, builtArgs)
		}
	}
	scrubbed := worker.ScrubChildEnv([]string{
		"PATH=/usr/bin",
		"PYTHONPATH=/evil/py",
		"PYTHONHOME=/evil/home",
		"PYTHONSTARTUP=/evil/startup.py",
		"BLENDER_USER_SCRIPTS=/evil/scripts",
	}, nil)
	for _, kv := range scrubbed {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "BLENDER_USER_SCRIPTS":
			t.Fatalf("ScrubChildEnv failed to remove %q", kv)
		}
	}

	// --- Step 3: Render malicious .blend through real worker.SubprocessBlenderExecutor (AllowAutoexec: false) ---
	blockedCanaryText := filepath.Join(tmpDir, "canary_autorun_blocked.txt")
	blockedCanaryDriver := filepath.Join(tmpDir, "canary_driver_blocked.txt")
	blockedBlend := buildMalicious("malicious_blocked.blend", blockedCanaryText, blockedCanaryDriver)

	execWorkDir := filepath.Join(tmpDir, "exec-work")
	execOutDir := filepath.Join(tmpDir, "exec-out")
	executor := worker.NewSubprocessBlenderExecutor(worker.SubprocessExecutorConfig{
		WorkerID:      "wrk-sec-pen",
		BlenderBinary: blenderBin,
		ScriptsDir:    filepath.Join(root, "blender", "security_fixtures"),
		WorkDir:       execWorkDir,
		GraceTimeout:  2 * time.Second,
	})

	runCtx, runCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer runCancel()
	taskRes, err := executor.RunTask(runCtx, protocol.TaskExecSpec{
		Task: protocol.Task{
			TaskID:          "task-sec-autoexec",
			JobID:           "job-sec-autoexec",
			Kind:            protocol.TaskRenderFrame,
			FrameNum:        1,
			SampleStart:     0,
			SampleCount:     1,
			LeaseGeneration: 1,
		},
		Job: protocol.Job{
			JobID:          "job-sec-autoexec",
			BlenderVersion: "5.3.1",
			Engine:         protocol.EngineCycles,
			Spec: protocol.JobSpec{
				FrameStart:   1,
				FrameEnd:     1,
				FrameStep:    1,
				ResolutionX:  32,
				ResolutionY:  32,
				Samples:      1,
				OutputFormat: "PNG",
			},
		},
		SandboxDir:    execWorkDir,
		BlendPath:     blockedBlend,
		OutputDir:     execOutDir,
		BlenderBinary: blenderBin,
		DeviceBackend: "CPU",
		AllowAutoexec: false,
	}, nil)
	if err != nil {
		t.Fatalf("SubprocessBlenderExecutor.RunTask failed: %v (detail=%s)", err, taskRes.ErrorDetail)
	}
	fi, err := os.Stat(taskRes.OutputPath)
	if err != nil || fi.Size() == 0 {
		t.Fatalf("expected non-empty rendered PNG at %q, err=%v", taskRes.OutputPath, err)
	}

	if _, err := os.Stat(blockedCanaryText); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SECURITY BREACH: embedded Text autorun canary was created at %s!", blockedCanaryText)
	}
	if _, err := os.Stat(blockedCanaryDriver); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SECURITY BREACH: scripted Driver canary was created at %s!", blockedCanaryDriver)
	}

	// Also verify production blender/runtime/render_frame.py with --disable-autoexec directly.
	prodOutDir := filepath.Join(tmpDir, "prod-out")
	if err := os.MkdirAll(prodOutDir, 0o755); err != nil {
		t.Fatalf("mkdir prodOutDir: %v", err)
	}
	prodSpecPath := filepath.Join(prodOutDir, "spec.json")
	prodSpecJSON, err := json.Marshal(map[string]any{
		"blend_path":     blockedBlend,
		"output_dir":     prodOutDir,
		"device_backend": "CPU",
		"engine":         "CYCLES",
		"frame_num":      1,
		"samples":        1,
		"resolution_x":   32,
		"resolution_y":   32,
		"output_format":  "PNG",
		"denoise_policy": "RAW_ONLY",
	})
	if err != nil {
		t.Fatalf("marshal prod spec: %v", err)
	}
	if err := os.WriteFile(prodSpecPath, prodSpecJSON, 0o600); err != nil {
		t.Fatalf("write prod spec: %v", err)
	}
	prodScript := filepath.Join(root, "blender", "runtime", "render_frame.py")
	prodArgs := worker.BuildBlenderArgs(blockedBlend, prodScript, false, []string{prodSpecPath})
	prodCtx, prodCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer prodCancel()
	prodOut, err := exec.CommandContext(prodCtx, blenderBin, prodArgs...).CombinedOutput()
	if err != nil {
		t.Fatalf("production render_frame.py failed: %v\n%s", err, string(prodOut))
	}
	if _, err := os.Stat(blockedCanaryText); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SECURITY BREACH (prod render_frame.py): autorun canary created at %s!", blockedCanaryText)
	}
	if _, err := os.Stat(blockedCanaryDriver); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SECURITY BREACH (prod render_frame.py): driver canary created at %s!", blockedCanaryDriver)
	}

	// --- Step 4: Manager POST /api/v1/jobs Ed25519 Autoexec Grant Gate ---
	h := startTestManager(t)
	ctx := context.Background()

	adminPub, adminPriv, err := auth.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair admin: %v", err)
	}
	if _, _, err := h.authSvc.MintTokenWithPubKey(
		ctx,
		protocol.RoleAdmin,
		"sec-admin-signer",
		[]string{"*"},
		0,
		false,
		adminPub,
	); err != nil {
		t.Fatalf("MintTokenWithPubKey admin: %v", err)
	}

	clientPub, clientPriv, err := auth.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair client: %v", err)
	}
	clientToken, _, err := h.authSvc.MintTokenWithPubKey(
		ctx,
		protocol.RoleClient,
		"sec-client-signer",
		[]string{"jobs:*"},
		0,
		false,
		clientPub,
	)
	if err != nil {
		t.Fatalf("MintTokenWithPubKey client: %v", err)
	}

	sceneBlob := []byte("BLENDER-autoexec-pen-fixture")
	sceneBlobHash := sha256Hex(sceneBlob)
	if _, err := h.srv.CAS().PutStream(
		ctx,
		sceneBlobHash,
		int64(len(sceneBlob)),
		protocol.CodecIdentity,
		bytes.NewReader(sceneBlob),
	); err != nil {
		t.Fatalf("CAS PutStream scene blob: %v", err)
	}
	manifestPayload, err := json.Marshal(protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "scene.blend",
		BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "scene.blend", SHA256: sceneBlobHash, SizeBytes: int64(len(sceneBlob)), Category: "blend"},
		},
	})
	if err != nil {
		t.Fatalf("marshal autoexec manifest: %v", err)
	}
	manifestHash := sha256Hex(manifestPayload)
	if _, err := h.srv.CAS().PutStream(
		ctx,
		manifestHash,
		int64(len(manifestPayload)),
		protocol.CodecIdentity,
		bytes.NewReader(manifestPayload),
	); err != nil {
		t.Fatalf("CAS PutStream manifest: %v", err)
	}
	wrongManifestHash := sha256Hex([]byte("manifest-v2-different"))

	baseJobReq := func(sig []byte, signerID string) protocol.CreateJobRequest {
		return protocol.CreateJobRequest{
			Name:             "autoexec-pen-job",
			Mode:             protocol.JobModeStillSingle,
			Engine:           protocol.EngineCycles,
			FidelityTier:     protocol.FidelityVisual,
			FinalizerProfile: protocol.FinalizerNative,
			Priority:         50,
			BlenderVersion:   "5.3.1",
			ManifestHash:     manifestHash,
			AllowAutoexec:    true,
			AutoexecGrantSig: sig,
			AutoexecSignerID: signerID,
			Spec: protocol.JobSpec{
				FrameStart:   1,
				FrameEnd:     1,
				FrameStep:    1,
				ResolutionX:  64,
				ResolutionY:  64,
				Samples:      4,
				OutputFormat: "PNG",
			},
		}
	}

	// 4a. Missing signature -> 403 Forbidden
	code, body, _ := h.doJSON(t, http.MethodPost, "/api/v1/jobs", clientToken, baseJobReq(nil, ""))
	if code != http.StatusForbidden {
		t.Fatalf("missing autoexec sig: got HTTP %d, want 403 (%s)", code, string(body))
	}

	// 4b. Wrong-manifest Admin Ed25519 signature -> 403 Forbidden
	wrongSig := auth.SignAutoexecGrant(adminPriv, wrongManifestHash)
	code, body, _ = h.doJSON(t, http.MethodPost, "/api/v1/jobs", clientToken, baseJobReq(wrongSig, "sec-admin-signer"))
	if code != http.StatusForbidden {
		t.Fatalf("wrong-manifest autoexec sig: got HTTP %d, want 403 (%s)", code, string(body))
	}

	// 4c. Non-admin (client role) Ed25519 signature -> 403 Forbidden
	clientSig := auth.SignAutoexecGrant(clientPriv, manifestHash)
	code, body, _ = h.doJSON(t, http.MethodPost, "/api/v1/jobs", clientToken, baseJobReq(clientSig, "sec-client-signer"))
	if code != http.StatusForbidden {
		t.Fatalf("non-admin autoexec sig: got HTTP %d, want 403 (%s)", code, string(body))
	}

	// 4d. Tampered Admin signature -> 403 Forbidden
	validSig := auth.SignAutoexecGrant(adminPriv, manifestHash)
	tamperedSig := append([]byte(nil), validSig...)
	tamperedSig[0] ^= 0xff
	code, body, _ = h.doJSON(t, http.MethodPost, "/api/v1/jobs", clientToken, baseJobReq(tamperedSig, "sec-admin-signer"))
	if code != http.StatusForbidden {
		t.Fatalf("tampered autoexec sig: got HTTP %d, want 403 (%s)", code, string(body))
	}

	// 4e. Valid Admin Ed25519 signature over exact manifest_hash -> 201 Created
	code, body, _ = h.doJSON(t, http.MethodPost, "/api/v1/jobs", clientToken, baseJobReq(validSig, "sec-admin-signer"))
	if code != http.StatusCreated {
		t.Fatalf("valid admin autoexec sig: got HTTP %d, want 201 (%s)", code, string(body))
	}
	var created protocol.Job
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode created job: %v", err)
	}
	if !created.AllowAutoexec {
		t.Fatalf("expected created job to have allow_autoexec=true")
	}
}

// TestSecurityPathTraversalAndCaseCollisionBlocked proves every path-traversal,
// Windows device name, backslash/drive-letter, null-byte, and case-collision attack
// is rejected across:
//  1. protocol.SanitizeVirtualPath
//  2. protocol.ValidateManifest
//  3. cas.FSStore.MaterializeSandbox (proving ZERO files written outside sandboxDir)
//  4. Manager HTTP POST /api/v1/jobs (HTTP 400 Bad Request)
func TestSecurityPathTraversalAndCaseCollisionBlocked(t *testing.T) {
	traversalPaths := []string{
		"../escape.blend",
		"a/../../etc/passwd",
		`..\win.ini`,
		"C:/Windows/win.ini",
		"/etc/passwd",
		"CON.png",
		"cas/NUL",
		"textures/evil\x00.png",
		"~/secret.blend",
		"sub/COM1.exr",
		"dir/LPT9",
		"trailing_dot.",
		"trailing_space ",
	}

	// Layer 1: protocol.SanitizeVirtualPath
	for _, p := range traversalPaths {
		if clean, err := protocol.SanitizeVirtualPath(p); err == nil {
			t.Fatalf("SanitizeVirtualPath(%q) unexpectedly succeeded -> %q", p, clean)
		} else if !errors.Is(err, protocol.ErrInvalidPath) {
			t.Fatalf("SanitizeVirtualPath(%q): expected ErrInvalidPath, got %v", p, err)
		}
	}

	blendData := []byte("BLENDER-v503-fake-blend")
	texData1 := []byte("PNG-fake-albedo-upper")
	texData2 := []byte("PNG-fake-albedo-lower")
	blendSHA := sha256Hex(blendData)
	texSHA1 := sha256Hex(texData1)
	texSHA2 := sha256Hex(texData2)

	// Layer 2: protocol.ValidateManifest (bad entry paths + bad main path + case collisions)
	for _, bad := range traversalPaths {
		mEntry := protocol.Manifest{
			SchemaVersion:  1,
			MainBlendPath:  "scene.blend",
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
				{VirtualPath: bad, SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
			},
		}
		if err := protocol.ValidateManifest(mEntry); err == nil {
			t.Fatalf("ValidateManifest accepted malicious entry path %q", bad)
		}

		mMain := protocol.Manifest{
			SchemaVersion:  1,
			MainBlendPath:  bad,
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: bad, SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
			},
		}
		if err := protocol.ValidateManifest(mMain); err == nil {
			t.Fatalf("ValidateManifest accepted malicious main_blend_path %q", bad)
		}
	}

	caseCollisionManifests := []protocol.Manifest{
		{
			SchemaVersion:  1,
			MainBlendPath:  "scene.blend",
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
				{VirtualPath: "Albedo.png", SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
				{VirtualPath: "albedo.png", SHA256: texSHA2, SizeBytes: int64(len(texData2)), Category: "image"},
			},
		},
		{
			SchemaVersion:  1,
			MainBlendPath:  "scene.blend",
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
				{VirtualPath: "Textures/Normal.exr", SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
				{VirtualPath: "textures/NORMAL.exr", SHA256: texSHA2, SizeBytes: int64(len(texData2)), Category: "image"},
			},
		},
	}
	for i, cm := range caseCollisionManifests {
		err := protocol.ValidateManifest(cm)
		if !errors.Is(err, protocol.ErrPathCaseCollision) {
			t.Fatalf("case collision manifest[%d]: got %v, want ErrPathCaseCollision", i, err)
		}
	}

	// Layer 3: cas.FSStore.MaterializeSandbox (prove ZERO files ever written outside sandboxDir)
	casDir := t.TempDir()
	st, err := store.Open(filepath.Join(casDir, "cas.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	fsStore, err := cas.New(cas.Config{RootDir: filepath.Join(casDir, "blobs")}, st)
	if err != nil {
		t.Fatalf("cas.New: %v", err)
	}
	ctx := context.Background()
	for _, blob := range []struct {
		sha  string
		data []byte
	}{
		{blendSHA, blendData},
		{texSHA1, texData1},
		{texSHA2, texData2},
	} {
		if _, err := fsStore.PutStream(ctx, blob.sha, int64(len(blob.data)), protocol.CodecIdentity, bytes.NewReader(blob.data)); err != nil {
			t.Fatalf("PutStream %s: %v", blob.sha, err)
		}
	}

	outerDir := t.TempDir()
	sandboxDir := filepath.Join(outerDir, "nested", "sandbox")

	for _, bad := range traversalPaths {
		m := protocol.Manifest{
			SchemaVersion:  1,
			MainBlendPath:  "scene.blend",
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
				{VirtualPath: bad, SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
			},
		}
		if _, err := fsStore.MaterializeSandbox(ctx, m, sandboxDir, nil); err == nil {
			t.Fatalf("MaterializeSandbox succeeded for malicious path %q", bad)
		}
	}
	for i, cm := range caseCollisionManifests {
		if _, err := fsStore.MaterializeSandbox(ctx, cm, sandboxDir, nil); err == nil {
			t.Fatalf("MaterializeSandbox succeeded for case collision manifest[%d]", i)
		}
	}

	// Reserved .rayflock_tx collision must also be rejected.
	reservedManifest := protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "scene.blend",
		BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
			{VirtualPath: ".rayflock_tx/poison.tx", SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
		},
	}
	if _, err := fsStore.MaterializeSandbox(ctx, reservedManifest, sandboxDir, nil); err == nil {
		t.Fatalf("MaterializeSandbox succeeded for reserved .rayflock_tx collision")
	}

	// Verify ZERO files exist anywhere in outerDir after all rejected materialization attempts.
	var stray []string
	if walkErr := filepath.Walk(outerDir, func(p string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if p != outerDir {
			stray = append(stray, p)
		}
		return nil
	}); walkErr != nil {
		t.Fatalf("walk outerDir: %v", walkErr)
	}
	if len(stray) > 0 {
		t.Fatalf("SECURITY BREACH: rejected MaterializeSandbox wrote files outside sandboxDir: %v", stray)
	}

	// Layer 4: Manager HTTP POST /api/v1/jobs rejects traversal and case collisions with HTTP 400.
	h := startTestManager(t)
	submitWithManifest := func(m protocol.Manifest) (int, []byte) {
		mBytes, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		req := protocol.CreateJobRequest{
			Name:             "path-attack-job",
			Mode:             protocol.JobModeStillSingle,
			Engine:           protocol.EngineCycles,
			FidelityTier:     protocol.FidelityVisual,
			FinalizerProfile: protocol.FinalizerNative,
			Priority:         50,
			BlenderVersion:   "5.3.1",
			ManifestHash:     sha256Hex(mBytes),
			Spec: protocol.JobSpec{
				FrameStart:   1,
				FrameEnd:     1,
				FrameStep:    1,
				ResolutionX:  64,
				ResolutionY:  64,
				Samples:      4,
				OutputFormat: "PNG",
				Manifest:     &m,
			},
		}
		code, resp, _ := h.doJSON(t, http.MethodPost, "/api/v1/jobs", h.adminToken, req)
		return code, resp
	}

	for _, bad := range traversalPaths {
		m := protocol.Manifest{
			SchemaVersion:  1,
			MainBlendPath:  "scene.blend",
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
				{VirtualPath: bad, SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
			},
		}
		code, resp := submitWithManifest(m)
		if code != http.StatusBadRequest {
			t.Fatalf("POST /api/v1/jobs with path %q: got HTTP %d, want 400 (%s)", bad, code, string(resp))
		}
	}
	for i, cm := range caseCollisionManifests {
		code, resp := submitWithManifest(cm)
		if code != http.StatusBadRequest {
			t.Fatalf("POST /api/v1/jobs with case collision[%d]: got HTTP %d, want 400 (%s)", i, code, string(resp))
		}
	}

	// Also prove a malicious manifest stored directly in CAS (no inline spec.manifest)
	// is rejected by authoritative CAS resolution with HTTP 400.
	casEvil := protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "scene.blend",
		BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "scene.blend", SHA256: blendSHA, SizeBytes: int64(len(blendData)), Category: "blend"},
			{VirtualPath: "../cas-escape.png", SHA256: texSHA1, SizeBytes: int64(len(texData1)), Category: "image"},
		},
	}
	casEvilBytes, err := json.Marshal(casEvil)
	if err != nil {
		t.Fatalf("marshal casEvil: %v", err)
	}
	casEvilHash := sha256Hex(casEvilBytes)
	if _, err := h.srv.CAS().PutStream(ctx, casEvilHash, int64(len(casEvilBytes)), protocol.CodecIdentity, bytes.NewReader(casEvilBytes)); err != nil {
		t.Fatalf("CAS PutStream casEvil: %v", err)
	}
	codeEvil, respEvil, _ := h.doJSON(t, http.MethodPost, "/api/v1/jobs", h.adminToken, protocol.CreateJobRequest{
		Name:             "cas-traversal-attack",
		Mode:             protocol.JobModeStillSingle,
		Engine:           protocol.EngineCycles,
		FidelityTier:     protocol.FidelityVisual,
		FinalizerProfile: protocol.FinalizerNative,
		Priority:         50,
		BlenderVersion:   "5.3.1",
		ManifestHash:     casEvilHash,
		Spec: protocol.JobSpec{
			FrameStart:   1,
			FrameEnd:     1,
			FrameStep:    1,
			ResolutionX:  64,
			ResolutionY:  64,
			Samples:      4,
			OutputFormat: "PNG",
		},
	})
	if codeEvil != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/jobs with CAS-stored traversal manifest: got HTTP %d, want 400 (%s)", codeEvil, string(respEvil))
	}
}

// TestSecurityZombieProcessZeroLeak proves that canceling a supervised child process
// which spawns a grandchild (`sleep 60`) completely terminates BOTH child AND grandchild
// within <1.5s with ZERO zombies or orphaned descendants.
func TestSecurityZombieProcessZeroLeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX syscall.Kill process-group verification runs on Unix/macOS")
	}

	cases := []struct {
		name   string
		script string
	}{
		{
			name:   "NormalShellAndGrandchild",
			script: `sleep 60 & echo $!; wait`,
		},
		{
			name:   "SigtermTrappedShellAndGrandchild",
			script: `trap '' TERM; sleep 60 & echo $!; wait`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cmd := exec.Command("/bin/sh", "-c", tc.script)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}

			sp, err := worker.StartSupervisedCommand(ctx, cmd, worker.ProcessSupervisionOpts{
				GraceTimeout:   250 * time.Millisecond,
				PreventSleep:   false,
				ScrubPythonEnv: true,
			})
			if err != nil {
				t.Fatalf("StartSupervisedCommand: %v", err)
			}
			defer func() { _ = sp.Close() }()

			buf := make([]byte, 64)
			n, err := stdout.Read(buf)
			if err != nil {
				t.Fatalf("read grandchild pid: %v", err)
			}
			grandchildPID, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
			if err != nil || grandchildPID <= 0 {
				t.Fatalf("parse grandchild pid %q: %v", string(buf[:n]), err)
			}
			childPID := sp.PID()
			if childPID <= 0 {
				t.Fatalf("invalid child pid: %d", childPID)
			}

			if err := syscall.Kill(childPID, 0); err != nil {
				t.Fatalf("expected child PID %d alive before cancel, err=%v", childPID, err)
			}
			if err := syscall.Kill(grandchildPID, 0); err != nil {
				t.Fatalf("expected grandchild PID %d alive before cancel, err=%v", grandchildPID, err)
			}

			// Let both processes run for 200ms, then cancel context.
			time.Sleep(200 * time.Millisecond)
			cancelAt := time.Now()
			cancel()

			_, _ = io.Copy(io.Discard, stdout)
			_ = sp.Wait()

			deadline := cancelAt.Add(1500 * time.Millisecond)
			for {
				childErr := syscall.Kill(childPID, 0)
				grandErr := syscall.Kill(grandchildPID, 0)
				if errors.Is(childErr, syscall.ESRCH) && errors.Is(grandErr, syscall.ESRCH) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf(
						"ZOMBIE/ORPHAN LEAK after %v: child(%d) err=%v, grandchild(%d) err=%v",
						time.Since(cancelAt),
						childPID,
						childErr,
						grandchildPID,
						grandErr,
					)
				}
				time.Sleep(20 * time.Millisecond)
			}

			elapsed := time.Since(cancelAt)
			if elapsed >= 1500*time.Millisecond {
				t.Fatalf("termination exceeded 1.5s budget: %v", elapsed)
			}
		})
	}
}

// TestSecurityAuthRBACAndDoctorRedaction verifies:
//  1. Unauthenticated requests -> 401 Unauthorized.
//  2. Wrong-role requests (client -> admin, worker -> client/admin) -> 403 Forbidden.
//  3. Revoked bearer tokens -> immediately 401 Unauthorized.
//  4. Single-use join tokens & 6-digit pairing PINs -> replay returns 401 Unauthorized.
//  5. GET /api/v1/diagnostics/bundle decompressed tar.gz contains ZERO rf_adm_, rf_wrk_,
//     rf_cli_, rf_join_, rf_ipc_, or private key material anywhere.
func TestSecurityAuthRBACAndDoctorRedaction(t *testing.T) {
	h := startTestManager(t)
	ctx := context.Background()

	// Seed a worker record so policy endpoints evaluate RBAC rather than 404.
	if err := h.store.UpsertWorker(ctx, protocol.WorkerRecord{
		WorkerID:    "wrk-rbac-01",
		Hostname:    "blackwell-lab",
		OS:          "linux",
		Arch:        "amd64",
		SessionType: "headless_systemd",
		Status:      protocol.WorkerReady,
		BlenderRuntimes: []protocol.BlenderRuntimeInfo{
			{Version: "5.3.1", BinaryPath: "/Users/secretuser/Apps/Blender/blender"},
		},
		SharedMounts: map[string]string{
			"\\\\nas\\studio": "/Users/secretuser/mnt/studio",
		},
		LastHeartbeatAt: time.Now().UTC(),
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertWorker: %v", err)
	}

	type tokenCreateResp struct {
		Token       string                   `json:"token"`
		PIN         string                   `json:"pin"`
		PairingCode string                   `json:"pairing_code"`
		Record      protocol.AuthTokenRecord `json:"record"`
	}

	mintViaAPI := func(role protocol.Role, subject string) tokenCreateResp {
		code, body, _ := h.doJSON(t, http.MethodPost, "/api/v1/tokens", h.adminToken, map[string]any{
			"role":       role,
			"subject_id": subject,
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/v1/tokens (%s): HTTP %d (%s)", role, code, string(body))
		}
		var out tokenCreateResp
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode tokenCreateResp: %v", err)
		}
		return out
	}

	clientResp := mintViaAPI(protocol.RoleClient, "artist-client")
	revokeResp := mintViaAPI(protocol.RoleClient, "revoked-client")
	joinResp1 := mintViaAPI(protocol.RoleJoin, "join-worker-1")
	joinResp2 := mintViaAPI(protocol.RoleJoin, "join-worker-2")

	// Exchange joinResp1 once to obtain a real rf_wrk_ token.
	code, joinBody, _ := h.doJSON(t, http.MethodPost, "/api/v1/nodes/join", "", map[string]any{
		"join_token": joinResp1.Token,
		"worker_id":  "wrk-joined-1",
		"hostname":   "workstation-01",
	})
	if code != http.StatusOK {
		t.Fatalf("first join_token exchange: got HTTP %d, want 200 (%s)", code, string(joinBody))
	}
	var joined struct {
		WorkerToken string `json:"worker_token"`
	}
	if err := json.Unmarshal(joinBody, &joined); err != nil || !strings.HasPrefix(joined.WorkerToken, protocol.TokenPrefixWorker) {
		t.Fatalf("invalid worker_token response: %s", string(joinBody))
	}
	workerToken := joined.WorkerToken

	// 1. Unauthenticated requests -> 401
	t.Run("Unauthenticated401", func(t *testing.T) {
		endpoints := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/api/v1/nodes", nil},
			{http.MethodGet, "/api/v1/jobs", nil},
			{http.MethodGet, "/api/v1/tokens", nil},
			{http.MethodGet, "/api/v1/diagnostics/bundle", nil},
			{http.MethodPost, "/api/v1/jobs", map[string]any{"name": "unauth"}},
			{http.MethodPut, "/api/v1/nodes/wrk-rbac-01/policy", map[string]any{"local_override_mode": "drain"}},
		}
		for _, ep := range endpoints {
			c, b, _ := h.doJSON(t, ep.method, ep.path, "", ep.body)
			if c != http.StatusUnauthorized {
				t.Fatalf("unauth %s %s: got HTTP %d, want 401 (%s)", ep.method, ep.path, c, string(b))
			}
			cBad, bBad, _ := h.doJSON(t, ep.method, ep.path, "rf_adm_forgedinvalidsecret123456", ep.body)
			if cBad != http.StatusUnauthorized {
				t.Fatalf("forged token %s %s: got HTTP %d, want 401 (%s)", ep.method, ep.path, cBad, string(bBad))
			}
		}
	})

	// 2. Wrong-role RBAC -> 403
	t.Run("WrongRole403", func(t *testing.T) {
		// Client attempting Admin-only endpoints
		clientForbidden := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/api/v1/tokens", nil},
			{http.MethodPost, "/api/v1/tokens", map[string]any{"role": "admin", "subject_id": "privesc"}},
			{http.MethodDelete, "/api/v1/tokens/" + clientResp.Record.TokenID, nil},
			{http.MethodPut, "/api/v1/nodes/wrk-rbac-01/policy", map[string]any{"local_override_mode": "force_paused"}},
		}
		for _, ep := range clientForbidden {
			c, b, _ := h.doJSON(t, ep.method, ep.path, clientResp.Token, ep.body)
			if c != http.StatusForbidden {
				t.Fatalf("client %s %s: got HTTP %d, want 403 (%s)", ep.method, ep.path, c, string(b))
			}
		}

		// Worker attempting Client/Admin control-plane endpoints
		workerForbidden := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/api/v1/nodes", nil},
			{http.MethodGet, "/api/v1/jobs", nil},
			{http.MethodGet, "/api/v1/tokens", nil},
			{http.MethodGet, "/api/v1/diagnostics/bundle", nil},
			{http.MethodPost, "/api/v1/jobs", map[string]any{"name": "worker-privesc"}},
			{http.MethodPut, "/api/v1/nodes/wrk-rbac-01/policy", map[string]any{"local_override_mode": "drain"}},
		}
		for _, ep := range workerForbidden {
			c, b, _ := h.doJSON(t, ep.method, ep.path, workerToken, ep.body)
			if c != http.StatusForbidden {
				t.Fatalf("worker %s %s: got HTTP %d, want 403 (%s)", ep.method, ep.path, c, string(b))
			}
		}
	})

	// 3. Revoked token -> 401
	t.Run("RevokedToken401", func(t *testing.T) {
		cOK, bOK, _ := h.doJSON(t, http.MethodGet, "/api/v1/nodes", revokeResp.Token, nil)
		if cOK != http.StatusOK {
			t.Fatalf("pre-revoke GET /api/v1/nodes: got HTTP %d, want 200 (%s)", cOK, string(bOK))
		}
		cDel, bDel, _ := h.doJSON(t, http.MethodDelete, "/api/v1/tokens/"+revokeResp.Record.TokenID, h.adminToken, nil)
		if cDel != http.StatusNoContent {
			t.Fatalf("DELETE /api/v1/tokens: got HTTP %d, want 204 (%s)", cDel, string(bDel))
		}
		cAfter, bAfter, _ := h.doJSON(t, http.MethodGet, "/api/v1/nodes", revokeResp.Token, nil)
		if cAfter != http.StatusUnauthorized {
			t.Fatalf("post-revoke GET /api/v1/nodes: got HTTP %d, want 401 (%s)", cAfter, string(bAfter))
		}
	})

	// 4. Single-use join token & PIN replay -> 401
	t.Run("SingleUseJoinTokenReplay401", func(t *testing.T) {
		// Replay already-consumed joinResp1.Token
		cReplay, bReplay, _ := h.doJSON(t, http.MethodPost, "/api/v1/nodes/join", "", map[string]any{
			"join_token": joinResp1.Token,
			"worker_id":  "wrk-replay-attacker",
		})
		if cReplay != http.StatusUnauthorized {
			t.Fatalf("join_token replay: got HTTP %d, want 401 (%s)", cReplay, string(bReplay))
		}

		// Consume joinResp2 via 6-digit PIN once, then replay PIN
		cPin1, bPin1, _ := h.doJSON(t, http.MethodPost, "/api/v1/nodes/join", "", map[string]any{
			"pin":       joinResp2.PIN,
			"worker_id": "wrk-pin-legit",
		})
		if cPin1 != http.StatusOK {
			t.Fatalf("first PIN exchange: got HTTP %d, want 200 (%s)", cPin1, string(bPin1))
		}
		cPinReplay, bPinReplay, _ := h.doJSON(t, http.MethodPost, "/api/v1/nodes/join", "", map[string]any{
			"pin":       joinResp2.PIN,
			"worker_id": "wrk-pin-attacker",
		})
		if cPinReplay != http.StatusUnauthorized {
			t.Fatalf("PIN replay: got HTTP %d, want 401 (%s)", cPinReplay, string(bPinReplay))
		}
	})

	// 5. Diagnostics bundle redaction (/api/v1/diagnostics/bundle)
	t.Run("DoctorBundleRedaction", func(t *testing.T) {
		_, privKey, err := auth.GenerateEd25519Keypair()
		if err != nil {
			t.Fatalf("GenerateEd25519Keypair: %v", err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(privKey)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
		}
		pemBlock := string(pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: pkcs8,
		}))
		// Grab a unique inner body substring of the private key PEM to prove raw key bytes are stripped.
		pemLines := strings.Split(strings.TrimSpace(pemBlock), "\n")
		privKeyBodyLine := pemLines[1]

		probeBlend := []byte("BLENDER-doctor-redaction-probe")
		probeBlendHash := sha256Hex(probeBlend)
		if _, err := h.srv.CAS().PutStream(
			ctx,
			probeBlendHash,
			int64(len(probeBlend)),
			protocol.CodecIdentity,
			bytes.NewReader(probeBlend),
		); err != nil {
			t.Fatalf("CAS PutStream probe blend: %v", err)
		}
		probeManifest, err := json.Marshal(protocol.Manifest{
			SchemaVersion:  1,
			MainBlendPath:  "probe.blend",
			BlenderVersion: "5.3.1",
			Entries: []protocol.ManifestEntry{
				{VirtualPath: "probe.blend", SHA256: probeBlendHash, SizeBytes: int64(len(probeBlend)), Category: "blend"},
			},
		})
		if err != nil {
			t.Fatalf("marshal probe manifest: %v", err)
		}
		probeManifestHash := sha256Hex(probeManifest)
		if _, err := h.srv.CAS().PutStream(
			ctx,
			probeManifestHash,
			int64(len(probeManifest)),
			protocol.CodecIdentity,
			bytes.NewReader(probeManifest),
		); err != nil {
			t.Fatalf("CAS PutStream probe manifest: %v", err)
		}

		// Plant sensitive tokens, headers, private key PEM, and home paths in job tags & audit events.
		jobReq := protocol.CreateJobRequest{
			Name:             "doctor-redaction-probe",
			Mode:             protocol.JobModeStillSingle,
			Engine:           protocol.EngineCycles,
			FidelityTier:     protocol.FidelityVisual,
			FinalizerProfile: protocol.FinalizerNative,
			Priority:         50,
			BlenderVersion:   "5.3.1",
			ManifestHash:     probeManifestHash,
			Spec: protocol.JobSpec{
				FrameStart:   1,
				FrameEnd:     1,
				FrameStep:    1,
				ResolutionX:  64,
				ResolutionY:  64,
				Samples:      2,
				OutputFormat: "PNG",
				Tags: map[string]string{
					"token":   h.adminToken,
					"secret":  workerToken,
					"leakage": fmt.Sprintf("adm=%s wrk=%s cli=%s join=%s key=%s path=/Users/secretuser/file.blend", h.adminToken, workerToken, clientResp.Token, joinResp1.Token, pemBlock),
				},
			},
		}
		cJob, bJob, _ := h.doJSON(t, http.MethodPost, "/api/v1/jobs", h.adminToken, jobReq)
		if cJob != http.StatusCreated {
			t.Fatalf("create redaction probe job: HTTP %d (%s)", cJob, string(bJob))
		}

		baitPayload, err := json.Marshal(map[string]any{
			"authorization": "Bearer " + h.adminToken,
			"private_key":   pemBlock,
			"raw_log": fmt.Sprintf(
				"Authorization: Bearer %s | %s | %s | %s | %s | %s",
				h.adminToken,
				workerToken,
				clientResp.Token,
				joinResp1.Token,
				"rf_ipc_localcompanionsupersecret99",
				pemBlock,
			),
		})
		if err != nil {
			t.Fatalf("marshal bait audit payload: %v", err)
		}
		if err := h.store.AppendAuditEvent(ctx, protocol.AuditEvent{
			EntityType: "security_probe",
			EntityID:   "probe-" + clientResp.Token,
			EventType:  "bait_secret_log",
			Payload:    baitPayload,
			CreatedAt:  time.Now().UTC(),
		}); err != nil {
			t.Fatalf("AppendAuditEvent: %v", err)
		}

		code, gzBytes, hdr := h.doJSON(t, http.MethodGet, "/api/v1/diagnostics/bundle", h.adminToken, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /api/v1/diagnostics/bundle: got HTTP %d, want 200 (%s)", code, string(gzBytes))
		}
		if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "gzip") {
			t.Fatalf("expected gzip Content-Type, got %q", ct)
		}

		gzr, err := gzip.NewReader(bytes.NewReader(gzBytes))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer func() { _ = gzr.Close() }()

		tr := tar.NewReader(gzr)
		files := make(map[string]string)
		for {
			th, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("tar.Next: %v", err)
			}
			content, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read tar entry %s: %v", th.Name, err)
			}
			// Every bundled JSON file must remain valid JSON after redaction.
			if strings.HasSuffix(th.Name, ".json") && !json.Valid(content) {
				t.Fatalf("diagnostics archive entry %s is not valid JSON after redaction:\n%s", th.Name, string(content))
			}
			files[th.Name] = string(content)
		}

		for _, required := range []string{"summary.json", "workers.json", "jobs.json", "audit_events.json", "runtime.json"} {
			if _, ok := files[required]; !ok {
				t.Fatalf("diagnostics archive missing %s (present: %v)", required, files)
			}
		}

		forbiddenSubstrings := []string{
			protocol.TokenPrefixAdmin,
			protocol.TokenPrefixWorker,
			protocol.TokenPrefixClient,
			protocol.TokenPrefixJoin,
			"rf_ipc_",
			"BEGIN PRIVATE KEY",
			"END PRIVATE KEY",
			"BEGIN EC PRIVATE KEY",
			"BEGIN RSA PRIVATE KEY",
			privKeyBodyLine,
			strings.TrimPrefix(h.adminToken, protocol.TokenPrefixAdmin),
			strings.TrimPrefix(workerToken, protocol.TokenPrefixWorker),
			strings.TrimPrefix(clientResp.Token, protocol.TokenPrefixClient),
			strings.TrimPrefix(joinResp1.Token, protocol.TokenPrefixJoin),
			"/Users/secretuser",
		}

		for name, content := range files {
			for _, secret := range forbiddenSubstrings {
				if secret != "" && strings.Contains(content, secret) {
					t.Fatalf("SECURITY BREACH: diagnostics archive %s leaked forbidden secret %q", name, secret)
				}
			}
		}
	})
}
