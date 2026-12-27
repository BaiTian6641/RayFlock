// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// CachedFrame stores the latest monotonic RFVF frame atomically in memory and
// optionally points to an atomically replaced disk file slot for Blender Image Editor.
type CachedFrame struct {
	Seq             uint64                     `json:"frame_seq"`
	Header          protocol.BinaryFrameHeader `json:"header"`
	RawFrame        []byte                     `json:"-"`
	Payload         []byte                     `json:"-"`
	PayloadFilePath string                     `json:"payload_file_path,omitempty"`
	ReceivedAt      time.Time                  `json:"received_at"`
}

// SessionBridge owns the Manager WebSocket connection (/api/v1/ws/sessions/{id})
// in Go so Blender's Python process NEVER runs long-lived network threads.
// It coalesces outbound diffs non-blockingly and enforces strict monotonic (epoch, rev)
// filtering on incoming RFVF and RFVT binary frames.
type SessionBridge struct {
	sessionID string
	frameDir  string

	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	// The revision fence, queue and published frame share filterMu.
	pending    []protocol.SessionDiff
	diffSignal chan struct{}

	// Monotonic (epoch, rev, samples) filter state.
	filterMu       sync.Mutex
	highWaterEpoch uint64
	highWaterRev   uint64
	lastAccEpoch   uint64
	lastAccRev     uint64
	lastAccSamples uint32
	lastAccFinal   bool
	frameSeq       uint64
	droppedStale   uint64
	sessionState   protocol.SessionState
	lastEvent      *protocol.SessionEvent
	workers        []protocol.SessionWorkerInfo
	tileSeq        uint64
	tiles          tileState

	latest          atomic.Pointer[CachedFrame]
	lastActivity    atomic.Int64
	idleTimeout     time.Duration
	onIdle          func()
	notifyCloseOnce sync.Once

	closeOnce sync.Once
	wg        sync.WaitGroup
}

func (b *SessionBridge) notifyDisconnected() {
	if b.onIdle != nil {
		b.notifyCloseOnce.Do(func() {
			go b.onIdle()
		})
	}
}

func (b *SessionBridge) touch() {
	b.lastActivity.Store(time.Now().UnixNano())
}

// NewSessionBridge dials Manager WS /api/v1/ws/sessions/{sessionID} and launches
// background Go reader/writer loops.
func NewSessionBridge(
	parentCtx context.Context,
	wsURL string,
	bearerToken string,
	httpClient *http.Client,
	sess protocol.WarmSession,
	frameDir string,
) (*SessionBridge, error) {
	return newSessionBridge(parentCtx, wsURL, bearerToken, httpClient, sess, frameDir, 0, 0, nil)
}

func newSessionBridge(parentCtx context.Context, wsURL, bearerToken string, httpClient *http.Client, sess protocol.WarmSession, frameDir string, interval, idleTimeout time.Duration, onIdle func()) (*SessionBridge, error) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if idleTimeout <= 0 {
		idleTimeout = 90 * time.Second
	}
	hdr := http.Header{}
	if bearerToken != "" {
		hdr.Set("Authorization", "Bearer "+bearerToken)
	}
	dialCtx, cancelDial := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancelDial()

	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: hdr,
	})
	if err != nil {
		return nil, fmt.Errorf("dial manager session ws %s: %w", wsURL, err)
	}
	conn.SetReadLimit(int64(protocol.RFVTHeaderSize + protocol.MaxFramePayloadBytes))

	if frameDir != "" {
		if err := os.MkdirAll(frameDir, 0700); err != nil {
			_ = conn.CloseNow()
			return nil, fmt.Errorf("create frame cache: %w", err)
		}
	}

	bctx, cancel := context.WithCancel(parentCtx)
	epoch := sess.Epoch
	if epoch == 0 {
		epoch = 1
	}
	state := sess.State
	if state == "" {
		state = protocol.SessionProvisioning
	}

	b := &SessionBridge{
		sessionID:      sess.SessionID,
		frameDir:       frameDir,
		conn:           conn,
		ctx:            bctx,
		cancel:         cancel,
		diffSignal:     make(chan struct{}, 1),
		highWaterEpoch: epoch,
		highWaterRev:   sess.LatestRev,
		sessionState:   state,
		idleTimeout:    idleTimeout,
		onIdle:         onIdle,
	}
	b.touch()
	if sess.TileGrid != nil {
		b.workers = sess.TileGrid.Workers
	}

	b.wg.Add(2)
	go b.readLoop()
	go b.writeLoop(interval)
	return b, nil
}

// PushDiff non-blockingly queues a declarative SessionDiff for delivery to Manager.
// Adjacent HOT updates merge their absolute properties within the same epoch.
// It also advances the monotonic (epoch, rev) high-water mark immediately so any
// in-flight stale frames from earlier revisions are dropped on arrival.
func (b *SessionBridge) PushDiff(diff protocol.SessionDiff) (uint64, uint64, error) {
	b.touch()
	if b.ctx.Err() != nil {
		return 0, 0, errors.New("session bridge closed")
	}

	b.filterMu.Lock()
	epoch := diff.Epoch
	if epoch == 0 {
		epoch = b.highWaterEpoch
	}
	rev := diff.Rev
	if rev == 0 {
		if epoch > b.highWaterEpoch {
			rev = 1
		} else {
			rev = b.highWaterRev + 1
		}
	}
	defer b.filterMu.Unlock()
	if epoch < b.highWaterEpoch || (epoch == b.highWaterEpoch && rev <= b.highWaterRev) {
		return 0, 0, fmt.Errorf("%w: obsolete session revision (%d, %d)", protocol.ErrConflict, epoch, rev)
	}
	b.highWaterEpoch, b.highWaterRev = epoch, rev
	b.invalidateLocked()
	diff.SessionID, diff.Epoch, diff.Rev = b.sessionID, epoch, rev
	if diff.Class == "" {
		diff.Class = protocol.DiffHot
	}
	last := len(b.pending) - 1
	if diff.Class == protocol.DiffHot {
		if last < 0 || b.pending[last].Class != protocol.DiffHot || b.pending[last].Epoch != epoch {
			b.pending = append(b.pending, protocol.SessionDiff{})
			last++
		}
		mergeHot(&b.pending[last], diff)
	} else {
		b.pending = append(b.pending, diff)
	}

	select {
	case b.diffSignal <- struct{}{}:
	default:
	}

	return epoch, rev, nil
}

// LatestFrame atomically returns the newest accepted RFVF frame (or nil if none received yet).
func (b *SessionBridge) LatestFrame() *CachedFrame {
	b.touch()
	b.filterMu.Lock()
	defer b.filterMu.Unlock()
	f := b.latest.Load()
	if f == nil || uint64(f.Header.Epoch) != b.highWaterEpoch || f.Header.Rev != b.highWaterRev {
		return nil
	}
	return f
}

// StatusSnapshot returns monotonic counters and latest control event for non-blocking pollers.
func (b *SessionBridge) StatusSnapshot() (state protocol.SessionState, droppedStale uint64, lastEvent *protocol.SessionEvent) {
	b.touch()
	b.filterMu.Lock()
	defer b.filterMu.Unlock()
	var evCopy *protocol.SessionEvent
	if b.lastEvent != nil {
		cp := *b.lastEvent
		evCopy = &cp
	}
	return b.sessionState, b.droppedStale, evCopy
}

// Close terminates the Manager WS connection, waits for goroutines, and removes temp frame files.
func (b *SessionBridge) Close() error {
	var err error
	b.closeOnce.Do(func() {
		b.cancel()
		err = b.conn.Close(websocket.StatusNormalClosure, "session closed")
		b.wg.Wait()
		b.filterMu.Lock()
		b.invalidateLocked()
		b.filterMu.Unlock()
	})
	return err
}

func (b *SessionBridge) invalidateLocked() {
	b.tiles = tileState{}
	if old := b.latest.Swap(nil); old != nil && old.PayloadFilePath != "" {
		_ = os.Remove(old.PayloadFilePath)
	}
}

func (b *SessionBridge) writeLoop(interval time.Duration) {
	defer b.wg.Done()
	idle := time.NewTimer(interval)
	defer idle.Stop()
	for {
		var batch []protocol.SessionDiff
		select {
		case <-b.ctx.Done():
			return
		case <-idle.C:
			if b.onIdle != nil && b.idleTimeout > 0 && time.Since(time.Unix(0, b.lastActivity.Load())) > b.idleTimeout {
				b.notifyDisconnected()
				return
			}
			if !b.writeText([]byte("{\"type\":\"keepalive\"}")) {
				b.notifyDisconnected()
				return
			}
		case <-b.diffSignal:
			b.filterMu.Lock()
			batch, b.pending = b.pending, nil
			b.filterMu.Unlock()
			for _, d := range batch {
				raw, err := json.Marshal(d)
				if err == nil && !b.writeText(raw) {
					b.notifyDisconnected()
					return
				}
			}
		}
		idle.Reset(interval)
	}
}

func (b *SessionBridge) writeText(raw []byte) bool {
	ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	defer cancel()
	if err := b.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		b.cancel()
		return false
	}
	return true
}

func (b *SessionBridge) readLoop() {
	defer b.wg.Done()
	for {
		msgType, data, err := b.conn.Read(b.ctx)
		if err != nil {
			b.cancel()
			b.notifyDisconnected()
			return
		}
		switch msgType {
		case websocket.MessageBinary:
			b.acceptBinaryFrame(data)
		case websocket.MessageText:
			var ev protocol.SessionEvent
			if json.Unmarshal(data, &ev) == nil && ev.Type != "" {
				b.acceptEvent(ev)
			}
		}
	}
}

func (b *SessionBridge) acceptEvent(ev protocol.SessionEvent) {
	b.filterMu.Lock()
	defer b.filterMu.Unlock()
	switch ev.Type {
	case "ack_rev", "state_changed", "resync_started", "resync_done", "tile_assigned", "tile_progress", "tile_completed", "worker_disconnected":
		// A legacy whole-frame worker can report warm at its launch revision
		// after the client has already sent an edit.
		if !b.acceptRevisionLocked(ev.Epoch, ev.Rev) && (ev.Tile != nil || b.workers != nil || b.tiles.total != 0) {
			return
		}
		if ev.Workers != nil {
			b.workers = ev.Workers
		}
		if ev.Tile != nil {
			b.tileEventLocked(ev)
		}
	case "closed":
		b.invalidateLocked()
	}
	if ev.State != "" {
		b.sessionState = ev.State
	}
	b.lastEvent = &ev
}

func (b *SessionBridge) acceptRevisionLocked(epoch, rev uint64) bool {
	if b.sessionState == protocol.SessionClosed || epoch < b.highWaterEpoch || (epoch == b.highWaterEpoch && rev < b.highWaterRev) {
		return false
	}
	if epoch != b.highWaterEpoch || rev != b.highWaterRev {
		b.highWaterEpoch, b.highWaterRev = epoch, rev
		b.invalidateLocked()
	}
	return true
}

// Only whole frames use a revision-wide sample fence. Tiles complete independently.
func (b *SessionBridge) acceptBinaryFrame(raw []byte) bool {
	if protocol.IsTileFrame(raw) {
		return b.acceptTile(raw)
	}
	dec, err := protocol.DecodeBinaryFrame(raw)
	if err != nil {
		return false
	}
	h := dec.Header
	b.filterMu.Lock()
	stale := b.staleLocked(h)
	b.filterMu.Unlock()
	if stale {
		return false
	}

	// Do the large copy and disk write outside the revision lock.
	frame := &CachedFrame{Header: h, RawFrame: append([]byte(nil), raw...), Payload: dec.Payload, ReceivedAt: time.Now().UTC()}
	tmpPath := ""
	if b.frameDir != "" && len(dec.Payload) > 0 {
		if tmp, err := os.CreateTemp(b.frameDir, ".rfvf-*.tmp"); err == nil {
			defer func() { _ = os.Remove(tmp.Name()) }()
			_, writeErr := tmp.Write(dec.Payload)
			if closeErr := tmp.Close(); writeErr == nil && closeErr == nil {
				tmpPath = tmp.Name()
			}
		}
	}
	b.filterMu.Lock()
	defer b.filterMu.Unlock()
	if b.staleLocked(h) {
		return false
	}
	if tmpPath != "" {
		target := filepath.Join(b.frameDir, fmt.Sprintf("session_%s_latest.%s", sanitizeToken(b.sessionID), frameCodecExtension(h.Codec)))
		if os.Rename(tmpPath, target) == nil {
			frame.PayloadFilePath = target
		}
	}
	if old := b.latest.Load(); old != nil && old.PayloadFilePath != "" && old.PayloadFilePath != frame.PayloadFilePath {
		_ = os.Remove(old.PayloadFilePath)
	}
	if uint64(h.Epoch) != b.highWaterEpoch || h.Rev != b.highWaterRev {
		b.tiles = tileState{}
		b.highWaterEpoch, b.highWaterRev = uint64(h.Epoch), h.Rev
	}
	b.lastAccEpoch, b.lastAccRev = uint64(h.Epoch), h.Rev
	b.lastAccSamples, b.lastAccFinal = h.SamplesDone, h.Flags&protocol.FrameFlagFinal != 0
	b.frameSeq++
	frame.Seq = b.frameSeq
	b.latest.Store(frame)
	return true
}

func (b *SessionBridge) staleLocked(h protocol.BinaryFrameHeader) bool {
	epoch := uint64(h.Epoch)
	if b.sessionState == protocol.SessionClosed || epoch < b.highWaterEpoch || (epoch == b.highWaterEpoch && h.Rev < b.highWaterRev) ||
		(epoch == b.lastAccEpoch && h.Rev == b.lastAccRev && (h.SamplesDone < b.lastAccSamples || b.lastAccFinal)) {
		b.droppedStale++
		return true
	}
	return false
}

func frameCodecExtension(codec uint8) string {
	switch codec {
	case protocol.FrameCodecWebPSDR8:
		return "webp"
	case protocol.FrameCodecPNGSDR8:
		return "png"
	case protocol.FrameCodecRGBA16FZstd:
		return "rgba16f.zst"
	default:
		return "rgba8"
	}
}

func sanitizeToken(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			out = append(out, c)
		} else {
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "sess"
	}
	return string(out)
}
