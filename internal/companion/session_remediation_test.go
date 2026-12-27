// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestHotMergeTargetsAndRevisionFence(t *testing.T) {
	b := &SessionBridge{sessionID: "s", ctx: t.Context(), highWaterEpoch: 1, diffSignal: make(chan struct{}, 1), frameDir: t.TempDir()}
	energy, strength := 42.0, 0.5
	color := [3]float64{1, 2, 3}
	hide, denoise := true, false
	width, height, samples, frame := 128, 72, 4, 6
	matrix := [16]float64{1}
	first := protocol.SessionDiff{
		Class: protocol.DiffHot, Rev: 1, Camera: &protocol.CameraPatch{LensMM: 35, MatrixWorld: matrix},
		Lights:       []protocol.LightPatch{{Name: "key", Energy: &energy}},
		Objects:      []protocol.ObjectTransformPatch{{Name: "cube", MatrixWorld: &matrix}},
		ShaderInputs: []protocol.ShaderInputPatch{{MaterialName: "m", NodeName: "n", InputName: "x", Value: 1}},
		World:        &protocol.WorldPatch{Strength: &strength}, Frame: &frame, ResolutionX: &width,
	}
	second := protocol.SessionDiff{
		Class: protocol.DiffHot, Rev: 2,
		Lights:       []protocol.LightPatch{{Name: "fill", Energy: &energy}, {Name: "key", Color: &color}},
		Objects:      []protocol.ObjectTransformPatch{{Name: "cube", HideRender: &hide}, {Name: "plane", MatrixWorld: &matrix}},
		ShaderInputs: []protocol.ShaderInputPatch{{MaterialName: "m", NodeName: "n", InputName: "x", Value: 2}, {MaterialName: "m", NodeName: "n", InputName: "y", Value: 3}},
		World:        &protocol.WorldPatch{Color: &color}, Samples: &samples, ResolutionY: &height, Denoise: &denoise,
	}
	if _, _, err := b.PushDiff(first); err != nil {
		t.Fatal(err)
	}
	raw, err := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{Codec: protocol.FrameCodecPNGSDR8, Epoch: 1, Rev: 1, Width: 8, Height: 8}, []byte("first"))
	if err != nil || !b.acceptBinaryFrame(raw) {
		t.Fatalf("first frame: %v", err)
	}
	old := b.LatestFrame()
	if old == nil || old.PayloadFilePath == "" {
		t.Fatal("no cached frame")
	}
	if _, _, err = b.PushDiff(protocol.SessionDiff{Epoch: 1, Rev: 1, Class: protocol.DiffWarm}); !errors.Is(err, protocol.ErrConflict) {
		t.Fatalf("duplicate revision: %v", err)
	}
	if b.LatestFrame() != old || len(b.pending) != 1 {
		t.Fatal("rejected duplicate altered the published frame or queue")
	}
	if _, _, err = b.PushDiff(second); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.PushDiff(first); !errors.Is(err, protocol.ErrConflict) {
		t.Fatal("accepted obsolete edit")
	}
	if len(b.pending) != 1 {
		t.Fatalf("expected one pending diff: %+v", b.pending)
	}
	d := b.pending[0]
	if d.Rev != 2 || d.Camera == nil || d.Camera.MatrixWorld != matrix || len(d.Lights) != 2 || d.Lights[0].Color == nil || d.Lights[0].Energy == nil ||
		len(d.Objects) != 2 || d.Objects[0].HideRender == nil || d.Objects[0].MatrixWorld == nil || *d.Objects[0].MatrixWorld != matrix ||
		len(d.ShaderInputs) != 2 || d.ShaderInputs[0].Value != 2 || d.World.Color == nil || d.World.Strength == nil ||
		d.Frame == nil || d.ResolutionX == nil || d.ResolutionY == nil || d.Samples == nil || d.Denoise == nil || *d.Denoise {
		t.Fatalf("merged diff lost fields: %+v", d)
	}
	if b.LatestFrame() != nil || b.acceptBinaryFrame(raw) {
		t.Fatal("stale frame accepted")
	}
	if _, err = os.Stat(old.PayloadFilePath); !os.IsNotExist(err) {
		t.Fatal("obsolete disk slot still live")
	}
	// Also exercise the read fence independently of invalidation.
	b.latest.Store(old)
	s := &CompanionServer{sessions: map[string]*SessionBridge{"s": b}}
	for _, format := range []string{"json", "raw"} {
		rec := httptest.NewRecorder()
		s.buildMux().ServeHTTP(rec, httptest.NewRequest("GET", "/ipc/v1/sessions/s/frame?format="+format, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("stale %s frame served: %d", format, rec.Code)
		}
	}
	if _, _, err = b.PushDiff(protocol.SessionDiff{Class: protocol.DiffWarm, Rev: 3}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.PushDiff(protocol.SessionDiff{Class: protocol.DiffHot, Rev: 4}); err != nil || len(b.pending) != 3 {
		t.Fatalf("coalesced across WARM boundary: %v", err)
	}
	if _, _, err = b.PushDiff(protocol.SessionDiff{Epoch: 2, Rev: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.PushDiff(protocol.SessionDiff{Epoch: 1, Rev: 100}); !errors.Is(err, protocol.ErrConflict) {
		t.Fatal("old epoch")
	}
}

func TestBridgeKeepaliveAndUpstreamCleanup(t *testing.T) {
	for _, fail := range []bool{true, false} {
		t.Run(map[bool]string{true: "failed dial", false: "close"}[fail], func(t *testing.T) {
			deleted := make(chan struct{}, 1)
			seen := make(chan string, 2)
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, 201, protocol.WarmSession{SessionID: "live", Epoch: 1})
			})
			mux.HandleFunc("DELETE /api/v1/sessions/live", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer token" {
					t.Error("missing auth")
				}
				deleted <- struct{}{}
				w.WriteHeader(204)
			})
			mux.HandleFunc("/api/v1/ws/sessions/live", func(w http.ResponseWriter, r *http.Request) {
				if fail {
					http.Error(w, "no WS", http.StatusServiceUnavailable)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = c.CloseNow() }()
				for {
					_, data, err := c.Read(r.Context())
					if err != nil {
						return
					}
					var m map[string]string
					if err = json.Unmarshal(data, &m); err != nil {
						t.Error(err)
						return
					}
					select {
					case seen <- m["type"]:
					default:
					}
				}
			})
			manager := httptest.NewTestServer(t, mux)
			client := manager.Client()
			s, err := NewCompanionServer(Config{ManagerURL: manager.URL, HTTPClient: client, ManagerToken: "token", FrameCacheDir: t.TempDir(), KeepaliveInterval: 10 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			rec := httptest.NewRecorder()
			s.handleSessionsStart(rec, httptest.NewRequestWithContext(context.Background(), "POST", "/ipc/v1/sessions/start", strings.NewReader("{}")))
			if fail {
				if rec.Code != 502 {
					t.Fatalf("WS failure response: %d", rec.Code)
				}
			} else {
				if rec.Code != 201 {
					t.Fatalf("start: %s", rec.Body.String())
				}
				for range 2 {
					select {
					case typ := <-seen:
						if typ != "keepalive" {
							t.Fatalf("expected keepalive, got %s", typ)
						}
					case <-time.After(time.Second):
						t.Fatal("keepalive timed out")
					}
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-deleted:
			default:
				t.Fatal("Manager session leaked")
			}
		})
	}
}
