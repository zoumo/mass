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

// ReconcileOpening explicitly settles an uncertain identity write against its
// original native owner. It never opens another Agent or substitutes an ID.
func (s *Service) ReconcileOpening(ctx context.Context, name string, address runtime.Address) error {
	s.mu.Lock()
	run := s.runs[name]
	s.mu.Unlock()
	if run == nil {
		return errors.New("original runtime owner unavailable")
	}
	if err := lockOperation(ctx, &run.op); err != nil {
		return err
	}
	defer run.op.Unlock()
	key := addressKey(address)
	s.mu.Lock()
	op := run.pending[key]
	s.mu.Unlock()
	if op == nil {
		return errors.New("no original opening responsibility")
	}
	_, err := s.reconcileOpening(ctx, run, op)
	return err
}

func (s *Service) reconcileOpening(ctx context.Context, run *runBinding, op *opening) (resource.Session, error) {
	address := op.address
	key := addressKey(address)
	select {
	case <-op.done:
	case <-ctx.Done():
		return resource.Session{}, ctx.Err()
	}
	s.mu.Lock()
	if run.pending[key] != op {
		s.mu.Unlock()
		return resource.Session{}, errors.New("original opening responsibility changed")
	}
	native, released := op.native, op.released
	s.mu.Unlock()
	if native.SessionID == "" {
		if op.restoring && released {
			return s.restoreReleasedOpening(ctx, run, op, key)
		}
		return resource.Session{}, unknownOutcome("native_identity_unknown", "Native identity remains unknown; inspect state before further action")
	}
	if !released {
		if err := run.driver.CloseSession(ctx, native.SessionID); err != nil {
			return resource.Session{}, err
		}
		s.mu.Lock()
		op.released = true
		s.mu.Unlock()
	}
	// An illegal native identity was never eligible for persistence. Once the
	// original resource is released, discard its unpublished facts and reservation;
	// an existing persistent Session (on restore) remains untouched.
	if resource.ValidateSessionID(native.SessionID) != nil || op.restoring && native.SessionID != op.requested.Status.SessionID {
		if op.restoring {
			return s.restoreReleasedOpening(ctx, run, op, key)
		}
		s.mu.Lock()
		delete(run.pending, key)
		s.mu.Unlock()
		return resource.Session{}, nil
	}
	r, err := s.meta.GetSession(resource.SessionRef{Namespace: address.Namespace, Name: address.SessionName})
	if errors.Is(err, store.ErrNotFound) {
		s.mu.Lock()
		delete(run.pending, key)
		s.mu.Unlock()
		return resource.Session{}, nil
	}
	if err != nil {
		return resource.Session{}, err
	}
	if r.Status.SessionID != native.SessionID || op.restoring && r.Metadata.UID != op.requested.Metadata.UID {
		return resource.Session{}, errors.New("identity write conflicts with original native owner")
	}
	a, err := json.Marshal(r.Spec)
	if err != nil {
		return resource.Session{}, err
	}
	b, err := json.Marshal(op.requested.Spec)
	if err != nil {
		return resource.Session{}, err
	}
	if !bytes.Equal(a, b) {
		return resource.Session{}, errors.New("identity spec differs from original create")
	}
	s.mu.Lock()
	l := run.lanes[native.SessionID]
	if l == nil {
		op.buffering = true
		l = run.retiredSessionLane(r)
		fresh := l == nil
		if fresh {
			l = &lane{session: r, queue: make(chan delivery, laneRetentionCapacity), done: make(chan struct{})}
		}
		l.source = native.Source
		l.nativeClosed = false
		l.nativeCloseErr = nil
		l.closing = true
		l.releasing = true
		s.clearContextBindingLocked(l)
		run.lanes[native.SessionID] = l
		if fresh {
			go s.process(context.WithoutCancel(ctx), run, l)
		}
	} else if l.session.Metadata.UID != r.Metadata.UID || !l.source.SameRun(native.Source) {
		s.mu.Unlock()
		return resource.Session{}, errors.New("original lane replaced")
	}
	s.mu.Unlock()
	if err := s.flushOpening(ctx, run, l, op); err != nil {
		return resource.Session{}, err
	}
	if _, err = s.sessionStatus(resource.SessionRef{SessionID: native.SessionID}, func(r *resource.Session) { r.Status.State = "closing" }); err != nil {
		return resource.Session{}, err
	}
	reason := ""
	if runtime.ExitedRuntimeProcess(ctx, run.driver) != nil {
		reason = resource.SessionReasonOwnerReleased
	} else if op.restoring && op.requested.Status.State == "offline" {
		reason = op.requested.Status.Reason
	}
	return s.settleReleasedLane(ctx, run, l, releasedLaneSettlement{
		reason:             reason,
		requirePublication: true,
		retirePendingLocked: func() {
			delete(run.pending, key)
		},
	})
}

func (s *Service) restoreReleasedOpening(ctx context.Context, run *runBinding, op *opening, key string) (resource.Session, error) {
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
	if err := s.settleFailedRestore(ctx, run, op, key); err != nil {
		return resource.Session{}, err
	}
	return r, nil
}

func (s *Service) settleExitedOpening(ctx context.Context, run *runBinding, op *opening) (resource.Session, error) {
	key := addressKey(op.address)
	s.mu.Lock()
	current := run.pending[key] == op
	s.mu.Unlock()
	if !current {
		return resource.Session{}, nil
	}
	if err := s.closePendingTarget(ctx, run, op); err != nil {
		return resource.Session{}, err
	}
	s.mu.Lock()
	op.released = true
	if !op.restoring && op.requested.Status.SessionID == "" {
		delete(run.pending, key)
		s.mu.Unlock()
		return resource.Session{}, nil
	}
	s.mu.Unlock()
	return s.reconcileOpening(ctx, run, op)
}

// Stop owns the drained admission gate. Move a proven failed resume to its
// closing delivery lane before releasing the native binding or draining stop.
func (s *Service) adoptExitedResumeForStop(ctx context.Context, run *runBinding, op *opening, runtimeExited bool) (bool, error) {
	key := addressKey(op.address)
	s.mu.Lock()
	native := op.native
	exited := runtimeExited || run.processExited || op.processExited
	eligible := run.pending[key] == op && op.hasFailedResumeBinding() && run.lanes[native.SessionID] == nil
	s.mu.Unlock()
	if !eligible {
		return false, nil
	}
	if !exited {
		observer, ok := run.driver.(runtime.SessionProcessLifecycle)
		if !ok || !sessionExitKnown(ctx, observer, native) {
			return false, nil
		}
	}

	s.mu.Lock()
	op.processExited = true
	s.mu.Unlock()
	current, err := s.GetSession(resource.SessionRef{SessionID: native.SessionID})
	if err != nil {
		return false, err
	}
	_, err = s.settlePendingEvents(ctx, run, op, key, current)
	return err == nil, err
}

// Driver Close can wait for the shared reader to Flush facts from any Session.
// Release Resume's admission gate if the reader pauses, so lifecycle
// settlement can continue from the original owners and their retained facts.
func (s *Service) tryCloseResumeBinding(ctx context.Context, run *runBinding, op *opening, native runtime.DriverSession) (bool, error) {
	owner, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	s.mu.Lock()
	if run.blocked != nil {
		s.mu.Unlock()
		return false, errDeliveryCapacity
	}
	op.cancelClose = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		op.cancelClose = nil
		s.mu.Unlock()
	}()
	return runtime.CloseBoundSessionWithExit(owner, run.driver, native.SessionID, native.Source)
}

func (o *opening) hasFailedResumeBinding() bool {
	native := o.native
	return o.restoring && o.operationErr != nil && native.SessionID == o.requested.Status.SessionID &&
		resource.ValidateSessionID(native.SessionID) == nil && native.Source.SameRun(native.Source)
}

func (run *runBinding) retiredSessionLane(r resource.Session) *lane {
	for _, previous := range run.retired {
		if previous.session.Status.SessionID == r.Status.SessionID && previous.session.Metadata.UID == r.Metadata.UID {
			return previous
		}
	}
	return nil
}

// Keep the admitted order for verified sources. An unrelated source cannot
// poison a failed resume, but inconsistent routing from its own source stays
// unresolved. A known retired source must still use its original owner's queue.
func (o *opening) closingFacts(run *runBinding, previous *lane, r resource.Session, retained *retainedDelivery) ([]events.StreamItem, error) {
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
		retired := run.retired[route.Source.WithWork("")]
		matches := sessionRouteMatches(route, r)
		switch {
		case current && matches, !current && matches && retired != nil && retired == previous:
			facts = append(facts, e)
		case current, !failedResume, matches && retired != nil && retired.session.Metadata.UID == r.Metadata.UID:
			return nil, errors.New("pending event source mismatch")
		}
	}
	return facts, nil
}

func sessionRouteMatches(route events.StreamRoute, r resource.Session) bool {
	return route.SessionID == r.Status.SessionID && route.Namespace == r.Metadata.Namespace && route.SessionName == r.Metadata.Name
}

// A restoring Session keeps all arriving sources in its original bounded buffer
// until the buffered prefix has entered the one delivery queue. Never wait for
// queue capacity while holding the Service mutex: its consumer also needs it.
func (s *Service) flushOpening(ctx context.Context, run *runBinding, l *lane, op *opening) error {
	for {
		s.mu.Lock()
		retained := run.blocked
		if retained != nil && retained.opening != op {
			retained = nil
		}
		if len(op.events) == 0 && retained == nil {
			op.buffering = false
			err := op.err
			if err != nil {
				l.err = errors.Join(l.err, err)
			}
			s.mu.Unlock()
			return err
		}
		batch := op.events
		op.events = nil
		// Only the last batch handed over after a reader pause can restart
		// the reader. Keep the trailing fact after the buffered prefix.
		if retained != nil {
			batch = append(batch, retained.entry.item)
		}
		s.mu.Unlock()
		for i, e := range batch {
			s.mu.Lock()
			route := e.Route()
			valid := sessionRouteMatches(route, l.session) && (l.source.SameRun(route.Source) || run.retired[route.Source.WithWork("")] == l)
			var entry delivery
			if valid {
				entry = s.admitDeliveryLocked(l, e)
			}
			s.mu.Unlock()
			var err error
			if !valid {
				err = errors.New("opening event source mismatch")
			} else {
				select {
				case l.queue <- entry:
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			if err != nil {
				s.mu.Lock()
				end := len(batch)
				if retained != nil {
					end-- // The paused fact is still held by run.blocked.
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
			op.buffering = false
			s.restartReaderLocked(ctx, run, retained)
			err := op.err
			l.err = errors.Join(l.err, err)
			s.mu.Unlock()
			return err
		}
	}
}

// A failed restore does not own the retired run's already accepted facts. Return
// those facts to its original queue before releasing the reservation. Facts from
// an explicitly rejected identity are unpublished; an unproven source stays owned.
func (s *Service) settleFailedRestore(ctx context.Context, run *runBinding, op *opening, key string) error {
	for {
		s.mu.Lock()
		if run.pending[key] != op {
			s.mu.Unlock()
			return errors.New("original opening responsibility changed")
		}
		if err := run.admissionError(); err != nil {
			s.mu.Unlock()
			return err
		}
		if len(op.events) == 0 {
			delete(run.pending, key)
			s.mu.Unlock()
			return nil
		}
		e := op.events[0]
		route := e.Route()
		original := run.retired[route.Source.WithWork("")]
		rejected := op.native.SessionID != "" && op.native.SessionID != op.requested.Status.SessionID && op.native.Source.SameRun(route.Source) && route.SessionID == op.native.SessionID
		if original == nil && !rejected {
			s.mu.Unlock()
			return &runtime.OperationError{Code: "outcome_unknown", Reason: "restore_facts_unsettled", Message: "Unpublished restore facts remain with the original operation"}
		}
		s.mu.Unlock()
		if original != nil {
			select {
			case original.queue <- delivery{item: e}:
			case <-ctx.Done():
				return fmtUnknown(ctx.Err())
			}
		}
		s.mu.Lock()
		op.events = op.events[1:]
		s.mu.Unlock()
	}
}
