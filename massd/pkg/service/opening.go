package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

var errOpeningOwnerChanged = errors.New("original opening responsibility changed")

// ReconcileOpening explicitly settles an uncertain identity write against its
// original native owner. It never opens another Agent or substitutes an ID.
func (s *Service) ReconcileOpening(ctx context.Context, name string, address runtime.Address) error {
	s.mu.Lock()
	run := s.runs[name]
	if run == nil {
		s.mu.Unlock()
		return errors.New("original runtime owner unavailable")
	}
	op := run.pending[addressKey(address)]
	s.mu.Unlock()
	if op == nil {
		return errors.New("no original opening responsibility")
	}
	_, err := s.reconcileOpening(ctx, run, op, false)
	return err
}

func (s *Service) openingCurrentLocked(run *runBinding, op *opening) bool {
	return s.runs[run.runtimeName] == run && run.pending[addressKey(op.address)] == op
}

func (s *Service) reconcileOpening(ctx context.Context, run *runBinding, op *opening, stopOwnsSessions bool) (resource.Session, error) {
	address := op.address
	key := addressKey(address)
	select {
	case <-op.done:
	case <-ctx.Done():
		return resource.Session{}, ctx.Err()
	}
	s.mu.Lock()
	if !s.openingCurrentLocked(run, op) {
		s.mu.Unlock()
		return resource.Session{}, errOpeningOwnerChanged
	}
	native, released := op.native, op.released
	s.mu.Unlock()
	if op.handoff {
		if err := lockOperation(ctx, &run.op); err != nil {
			return resource.Session{}, err
		}
		defer run.op.Unlock()
		return resource.Session{}, s.discardHandoffOpening(ctx, run, op, released)
	}
	if native.SessionID == "" && (!op.restoring || !released) {
		return resource.Session{}, unknownOutcome("native_identity_unknown", "Native identity remains unknown; inspect state before further action")
	}
	invalidNative := resource.ValidateSessionID(native.SessionID) != nil || op.restoring && native.SessionID != op.requested.Status.NativeID
	var r resource.Session
	var lookupErr error
	if !invalidNative {
		r, lookupErr = s.meta.GetSession(resource.SessionRef{Namespace: address.Namespace, Name: address.SessionName})
	}
	if !stopOwnsSessions {
		s.mu.Lock()
		current := s.openingCurrentLocked(run, op)
		s.mu.Unlock()
		if !current {
			return resource.Session{}, errOpeningOwnerChanged
		}
		unlock, err := s.sessionOperation(op.requested.Status.SessionID)
		if err != nil {
			return resource.Session{}, err
		}
		defer unlock()
		if err := lockOperation(ctx, &run.op); err != nil {
			return resource.Session{}, err
		}
		defer run.op.Unlock()
	}
	s.mu.Lock()
	if !s.openingCurrentLocked(run, op) {
		s.mu.Unlock()
		return resource.Session{}, errOpeningOwnerChanged
	}
	released = op.released
	s.mu.Unlock()
	if !released {
		if err := op.binding.release(ctx, false); err != nil {
			return resource.Session{}, err
		}
		s.mu.Lock()
		if !s.openingCurrentLocked(run, op) {
			s.mu.Unlock()
			return resource.Session{}, errOpeningOwnerChanged
		}
		op.released = true
		s.mu.Unlock()
	}
	// An illegal native identity was never eligible for persistence. Once the
	// original resource is released, discard its unpublished facts and reservation;
	// an existing persistent Session (on restore) remains untouched.
	if invalidNative && op.restoring {
		return s.restoreReleasedOpening(run, op, key)
	}
	if invalidNative || errors.Is(lookupErr, store.ErrNotFound) {
		s.mu.Lock()
		if !s.openingCurrentLocked(run, op) {
			s.mu.Unlock()
			return resource.Session{}, errOpeningOwnerChanged
		}
		if op.restoring && op.hasPendingDelivery() {
			s.mu.Unlock()
			return resource.Session{}, unsettledRestoreDelivery()
		}
		delete(run.pending, key)
		s.mu.Unlock()
		return resource.Session{}, nil
	}
	if lookupErr != nil {
		return resource.Session{}, lookupErr
	}
	if r.Status.NativeID != native.SessionID || r.Status.SessionID != op.requested.Status.SessionID ||
		op.restoring && r.Metadata.UID != op.requested.Metadata.UID {
		return resource.Session{}, errors.New("identity write conflicts with original native owner")
	}
	a, err := json.Marshal(r.Spec)
	if err != nil {
		return resource.Session{}, err
	}
	// Visibility can change independently while an identity write is unsettled.
	requested := op.requested.Spec
	requested.Archived = r.Spec.Archived
	b, err := json.Marshal(requested)
	if err != nil {
		return resource.Session{}, err
	}
	if !bytes.Equal(a, b) {
		return resource.Session{}, errors.New("identity spec differs from original create")
	}
	s.mu.Lock()
	if !s.openingCurrentLocked(run, op) {
		s.mu.Unlock()
		return resource.Session{}, errOpeningOwnerChanged
	}
	l := run.lanes[r.Status.SessionID]
	if l == nil {
		op.buffering = true
		l = &lane{session: r, ledger: &dialogueState{}, queue: newDeliveryQueue(laneRetentionCapacity), done: make(chan struct{})}
		l.binding = op.binding
		l.source = native.Source
		l.nativeClosed = true
		l.nativeCloseErr = nil
		l.lastWorkState = workStateFromPersisted(r.Status)
		l.workStateCaptured = true
		l.closing = true
		l.releasing = true
		s.clearContextBindingLocked(l)
		run.lanes[r.Status.SessionID] = l
		go s.process(context.WithoutCancel(ctx), run, l)
	} else if l.binding != op.binding || l.session.Metadata.UID != r.Metadata.UID || !l.source.SameRun(native.Source) {
		s.mu.Unlock()
		return resource.Session{}, errors.New("original lane replaced")
	}
	s.mu.Unlock()
	if err := s.flushOpening(ctx, run, l, op); err != nil {
		return resource.Session{}, err
	}
	s.mu.Lock()
	captured := l.captureWorkStateLocked(r)
	s.mu.Unlock()
	if _, err = s.sessionStatus(resource.SessionRef{SessionID: r.Status.SessionID}, func(r *resource.Session) {
		r.Status.State = "closing"
		r.Status.LastWorkState = captured
	}); err != nil {
		return resource.Session{}, err
	}
	reason := ""
	if runtime.ExitedRuntimeProcess(ctx, run.core) != nil {
		reason = resource.SessionReasonOwnerReleased
	} else if op.restoring && op.requested.Status.State == "offline" {
		reason = op.requested.Status.Reason
	}
	return s.settleReleasedLane(ctx, run, l, releasedLaneSettlement{
		reason:             reason,
		requirePublication: true,
		retirePendingLocked: func() {
			if s.openingCurrentLocked(run, op) {
				delete(run.pending, key)
			}
		},
	})
}

func (s *Service) restoreReleasedOpening(run *runBinding, op *opening, key string) (resource.Session, error) {
	r, err := s.updateSession(resource.SessionRef{SessionID: op.requested.Status.SessionID}, func(r *resource.Session) bool {
		if r.Metadata.UID != op.requested.Metadata.UID {
			return false
		}
		r.Status = op.requested.Status
		return true
	})
	if err != nil {
		return resource.Session{}, err
	}
	if r.Metadata.UID != op.requested.Metadata.UID {
		return resource.Session{}, errors.New("original restore identity changed")
	}
	if err := s.settleFailedRestore(run, op, key); err != nil {
		return resource.Session{}, err
	}
	return r, nil
}

func (s *Service) settleExitedOpening(ctx context.Context, run *runBinding, op *opening) (resource.Session, error) {
	key := addressKey(op.address)
	s.mu.Lock()
	current := s.openingCurrentLocked(run, op)
	s.mu.Unlock()
	if !current {
		return resource.Session{}, nil
	}
	if err := s.closePendingTarget(ctx, run, op); err != nil {
		return resource.Session{}, err
	}
	s.mu.Lock()
	if !s.openingCurrentLocked(run, op) {
		s.mu.Unlock()
		return resource.Session{}, nil
	}
	op.released = true
	if !op.restoring && op.requested.Status.NativeID == "" {
		delete(run.pending, key)
		s.mu.Unlock()
		return resource.Session{}, nil
	}
	s.mu.Unlock()
	return s.reconcileOpening(ctx, run, op, true)
}

// Stop owns the drained admission gate. Move a proven failed resume to its
// closing delivery lane before releasing the native binding or draining stop.
func (s *Service) adoptExitedResumeForStop(ctx context.Context, run *runBinding, op *opening, runtimeExited bool) (bool, error) {
	key := addressKey(op.address)
	sessionID := op.requested.Status.SessionID
	s.mu.Lock()
	exited := runtimeExited || run.processExited || op.processExited || op.released
	eligible := run.pending[key] == op && op.hasFailedResumeBinding() && run.lanes[sessionID] == nil
	s.mu.Unlock()
	if !eligible {
		return false, nil
	}
	if !exited && !op.binding.terminal(ctx) {
		return false, nil
	}
	s.mu.Lock()
	op.processExited = true
	s.mu.Unlock()
	current, err := s.readSession(resource.SessionRef{SessionID: sessionID})
	if err != nil {
		return false, err
	}
	_, err = s.settlePendingEvents(ctx, run, op, key, current)
	return err == nil, err
}

func (s *Service) tryCloseResumeBinding(ctx context.Context, op *opening) (bool, error) {
	return op.binding.terminal(ctx), s.releaseOpening(ctx, op)
}

func (s *Service) releaseOpening(ctx context.Context, op *opening) error {
	owner, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	s.mu.Lock()
	if op.binding.blocked != nil {
		s.mu.Unlock()
		return errDeliveryCapacity
	}
	op.cancelClose = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		op.cancelClose = nil
		s.mu.Unlock()
	}()
	return op.binding.release(owner, false)
}

func (o *opening) hasFailedResumeBinding() bool {
	return o.operationErr != nil && o.hasVerifiedRestore()
}

func (o *opening) hasVerifiedRestore() bool {
	native := o.native
	return o.restoring && native.SessionID == o.requested.Status.NativeID &&
		resource.ValidateSessionID(native.SessionID) == nil && native.Source.SameRun(native.Source)
}

func (o *opening) hasInterruptedRestore() bool {
	return o.streamInterrupted && o.hasVerifiedRestore()
}

func (o *opening) retainedTail() *retainedDelivery {
	if o.binding != nil && o.binding.blocked != nil && o.binding.blocked.opening == o {
		return o.binding.blocked
	}
	return nil
}

func (o *opening) hasPendingDelivery() bool {
	return len(o.events) != 0 || o.retainedTail() != nil || o.hasInterruptedRestore()
}

func (o *opening) failedRestoreDeliveryPending() bool {
	if !o.hasPendingDelivery() {
		return false
	}
	if o.native.SessionID == "" || o.native.SessionID == o.requested.Status.NativeID || o.retainedTail() != nil {
		return true
	}
	for _, item := range o.events {
		route := item.Route()
		if !o.native.Source.SameRun(route.Source) || route.SessionID != o.native.SessionID {
			return true
		}
	}
	return false
}

func unsettledRestoreDelivery() error {
	return unknownOutcome("restore_facts_unsettled", "Unpublished restore delivery remains with the original operation")
}

func (o *opening) closingFacts(r resource.Session, retained *retainedDelivery) ([]events.StreamItem, error) {
	count := len(o.events)
	if retained != nil {
		count++
	}
	facts := make([]events.StreamItem, 0, count)
	failedResume := o.hasFailedResumeBinding()
	for i := range count {
		var e events.StreamItem
		if i < len(o.events) {
			e = o.events[i]
		} else {
			e = retained.entry.item
		}
		route := e.Route()
		current := o.native.Source.SameRun(route.Source)
		matches := sessionRouteMatches(route, r)
		switch {
		case current && matches:
			facts = append(facts, e)
		case current, !failedResume:
			return nil, errors.New("pending event source mismatch")
		}
	}
	return facts, nil
}

func sessionRouteMatches(route events.StreamRoute, r resource.Session) bool {
	return route.SessionID == r.Status.NativeID && route.Namespace == r.Metadata.Namespace && route.SessionName == r.Metadata.Name
}

// A restoring Session keeps all arriving sources in its original bounded buffer
// until the buffered prefix has entered the one delivery queue. Never wait for
// queue capacity while holding the Service mutex: its consumer also needs it.
func (s *Service) flushOpening(ctx context.Context, run *runBinding, l *lane, op *opening) error {
	for {
		s.mu.Lock()
		if l.commitErr != nil {
			err := l.commitErr
			s.mu.Unlock()
			return err
		}
		retained := op.retainedTail()
		if len(op.events) == 0 && retained == nil {
			interrupted := op.hasInterruptedRestore()
			if interrupted {
				s.queueObservationGapLocked(run, l)
				op.streamInterrupted = false
				s.invalidateIdleLocked(l)
			}
			op.buffering = false
			err := op.err
			if err != nil {
				l.err = errors.Join(l.err, err)
			}
			s.mu.Unlock()
			if interrupted {
				go s.observationLost(run, l, runtime.SessionInfo{SessionID: l.session.Status.SessionID, Source: l.source})
			}
			return err
		}
		batch := op.events
		op.events = nil
		// Only the last batch handed over after a reader pause can restart
		// the reader. Keep the trailing fact after the buffered prefix.
		if retained != nil {
			batch = append(batch, retained.entry.item)
		}
		if l.deliveryFailed == nil {
			l.deliveryFailed = make(chan struct{})
		}
		failed := l.deliveryFailed
		s.mu.Unlock()
		for i, e := range batch {
			s.mu.Lock()
			route := e.Route()
			valid := sessionRouteMatches(route, l.session) && l.source.SameRun(route.Source)
			if !valid {
				op.err = errors.Join(op.err, errors.New("opening event source mismatch"))
				s.mu.Unlock()
				continue
			}
			entry := s.admitDeliveryLocked(l, e)
			s.mu.Unlock()
			var err error
			select {
			case l.queue.items <- entry:
				l.queue.wake()
			case <-failed:
				err = runtime.FailedPrecondition("original history commit requires explicit reconciliation")
			case <-ctx.Done():
				err = ctx.Err()
			}
			if err != nil {
				s.mu.Lock()
				if entry.business {
					l.queue.adjustBusiness(-1)
				}
				end := len(batch)
				if retained != nil {
					end-- // The paused fact is still held by op.binding.blocked.
				}
				op.events = append(batch[i:end], op.events...)
				op.err = err
				l.err = errors.Join(l.err, err)
				s.mu.Unlock()
				return err
			}
		}
		if retained != nil {
			s.mu.Lock()
			retained.resumeLocked()
			s.mu.Unlock()
		}
	}
}

func (s *Service) settleFailedRestore(run *runBinding, op *opening, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.openingCurrentLocked(run, op) {
		return errOpeningOwnerChanged
	}
	if err := run.admissionError(); err != nil {
		return err
	}
	if !op.released || op.failedRestoreDeliveryPending() {
		return unsettledRestoreDelivery()
	}
	delete(run.pending, key)
	return nil
}
