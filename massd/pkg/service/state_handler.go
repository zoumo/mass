package service

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

// stateHandler projects observations only. It owns no runtime control or history
// responsibility; lifecycle writes remain synchronous Service operations.
type stateHandler struct {
	meta         metastore.MetaStore
	current      func(resource.Session, events.Source) bool
	uid          string
	ref          resource.SessionRef
	capacity     int
	mu           sync.Mutex
	queue        []stateObservation
	stop         chan struct{}
	done         chan struct{}
	closed       bool
	closeTimeout time.Duration
}

type stateObservation struct {
	source events.Source
	state  events.SessionState
}

func (s *Service) newStateHandler(session resource.Session, capacity int, closeTimeout time.Duration) *stateHandler {
	return &stateHandler{
		meta:         s.meta,
		current:      s.currentStateSource,
		uid:          session.Metadata.UID,
		ref:          resource.SessionRef{SessionID: session.Status.SessionID, Namespace: session.Metadata.Namespace, Name: session.Metadata.Name},
		capacity:     capacity,
		stop:         make(chan struct{}),
		closeTimeout: closeTimeout,
	}
}

func (h *stateHandler) Handle(e events.SessionEvent) error {
	update, ok := e.Payload().(events.StateUpdate)
	source := e.Source()
	if !ok || e.Replay != nil || !source.SameRun(source) {
		return nil
	}
	observation := stateObservation{source: source.WithWork(""), state: events.Unknown}
	if update.State != nil {
		observation.state = *update.State
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("state handler closed")
	}
	if h.done == nil {
		h.done = make(chan struct{})
		go h.run(observation)
		return nil
	}
	if len(h.queue) >= h.capacity {
		return errors.New("state observation queue full")
	}
	h.queue = append(h.queue, observation)
	return nil
}

func (h *stateHandler) run(observation stateObservation) {
	for {
		if err := h.update(observation); err != nil {
			slog.Warn("state observation failed", "error", err, "session_id", h.ref.SessionID)
		}
		h.mu.Lock()
		if h.closed || len(h.queue) == 0 {
			h.queue = nil
			close(h.done)
			h.done = nil
			h.mu.Unlock()
			return
		}
		observation = h.queue[0]
		h.queue[0] = stateObservation{}
		h.queue = h.queue[1:]
		h.mu.Unlock()
	}
}

func (h *stateHandler) update(observation stateObservation) error {
	for {
		select {
		case <-h.stop:
			return nil
		default:
		}
		r, err := h.meta.GetSession(resource.SessionRef{SessionID: h.ref.SessionID})
		if err != nil {
			return err
		}
		if r.Metadata.UID != h.uid || r.Metadata.Namespace != h.ref.Namespace || r.Metadata.Name != h.ref.Name || r.Status.SessionID != h.ref.SessionID {
			return errors.New("state observation session mismatch")
		}
		if r.Status.State == "closing" || r.Status.State == "offline" || r.Status.State == "opening" || r.Status.AppliedGeneration == 0 || r.Status.Reason == sessionObservationLost {
			return nil
		}
		if !h.current(r, observation.source) {
			return nil
		}
		r.Status.State = observation.state
		_, err = h.meta.UpdateSession(r)
		// Only a known rejected conditional write is safe to retry. An unknown
		// outcome is diagnosed once and is never treated as an unwritten event.
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
}

func (s *Service) currentStateSource(session resource.Session, source events.Source) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[session.Spec.RuntimeRef]
	if run == nil {
		return false
	}
	lane := run.lanes[session.Status.SessionID]
	return lane != nil && lane.session.Metadata.UID == session.Metadata.UID &&
		s.observationCurrentLocked(run, lane, runtime.DriverSession{SessionID: session.Status.SessionID, Source: source})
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
