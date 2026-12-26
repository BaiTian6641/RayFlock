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
// filtering on incoming 36-byte RFVF binary frames.
type SessionBridge struct {
	sessionID string
	frameDir  string

	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	// Coalescing outbound diff buffer (capacity 1, always delivers latest diff).
	diffMu      sync.Mutex
	pendingDiff *protocol.SessionDiff
	diffSignal  chan struct{}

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

	latest atomic.Pointer[CachedFrame]

	closeOnce sync.Once
	wg        sync.WaitGroup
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
	conn.SetReadLimit(int64(protocol.RFVFHeaderSize + protocol.MaxFramePayloadBytes))

	if frameDir != "" {
		_ = os.MkdirAll(frameDir, 0o755)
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
	}

	b.wg.Add(2)
	go b.readLoop()
	go b.writeLoop()
	return b, nil
}

// PushDiff non-blockingly queues a declarative SessionDiff for delivery to Manager.
// Rapid HOT diffs overwrite any unsent queued diff so Blender bpy.app.timers never blocks.
// It also advances the monotonic (epoch, rev) high-water mark immediately so any
// in-flight stale frames from earlier revisions are dropped on arrival.
func (b *SessionBridge) PushDiff(diff protocol.SessionDiff) (uint64, uint64, error) {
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
	if epoch > b.highWaterEpoch {
		b.highWaterEpoch = epoch
		b.highWaterRev = rev
	} else if epoch == b.highWaterEpoch && rev > b.highWaterRev {
		b.highWaterRev = rev
	}
	b.filterMu.Unlock()

	diff.SessionID = b.sessionID
	diff.Epoch = epoch
	diff.Rev = rev

	b.diffMu.Lock()
	diffCopy := diff
	b.pendingDiff = &diffCopy
	b.diffMu.Unlock()

	select {
	case b.diffSignal <- struct{}{}:
	default:
	}

	return epoch, rev, nil
}

// LatestFrame atomically returns the newest accepted RFVF frame (or nil if none received yet).
func (b *SessionBridge) LatestFrame() *CachedFrame {
	return b.latest.Load()
}

// StatusSnapshot returns monotonic counters and latest control event for non-blocking pollers.
func (b *SessionBridge) StatusSnapshot() (state protocol.SessionState, droppedStale uint64, lastEvent *protocol.SessionEvent) {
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
		if latest := b.latest.Load(); latest != nil && latest.PayloadFilePath != "" {
			_ = os.Remove(latest.PayloadFilePath)
		}
	})
	return err
}

func (b *SessionBridge) writeLoop() {
	defer b.wg.Done()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.diffSignal:
			for {
				b.diffMu.Lock()
				d := b.pendingDiff
				b.pendingDiff = nil
				b.diffMu.Unlock()
				if d == nil {
					break
				}
				raw, err := json.Marshal(d)
				if err != nil {
					continue
				}
				wctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
				err = b.conn.Write(wctx, websocket.MessageText, raw)
				cancel()
				if err != nil {
					b.cancel()
					return
				}
			}
		}
	}
}

func (b *SessionBridge) readLoop() {
	defer b.wg.Done()
	for {
		msgType, data, err := b.conn.Read(b.ctx)
		if err != nil {
			b.cancel()
			return
		}
		switch msgType {
		case websocket.MessageBinary:
			b.acceptBinaryFrame(data)
		case websocket.MessageText:
			var ev protocol.SessionEvent
			if json.Unmarshal(data, &ev) == nil && ev.Type != "" {
				b.filterMu.Lock()
				if ev.State != "" {
					b.sessionState = ev.State
				}
				evCopy := ev
				b.lastEvent = &evCopy
				b.filterMu.Unlock()
			}
		}
	}
}

// acceptBinaryFrame decodes a 36-byte RFVF frame and enforces strict monotonic
// (epoch, rev, samples_done) filtering, dropping any stale frame.
func (b *SessionBridge) acceptBinaryFrame(raw []byte) bool {
	dec, err := protocol.DecodeBinaryFrame(raw)
	if err != nil {
		return false
	}
	frameEpoch := uint64(dec.Header.Epoch)
	frameRev := dec.Header.Rev
	isFinal := (dec.Header.Flags & protocol.FrameFlagFinal) != 0

	b.filterMu.Lock()
	// Drop strictly stale frames behind the high-water (epoch, rev).
	if frameEpoch < b.highWaterEpoch || (frameEpoch == b.highWaterEpoch && frameRev < b.highWaterRev) {
		b.droppedStale++
		b.filterMu.Unlock()
		return false
	}
	// Within the exact same (epoch, rev), reject regressive sample counts or duplicate post-final frames.
	if frameEpoch == b.lastAccEpoch && frameRev == b.lastAccRev {
		if dec.Header.SamplesDone < b.lastAccSamples {
			b.droppedStale++
			b.filterMu.Unlock()
			return false
		}
		if dec.Header.SamplesDone == b.lastAccSamples && b.lastAccFinal && !isFinal {
			b.droppedStale++
			b.filterMu.Unlock()
			return false
		}
	}

	b.highWaterEpoch = frameEpoch
	b.highWaterRev = frameRev
	b.lastAccEpoch = frameEpoch
	b.lastAccRev = frameRev
	b.lastAccSamples = dec.Header.SamplesDone
	b.lastAccFinal = isFinal
	b.frameSeq++
	seq := b.frameSeq
	b.filterMu.Unlock()

	rawCopy := make([]byte, len(raw))
	copy(rawCopy, raw)

	slotPath := ""
	if b.frameDir != "" && len(dec.Payload) > 0 {
		slotPath = b.writeAtomicFrameSlot(dec.Header.Codec, dec.Payload)
	}

	b.latest.Store(&CachedFrame{
		Seq:             seq,
		Header:          dec.Header,
		RawFrame:        rawCopy,
		Payload:         dec.Payload,
		PayloadFilePath: slotPath,
		ReceivedAt:      time.Now().UTC(),
	})
	return true
}

func (b *SessionBridge) writeAtomicFrameSlot(codec uint8, payload []byte) string {
	ext := frameCodecExtension(codec)
	target := filepath.Join(b.frameDir, fmt.Sprintf("session_%s_latest.%s", sanitizeToken(b.sessionID), ext))
	tmp, err := os.CreateTemp(b.frameDir, ".rfvf-*.tmp")
	if err != nil {
		return ""
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return ""
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return ""
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return ""
	}
	return target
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
