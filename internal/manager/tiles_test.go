// SPDX-License-Identifier: Apache-2.0
package manager_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/companion"
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

func TestManagerTiledSessionIPC(t *testing.T) {
	srv, admin, ts := newHandlerManager(t, manager.Config{InsecureHTTP: true, ListenAddr: "127.0.0.1:0"})
	hc := ts.Client()
	startMockWorker(t, srv, hc, "mac", admin, worker.ProfileMacStudio64GB)
	_, _, disconnect := startMockWorker(t, srv, hc, "rtx", admin, worker.ProfileBlackwell24GB)
	waitForCondition(t, 3*time.Second, "both agents ready", func() bool {
		ws, err := srv.Store().ListWorkers(t.Context(), protocol.WorkerFilter{OnlyReady: true})
		return err == nil && len(ws) == 2
	})
	const token = "test-ipc"
	c, err := companion.NewCompanionServer(companion.Config{HTTPClient: hc, ManagerURL: ts.URL, ManagerToken: admin, IPCToken: token, FrameCacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	blend, _ := testutil.WriteTempFile(t, t.TempDir(), "main.blend", []byte("BLENDER-v503"))
	upload, err := c.UploadManifest(t.Context(), companion.UploadManifestRequest{MainBlendPath: "main.blend", BlenderVersion: "5.3.1",
		Files: []companion.LocalAssetFile{{VirtualPath: "main.blend", LocalPath: blend, Category: "blend"}}})
	if err != nil {
		t.Fatal(err)
	}
	ipc := httptest.NewTestServer(t, c.Handler())
	client := ipc.Client()
	base := ipc.URL + "/ipc/v1/sessions/"
	for _, engine := range []protocol.RenderEngine{protocol.EngineCycles, protocol.EngineEEVEE} {
		req := protocol.CreateSessionRequest{Engine: engine, Tiled: true, PreferredWorker: "mac", ManifestHash: upload.ManifestHash,
			BlenderVersion: "5.3.1", ResolutionX: 123, ResolutionY: 71}
		var s protocol.WarmSession
		if st := doJSON(t, client, "POST", base+"start", token, req, &s); st != 201 || s.AssignedWorkerID != "mac" || len(s.WorkerIDs) != 2 {
			t.Fatal(st, s)
		}
		url := base + s.SessionID
		if st := doJSON(t, client, "POST", url+"/diff", token, protocol.SessionDiff{Samples: new(8)}, nil); st != 202 {
			t.Fatal(st)
		}
		var out companion.TilePollResponse
		waitForCondition(t, 3*time.Second, "six RFVT tiles", func() bool {
			return doJSON(t, client, "GET", url+"/tiles", token, nil, &out) == 200 && len(out.Tiles) == 6 && out.SessionState == protocol.SessionWarm
		})
		if out.CompletedTiles != 6 || len(out.ActiveTiles) != 0 || out.CanvasW != 123 || out.CanvasH != 71 {
			t.Fatal(out.CompletedTiles, out.ActiveTiles, out.CanvasW, out.CanvasH)
		}
		seen := map[string]bool{}
		for _, tile := range out.Tiles {
			if tile.WorkerID == "" || tile.ColorHex == "" || len(tile.Payload) == 0 || tile.SamplesDone != 8 || tile.SamplesTarget != 8 {
				t.Fatal(tile.TileID, tile.WorkerID, tile.ColorHex)
			}
			seen[tile.WorkerID] = true
		}
		if !seen["mac"] || !seen["rtx"] {
			t.Fatal("missing worker", seen)
		}
		if engine == protocol.EngineEEVEE {
			disconnect()
			waitForCondition(t, 3*time.Second, "secondary lease released", func() bool {
				var current protocol.WarmSession
				return doJSON(t, hc, "GET", ts.URL+"/api/v1/sessions/"+s.SessionID, admin, nil, &current) == 200 &&
					len(current.WorkerIDs) == 1 && current.State == protocol.SessionWarm
			})
		}
		if st := doJSON(t, client, "DELETE", url, token, nil, nil); st != 200 {
			t.Fatal(st)
		}
	}
}
