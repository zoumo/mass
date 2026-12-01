package service

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

// stateHandler projects observations only. It owns no runtime control or history
// responsibility; lifecycle writes remain synchronous Service operations.
type stateHandler struct {
	meta         metastore.MetaStore
	uid          string
	capacity     int
	mu           sync.Mutex
	queue        []events.SessionEvent
	stop         chan struct{}
	done         chan struct{}
	closed       bool
	closeTimeout time.Duration
}

func newStateHandler(meta metastore.MetaStore, session resource.Session, capacity int, closeTimeout time.Duration) *stateHandler {
	return &stateHandler{meta: meta, uid: session.Metadata.UID, capacity: capacity, stop: make(chan struct{}), closeTimeout: closeTimeout}
}

func (*stateHandler) Required() bool { return false }
func (h *stateHandler) Handle(e events.SessionEvent) error {
	if _, ok := e.Payload().(events.StateUpdate); !ok {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("state handler closed")
	}
	if h.done == nil {
		h.done = make(chan struct{})
		go h.run(e)
		return nil
	}
	if len(h.queue) >= h.capacity {
		return errors.New("state observation queue full")
	}
	h.queue = append(h.queue, e)
	return nil
}

func (h *stateHandler) run(e events.SessionEvent) {
	for {
		if err := h.update(e); err != nil {
			slog.Warn("state observation failed", "error", err, "session_id", e.SessionID)
		}
		h.mu.Lock()
		if h.closed || len(h.queue) == 0 {
			h.queue = nil
			close(h.done)
			h.done = nil
			h.mu.Unlock()
			return
		}
		e = h.queue[0]
		h.queue[0] = events.SessionEvent{}
		h.queue = h.queue[1:]
		h.mu.Unlock()
	}
}

func (h *stateHandler) update(e events.SessionEvent) error {
	state := e.Payload().(events.StateUpdate)
	for {
		select {
		case <-h.stop:
			return nil
		default:
		}
		r, err := h.meta.GetSession(resource.SessionRef{SessionID: e.SessionID})
		if err != nil {
			return err
		}
		if r.Metadata.UID != h.uid || r.Metadata.Namespace != e.Namespace || r.Metadata.Name != e.SessionName || r.Status.SessionID != e.SessionID {
			return errors.New("state observation session mismatch")
		}
		if r.Status.State == "closing" || r.Status.State == "offline" || r.Status.AppliedGeneration == 0 || r.Status.Reason == sessionObservationLost {
			return nil
		}
		r.Status.State = events.Unknown
		if state.State != nil {
			r.Status.State = *state.State
		}
		_, err = h.meta.UpdateSession(r)
		// Only a known rejected conditional write is safe to retry. An unknown
		// outcome is diagnosed once and is never treated as an unwritten event.
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
}

func (h *stateHandler) idle() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.done == nil
}

func (h *stateHandler) Close() error {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.stop)
	}
	done := h.done
	h.mu.Unlock()
	if done == nil {
		return nil
	}
	timer := time.NewTimer(h.closeTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return errors.New("state handler write still settling")
	}
}
