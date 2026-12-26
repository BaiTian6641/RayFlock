// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const defaultEventSubBuffer = 64

// EventHub is a thread-safe, non-blocking broadcast hub for live cluster events
// streamed to /api/v1/ws/events subscribers. Slow subscribers drop oldest unread
// events rather than stalling Manager control-plane goroutines.
type EventHub struct {
	bufSize int
	seq     atomic.Int64

	mu     sync.Mutex
	closed bool
	subs   map[chan protocol.AuditEvent]struct{}
}

// NewEventHub creates an EventHub with per-subscriber channel capacity bufSize.
func NewEventHub(bufSize int) *EventHub {
	if bufSize <= 0 {
		bufSize = defaultEventSubBuffer
	}
	return &EventHub{
		bufSize: bufSize,
		subs:    make(map[chan protocol.AuditEvent]struct{}),
	}
}

// Subscribe registers a new event listener and returns its receive channel plus an
// idempotent unsubscribe function. Cancellation of ctx also unsubscribes automatically.
func (h *EventHub) Subscribe(ctx context.Context) (<-chan protocol.AuditEvent, func()) {
	ch := make(chan protocol.AuditEvent, h.bufSize)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	var stopAfter func() bool
	unsub := func() {
		once.Do(func() {
			if stopAfter != nil {
				stopAfter()
			}
			h.mu.Lock()
			if _, ok := h.subs[ch]; ok {
				delete(h.subs, ch)
				close(ch)
			}
			h.mu.Unlock()
		})
	}
	if ctx != nil && ctx.Done() != nil {
		stopAfter = context.AfterFunc(ctx, unsub)
	}
	return ch, unsub
}

// Publish broadcasts ev to every active subscriber without ever blocking.
func (h *EventHub) Publish(ev protocol.AuditEvent) {
	if ev.Seq == 0 {
		ev.Seq = h.seq.Add(1)
	} else {
		for {
			cur := h.seq.Load()
			if ev.Seq <= cur || h.seq.CompareAndSwap(cur, ev.Seq) {
				break
			}
		}
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
			// Evict oldest unread event for slow subscriber, then attempt fresh send.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

// SubscriberCount reports the current number of active event subscribers.
func (h *EventHub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Close disconnects all subscribers and prevents future publishes.
func (h *EventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for ch := range h.subs {
		delete(h.subs, ch)
		close(ch)
	}
}
