// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/companion"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

// Exercise the default Scheduler and SQLite store across the MERGING transition
// without opening TCP listeners or relying on simulated HTTP responses.
func TestNativeMergeAndLiveSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	srv, err := NewServer(Config{DataDir: t.TempDir(), SchedulerInterval: 15 * time.Millisecond})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var group sync.WaitGroup
	defer func() {
		cancel()
		group.Wait()
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	ts := httptest.NewTestServer(t, srv.Handler())
	hc := ts.Client()
	group.Go(func() { _ = srv.scheduler.RunLoop(ctx) })
	for _, id := range []string{"mac", "rtx"} {
		profile := worker.ProfileBlackwell24GB
		if id == "mac" {
			profile = worker.ProfileMacStudio64GB
		}
		exec := worker.NewMockBlenderExecutor(worker.MockExecutorConfig{
			WorkerID: id, Profile: profile, TaskLatency: 12 * time.Millisecond,
			ProgressiveSteps: 2, SimulatedPeakVRAMMB: 4096,
		})
		token, _, err := srv.auth.(tokenMinter).MintToken(ctx, protocol.RoleWorker, id, defaultScopesForRole(protocol.RoleWorker), 0, false)
		if err != nil {
			t.Fatal(err)
		}
		agent, err := worker.NewWorkerAgent(worker.WorkerAgentConfig{
			WorkerID: id, ManagerURL: ts.URL, BearerToken: token,
			CacheDir: t.TempDir(), Executor: exec, HTTPClient: hc,
			HeartbeatInterval: 500 * time.Millisecond,
			IdleSecondsFunc:   func(context.Context) int { return 999 },
			OnBatteryFunc:     func(context.Context) bool { return false },
			UMAPressureFunc:   func(context.Context) worker.UMAPressure { return worker.UMAPressureNormal },
		})
		if err != nil {
			t.Fatal(err)
		}
		group.Go(func() { _ = agent.Run(ctx) })
	}
	for {
		ready, err := srv.store.ListWorkers(ctx, protocol.WorkerFilter{OnlyReady: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(ready) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	token, _, err := srv.auth.(tokenMinter).MintToken(ctx, protocol.RoleClient, "artist", defaultScopesForRole(protocol.RoleClient), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	c, err := companion.NewCompanionServer(companion.Config{
		ManagerURL: ts.URL, ManagerToken: token, HTTPClient: hc, FrameCacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	blend, _ := testutil.WriteTempFile(t, t.TempDir(), "main.blend", []byte("BLENDER-v503"))
	upload, err := c.UploadManifest(ctx, companion.UploadManifestRequest{
		MainBlendPath: "main.blend", BlenderVersion: "5.3.1",
		Files: []companion.LocalAssetFile{{VirtualPath: "main.blend", LocalPath: blend, Category: "blend"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := srv.scheduler.SubmitJob(ctx, protocol.CreateJobRequest{
		Name: "merge", Mode: protocol.JobModeStillClusterCycles, Engine: protocol.EngineCycles,
		FidelityTier: protocol.FidelityVisual, FinalizerProfile: protocol.FinalizerReplayVerified,
		BlenderVersion: "5.3.1", ManifestHash: upload.ManifestHash,
		Spec: protocol.JobSpec{
			FrameStart: 1, FrameEnd: 1, FrameStep: 1, Samples: 96, Seed: 42, SliceSamples: 32,
			PreferCluster: true, OutputFormat: "PNG", DenoisePolicy: "UNIFIED_OIDN",
			CASHashes: upload.CASHashes, Manifest: &upload.Manifest,
		},
	}, "artist")
	if err != nil || j.Mode != protocol.JobModeStillClusterCycles {
		t.Fatal(j.Mode, err)
	}
	for {
		cur, err := srv.store.GetJob(ctx, j.JobID)
		if err != nil || cur.State == protocol.JobFailed {
			t.Fatal(err, cur.ErrorMessage)
		}
		if cur.State == protocol.JobCompleted {
			if cur.CompletedSamples != 96 || cur.FinalArtifactID == "" {
				t.Fatalf("samples %d output %q", cur.CompletedSamples, cur.FinalArtifactID)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// After finalization a worker must accept an assigned live session and
	// deliver its frames back through the Companion's actual WS bridge.
	sess, err := srv.sessions.CreateSession(ctx, protocol.CreateSessionRequest{
		BlenderVersion: "5.3.1", Engine: protocol.EngineCycles,
		ManifestHash: upload.ManifestHash, CASHashes: upload.CASHashes,
	}, "artist")
	if err != nil {
		t.Fatal(err)
	}
	for sess.State != protocol.SessionWarm {
		sess, err = srv.store.GetSession(ctx, sess.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	url := "ws://example.com/api/v1/ws/sessions/" + sess.SessionID
	bridge, err := companion.NewSessionBridge(ctx, url, token, hc, sess, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bridge.Close() }()
	_, rev, err := bridge.PushDiff(protocol.SessionDiff{
		Class: protocol.DiffHot, Camera: &protocol.CameraPatch{LensMM: 50, SensorWidth: 36},
	})
	if err != nil {
		t.Fatal(err)
	}
	for bridge.LatestFrame() == nil {
		select {
		case <-ctx.Done():
			t.Fatal("no frame returned to Companion")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if frame := bridge.LatestFrame(); frame.Header.Rev != rev || uint64(frame.Header.Epoch) != sess.Epoch {
		t.Fatalf("unexpected frame: %+v", frame.Header)
	}
	if err := srv.sessions.CloseSession(ctx, sess.SessionID, "done"); err != nil {
		t.Fatal(err)
	}
}
