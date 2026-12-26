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
	mu           sync.Mutex
	pending      *stateObservation
	last         stateObservation
	hasLast      bool
	stop         chan struct{}
	done         chan struct{}
	closed       bool
	closeTimeout time.Duration
}

type stateObservation struct {
	source      events.Source
	state       events.SessionState
	hasLastWork bool
	lastWork    events.SessionState
}

func coalesceObservation(prev *stateObservation, next stateObservation) stateObservation {
	if confirmedOnlineState(next.state) {
		return stateObservation{source: next.source, state: next.state}
	}
	if prev == nil || !prev.source.SameRun(next.source) {
		return next
	}
	if next.state != events.Unknown {
		return next
	}
	switch prev.state {
	case events.Running, events.RequiresAction:
		return stateObservation{source: next.source, state: events.Unknown, hasLastWork: true, lastWork: prev.state}
	case events.Idle:
		return stateObservation{source: next.source, state: events.Unknown, hasLastWork: true, lastWork: ""}
	case events.Unknown:
		return stateObservation{source: next.source, state: events.Unknown, hasLastWork: prev.hasLastWork, lastWork: prev.lastWork}
	default:
		return next
	}
}

func (s *Service) newStateHandler(session resource.Session, closeTimeout time.Duration) *stateHandler {
	return &stateHandler{
		meta:         s.meta,
		current:      s.currentStateSource,
		uid:          session.Metadata.UID,
		ref:          resource.SessionRef{SessionID: session.Status.SessionID, Namespace: session.Metadata.Namespace, Name: session.Metadata.Name},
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
	observation := stateObservation{source: source, state: update.State}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("state handler closed")
	}
	var prev *stateObservation
	if h.hasLast {
		prev = &h.last
	}
	observation = coalesceObservation(prev, observation)
	h.last = observation
	h.hasLast = true
	if h.done == nil {
		h.done = make(chan struct{})
		go h.run(observation)
		return nil
	}
	h.pending = &observation
	return nil
}

func (h *stateHandler) run(observation stateObservation) {
	for {
		if err := h.update(observation); err != nil {
			slog.Warn("state observation failed", "error", err, "session_id", h.ref.SessionID)
		}
		h.mu.Lock()
		if h.closed || h.pending == nil {
			h.pending = nil
			close(h.done)
			h.done = nil
			h.mu.Unlock()
			return
		}
		observation = *h.pending
		h.pending = nil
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
		switch {
		case confirmedOnlineState(observation.state):
			r.Status.LastWorkState = ""
		case observation.hasLastWork:
			r.Status.LastWorkState = observation.lastWork
		default:
			r.Status.LastWorkState = workStateFromPersisted(r.Status)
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
	return s.currentStateSourceLocked(session, source)
}

func (s *Service) currentStateSourceLocked(session resource.Session, source events.Source) bool {
	run := s.runs[session.Spec.RuntimeRef]
	if run == nil {
		return false
	}
	lane := run.lanes[session.Status.SessionID]
	return lane != nil && sameSessionIdentity(session.Metadata, lane.session) &&
		s.observationCurrentLocked(run, lane, runtime.SessionInfo{SessionID: session.Status.SessionID, Source: source})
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
