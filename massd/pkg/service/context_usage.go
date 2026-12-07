package service

import (
	"errors"
	"log/slog"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

const contextProjectionCloseTimeout = time.Second

type contextBinding struct {
	run         *runBinding
	uid         string
	runtimeName string
	source      events.Source
	order       uint64
	sequence    uint64
	snapshot    *resource.ContextUsage
}

type contextObservation struct {
	uid          string
	namespace    string
	sessionName  string
	sessionID    string
	runtimeName  string
	source       events.Source
	bindingOrder uint64
	sequence     uint64
	payload      agent.ContextUsagePayload
}

func (s *Service) bindContextLocked(run *runBinding, l *lane) {
	if run == nil || l == nil {
		return
	}
	source := l.source.WithWork("")
	if !source.SameRun(source) {
		return
	}
	s.contextCommitMu.Lock()
	defer s.contextCommitMu.Unlock()
	s.contextMu.Lock()
	defer s.contextMu.Unlock()
	s.nextContextBindingOrder++
	if s.contextBindings == nil {
		s.contextBindings = map[string]contextBinding{}
	}
	l.contextBindingOrder = s.nextContextBindingOrder
	l.contextSequence = 0
	s.contextBindings[l.session.Status.SessionID] = contextBinding{
		run:         run,
		uid:         l.session.Metadata.UID,
		runtimeName: l.session.Spec.RuntimeRef,
		source:      source,
		order:       l.contextBindingOrder,
	}
}

// clearContextBindingLocked requires s.mu. It removes only the binding created
// by this lane, so a later reattachment cannot be cleared by an old lane.
func (s *Service) clearContextBindingLocked(l *lane) {
	if l == nil {
		return
	}
	s.clearContextBinding(l.session.Status.SessionID, l.session.Metadata.UID, l.session.Spec.RuntimeRef, l.source.WithWork(""), l.contextBindingOrder)
}

func (s *Service) clearContextBinding(sessionID, uid, runtimeName string, source events.Source, order uint64) {
	s.contextCommitMu.Lock()
	defer s.contextCommitMu.Unlock()
	s.contextMu.Lock()
	defer s.contextMu.Unlock()
	binding, ok := s.contextBindings[sessionID]
	if !ok || binding.uid != uid || binding.runtimeName != runtimeName || binding.order != order || !binding.source.SameRun(source) {
		return
	}
	delete(s.contextBindings, sessionID)
}

// clearRunContextBindings runs when the Runtime stream ends. The binding map
// contains at most the current attachment for each Session ID.
func (s *Service) clearRunContextBindings(run *runBinding) {
	if run == nil {
		return
	}
	s.contextCommitMu.Lock()
	defer s.contextCommitMu.Unlock()
	s.contextMu.Lock()
	defer s.contextMu.Unlock()
	for id, binding := range s.contextBindings {
		if binding.run == run {
			delete(s.contextBindings, id)
		}
	}
}

// captureContextUsageLocked requires s.mu and runs before public publication.
func (s *Service) captureContextUsageLocked(l *lane, e events.SessionEvent) {
	usage, ok := e.Payload().(events.UsageUpdate)
	if !ok || usage.Context == nil || e.Replay != nil || e.Validate() != nil {
		return
	}
	source := l.source.WithWork("")
	if !source.SameRun(e.Source()) {
		return
	}
	s.contextMu.Lock()
	binding, ok := s.contextBindings[e.SessionID]
	if !ok || binding.uid != l.session.Metadata.UID || binding.runtimeName != l.session.Spec.RuntimeRef ||
		binding.order != l.contextBindingOrder || !binding.source.SameRun(source) {
		s.contextMu.Unlock()
		return
	}
	l.contextSequence++
	observation := contextObservation{
		uid:          l.session.Metadata.UID,
		namespace:    l.session.Metadata.Namespace,
		sessionName:  l.session.Metadata.Name,
		sessionID:    l.session.Status.SessionID,
		runtimeName:  l.session.Spec.RuntimeRef,
		source:       source,
		bindingOrder: binding.order,
		sequence:     l.contextSequence,
		payload:      *usage.Context,
	}
	queue := s.contextProjections
	s.contextMu.Unlock()
	if queue == nil {
		return
	}
	select {
	case queue <- observation:
	default:
		slog.Warn("context usage projection dropped", "reason", "queue_full", "session_id", observation.sessionID)
	}
}

func (s *Service) runContextProjection() {
	defer close(s.contextProjectionDone)
	for {
		select {
		case <-s.contextProjectionStop:
			for {
				select {
				case observation := <-s.contextProjections:
					s.projectContextUsage(observation)
				default:
					return
				}
			}
		case observation := <-s.contextProjections:
			s.projectContextUsage(observation)
		}
	}
}

func (s *Service) projectContextUsage(observation contextObservation) {
	if s.meta == nil {
		return
	}
	for {
		if !s.contextObservationPending(observation) {
			return
		}
		r, err := s.meta.GetSession(resource.SessionRef{SessionID: observation.sessionID})
		if err != nil {
			slog.Warn("context usage projection read failed", "session_id", observation.sessionID, "error", err)
			return
		}
		if r.Metadata.UID != observation.uid || r.Metadata.Namespace != observation.namespace ||
			r.Metadata.Name != observation.sessionName || r.Status.SessionID != observation.sessionID {
			slog.Warn("context usage projection session mismatch", "session_id", observation.sessionID)
			return
		}
		s.contextCommitMu.Lock()
		if !s.contextObservationPending(observation) {
			s.contextCommitMu.Unlock()
			return
		}
		r.Status.ContextUsage = contextUsageSnapshot(observation.payload)
		_, err = s.meta.UpdateSession(r)
		switch {
		case err == nil:
			s.recordContextObservationLocked(observation)
			s.contextCommitMu.Unlock()
			return
		case errors.Is(err, store.ErrConflict):
			s.contextCommitMu.Unlock()
			continue
		default:
			s.contextCommitMu.Unlock()
			slog.Warn("context usage projection write failed", "session_id", observation.sessionID, "error", err)
			return
		}
	}
}

func (s *Service) contextObservationPending(observation contextObservation) bool {
	s.contextMu.Lock()
	defer s.contextMu.Unlock()
	binding, ok := s.contextBindings[observation.sessionID]
	return ok && binding.uid == observation.uid && binding.runtimeName == observation.runtimeName &&
		binding.order == observation.bindingOrder && binding.source.SameRun(observation.source) &&
		observation.sequence > binding.sequence
}

// recordContextObservationLocked requires contextCommitMu and records a
// successful commit only if the binding still owns this observation.
func (s *Service) recordContextObservationLocked(observation contextObservation) {
	s.contextMu.Lock()
	defer s.contextMu.Unlock()
	binding, ok := s.contextBindings[observation.sessionID]
	if !ok || binding.uid != observation.uid || binding.runtimeName != observation.runtimeName ||
		binding.order != observation.bindingOrder || !binding.source.SameRun(observation.source) ||
		observation.sequence <= binding.sequence {
		return
	}
	binding.sequence = observation.sequence
	binding.snapshot = contextUsageSnapshot(observation.payload)
	s.contextBindings[observation.sessionID] = binding
}

func contextUsageSnapshot(payload agent.ContextUsagePayload) *resource.ContextUsage {
	usage := &resource.ContextUsage{
		State:      resource.ContextUsageState(payload.State),
		Freshness:  resource.ContextUsageFresh,
		ObservedAt: payload.ObservedAt,
	}
	if payload.State == agent.ContextUsageUnknown {
		return usage
	}
	usage.UsedTokens = payload.UsedTokens
	usage.WindowTokens = payload.WindowTokens
	usage.UsedPercent = payload.UsedPercent
	usage.Model = payload.Model
	return usage
}

func (s *Service) contextUsageForRead(r resource.Session) resource.Session {
	if r.Status.ContextUsage == nil {
		return r
	}
	s.contextMu.Lock()
	binding, ok := s.contextBindings[r.Status.SessionID]
	fresh := ok && binding.uid == r.Metadata.UID && binding.runtimeName == r.Spec.RuntimeRef &&
		sameContextUsage(r.Status.ContextUsage, binding.snapshot)
	s.contextMu.Unlock()
	usage := *r.Status.ContextUsage
	if fresh {
		usage.Freshness = resource.ContextUsageFresh
	} else {
		usage.Freshness = resource.ContextUsageStale
	}
	r.Status.ContextUsage = &usage
	return r
}

// sameContextUsage proves that a stored snapshot is the exact observation the
// current attachment last committed successfully. observedAt is compared as
// part of that identity, never as an ordering key. If two commits produce the
// same state, observedAt and optional values (including nil versus zero), their
// externally observable snapshots are indistinguishable, so either write is a
// valid proof for that value.
func sameContextUsage(stored, committed *resource.ContextUsage) bool {
	if stored == nil || committed == nil || stored.State != committed.State || !stored.ObservedAt.Equal(committed.ObservedAt) {
		return false
	}
	return samePointer(stored.UsedTokens, committed.UsedTokens) &&
		samePointer(stored.WindowTokens, committed.WindowTokens) &&
		samePointer(stored.UsedPercent, committed.UsedPercent) &&
		samePointer(stored.Model, committed.Model)
}

func samePointer[T comparable](left, right *T) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (s *Service) stopContextProjection() error {
	if s.contextProjectionStop == nil {
		return nil
	}
	s.contextProjectionStopOnce.Do(func() { close(s.contextProjectionStop) })
	timer := time.NewTimer(contextProjectionCloseTimeout)
	defer timer.Stop()
	select {
	case <-s.contextProjectionDone:
		return nil
	case <-timer.C:
		return errors.New("context projection write still settling")
	}
}

func contextUsageStale(usage *resource.ContextUsage) *resource.ContextUsage {
	if usage == nil {
		return nil
	}
	copied := *usage
	copied.Freshness = resource.ContextUsageStale
	return &copied
}
