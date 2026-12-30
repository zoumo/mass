package service

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const sessionCloseFailed = "session_close_failed"

func closeOperationError() error {
	return &runtime.OperationError{
		Code:    "outcome_unknown",
		Reason:  sessionCloseFailed,
		Message: "Session close did not complete; inspect state before retrying",
	}
}

func (s *Service) CloseSession(ctx context.Context, ref resource.SessionRef) (resource.Session, error) {
	return s.CloseSessionWithPrecondition(ctx, ref, nil)
}

// CloseSessionWithPrecondition optionally rejects a close after the Session
// changed from the caller's inspected resource version. The check runs inside
// the same sessionOperation as close, after the acceptance fence is established.
func (s *Service) CloseSessionWithPrecondition(ctx context.Context, ref resource.SessionRef, precondition *resource.SessionClosePrecondition) (resource.Session, error) {
	if err := ctx.Err(); err != nil {
		return resource.Session{}, err
	}
	if precondition != nil && precondition.ResourceVersion == "" {
		return resource.Session{}, runtime.InvalidArgument("resourceVersion must not be empty")
	}
	return awaitSessionLifecycle(ctx, func(owner context.Context) (resource.Session, error) {
		return s.closeSession(owner, ref, precondition, closeOnly)
	})
}

func (s *Service) closeSession(ctx context.Context, ref resource.SessionRef, precondition *resource.SessionClosePrecondition, mode closeMode) (_ resource.Session, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.close")
	span.SetAttributes(attribute.String("trigger", "explicit"))
	defer func() { finishOperation(span, resultErr, "") }()
	r, err := s.readSession(ref)
	if err != nil {
		return r, err
	}
	if precondition == nil {
		// A join may use the first identity lookup. A new Close must fence
		// admission before it reads this Session again.
		attempt, err := s.joinClosingHistory(ctx, r)
		if err != nil {
			return r, closeOperationError()
		}
		if attempt != nil {
			if attempt.drainRetry == nil && (attempt.err != nil || mode == closeOnly) {
				return attempt.value, attempt.err
			}
			// Continue a bounded drain or acquire the fence for the archive
			// commit after joining an already successful close.
			return s.closeResolvedSession(ctx, r, nil, nil, attempt.drainRetry, mode)
		}
	}
	return s.closeResolvedSession(ctx, r, precondition, nil, nil, mode)
}

func (s *Service) closeSessionWithGuard(ctx context.Context, ref resource.SessionRef, guard func(resource.Session, bool) bool) (resource.Session, error) {
	r, err := s.readSession(ref)
	if err != nil {
		return r, err
	}
	return s.closeResolvedSession(ctx, r, nil, guard, nil, closeOnly)
}

type closeMode int

const (
	closeOnly closeMode = iota
	archiveIdle
	archiveForce
)

func (s *Service) closeResolvedSession(ctx context.Context, r resource.Session, precondition *resource.SessionClosePrecondition, guard func(resource.Session, bool) bool, drainRetry *closeBinding, mode closeMode) (value resource.Session, resultErr error) {
	id := r.Status.SessionID
	original := r
	ref := resource.SessionRef{SessionID: id}
	ctx = closetrace.Bind(ctx, id, "")
	var eligible func(queued bool) bool
	if guard != nil {
		eligible = func(queued bool) bool { return guard(r, queued) }
	}
	finish := closetrace.Start(ctx, "session_operation")
	unlock, err := s.sessionOperationGuarded(id, true, eligible)
	finish(err)
	if err != nil {
		return r, err
	}
	keepCloseFence := true
	defer func() { unlock(keepCloseFence) }()
	// Keep the admission fence through both writes, after releasing runtime admission.
	if mode != closeOnly {
		defer func() {
			if resultErr == nil && value.Status.State == "offline" {
				value, resultErr = s.commitArchive(ctx, ref, true)
			}
		}()
	}

	r, err = s.readSession(ref)
	if err != nil {
		if drainRetry != nil {
			keepCloseFence = false
			return r, closeOperationError()
		}
		return r, s.failClose(ctx, ref, err)
	}
	if !sameSessionRoute(original, r) {
		keepCloseFence = false
		return r, runtime.FailedPrecondition("Session target changed before close")
	}
	if precondition != nil && (r.Status.SessionID != id || r.Metadata.ResourceVersion != precondition.ResourceVersion) {
		keepCloseFence = false
		return r, errors.Join(runtime.ErrFailedPrecondition, &runtime.OperationError{
			Code: "conflict", Reason: "session_resource_version_conflict",
			Message: "Session identity or resourceVersion changed before close",
		})
	}
	prior := r.Status.State
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	if drainRetry != nil && !drainRetry.currentLocked(run, r) {
		s.mu.Unlock()
		keepCloseFence = false
		if r.Metadata.UID == drainRetry.lane.session.Metadata.UID && prior == "offline" {
			return r, nil
		}
		return r, closeOperationError()
	}
	s.mu.Unlock()
	if mode != closeOnly && prior == "offline" && !unresolvedHistoryLoad(r) {
		return r, nil
	}
	if mode == archiveIdle && prior != "closing" && s.archiveBusy(run, r) {
		keepCloseFence = false
		return r, runtime.FailedPrecondition("session has active work; use force to archive")
	}
	if run != nil && guard == nil {
		s.mu.Lock()
		s.invalidateIdleLocked(run.lanes[id])
		s.mu.Unlock()
	}
	if run == nil {
		return s.closeWithoutHandle(ctx, ref, r, prior, false, false)
	}
	ctx = closetrace.Bind(ctx, id, providerAttribute(run.provider).Value.AsString())
	defer s.traceRetainedCloseDelivery(ctx, run)
	finish = closetrace.Start(ctx, "runtime_admission")
	run.admission.RLock()
	nativeReleaseFailed := false
	defer func() {
		if !nativeReleaseFailed {
			run.admission.RUnlock()
			return
		}
		// A Stop already waiting for this admission gets the Close result.
		// A later Stop may explicitly retry the unresolved release.
		s.mu.Lock()
		if run.stopInProgressLocked() && !run.stop.ownsSessions && run.stop.closeReleaseErr == nil {
			run.stop.closeReleaseErr = resultErr
		}
		run.admission.RUnlock()
		s.mu.Unlock()
	}()
	finish(nil)

	r, err = s.readSession(ref)
	if err != nil {
		return r, s.failClose(ctx, ref, err)
	}
	address := runtime.Address{Namespace: r.Metadata.Namespace, SessionName: r.Metadata.Name}
	key := addressKey(address)
	var (
		sdkSampledFor        *lane
		sdkVersion           uint64
		sdkState             events.SessionState
		hasCapturedWorkState bool
		capturedWorkState    events.SessionState
	)
	s.mu.Lock()
	if probe := run.lanes[id]; probe.canSampleBindingStatusLocked(run) {
		sdkSampledFor = probe
		sdkVersion = probe.stateVersion
		binding := probe.binding
		s.mu.Unlock()
		sdkState = binding.Status().State
		s.mu.Lock()
	}
	l := run.lanes[id]
	pending := run.pending[key]
	if attempt := run.stop; attempt != nil && attempt.ownsSessions && (run.stopInProgressLocked() || run.drained) {
		sameOwner := (l == nil || l.session.Metadata.UID == r.Metadata.UID) &&
			(pending == nil || !pending.restoring || pending.requested.Metadata.UID == r.Metadata.UID)
		// Reconciliation can retire an opening after the Session read above.
		hasOwner := l != nil || pending != nil
		s.mu.Unlock()
		if guard == nil && sameOwner {
			if hasOwner {
				return s.awaitStoppedSession(ctx, run, attempt, r)
			}
			if r.Status.State == "offline" {
				return r, nil
			}
		}
		return r, runtime.FailedPrecondition("Runtime stop owns Session settlement")
	}
	if s.runs[r.Spec.RuntimeRef] != run {
		s.mu.Unlock()
		return r, runtime.FailedPrecondition("runtime ownership changed during close")
	}
	if guard != nil && !guard(r, false) {
		s.mu.Unlock()
		keepCloseFence = false
		return r, errSessionOperationGuardRejected
	}
	if l != nil {
		if l == sdkSampledFor && !run.processExited && !l.processExited {
			capturedWorkState = l.captureWorkStateWithSampleLocked(r, sdkState, sdkVersion)
		} else {
			capturedWorkState = l.captureWorkStateLocked(r)
		}
		hasCapturedWorkState = true
		stopIdleTimerLocked(l)
		l.closing = true
		l.releasing = true
	}
	flushUsage := s.detachUsageLocked(l)
	s.mu.Unlock()
	flushUsage()
	if l == nil && pending == nil {
		return s.closeWithoutHandle(ctx, ref, r, prior, true, false)
	}
	failClose := func(cause error) error {
		return s.failCloseWithWorkState(ctx, ref, cause, hasCapturedWorkState, capturedWorkState)
	}
	finish = closetrace.Start(ctx, "closing_commit")
	_, err = s.sessionStatus(ref, func(r *resource.Session) {
		if hasCapturedWorkState {
			r.Status.LastWorkState = capturedWorkState
		} else {
			r.Status.LastWorkState = workStateFromPersisted(r.Status)
		}
		r.Status.State = "closing"
		r.Status.Reason = ""
	})
	finish(err)
	if err != nil {
		return r, failClose(err)
	}

	adoptedPending := false
	if l == nil {
		finish = closetrace.Start(ctx, "pending_owner")
		select {
		case <-pending.done:
			finish(nil)
		case <-ctx.Done():
			finish(ctx.Err())
			return r, failClose(ctx.Err())
		}
		r, err = s.readSession(ref)
		if err != nil {
			return r, failClose(err)
		}
		var (
			pendingSampledFor *lane
			pendingVersion    uint64
			pendingSDKState   events.SessionState
		)
		s.mu.Lock()
		if probe := run.lanes[id]; probe.canSampleBindingStatusLocked(run) {
			pendingSampledFor = probe
			pendingVersion = probe.stateVersion
			binding := probe.binding
			s.mu.Unlock()
			pendingSDKState = binding.Status().State
			s.mu.Lock()
		}
		l = run.lanes[id]
		if l != nil {
			if l == pendingSampledFor && !run.processExited && !l.processExited {
				capturedWorkState = l.captureWorkStateWithSampleLocked(r, pendingSDKState, pendingVersion)
			} else {
				capturedWorkState = l.captureWorkStateLocked(r)
			}
			hasCapturedWorkState = true
			l.closing = true
			l.releasing = true
		}
		flushUsage = s.detachUsageLocked(l)
		interruptPending := mode == archiveForce && !pending.released && pending.binding != nil && pending.native.SessionID == r.Status.NativeID
		hasDeliveryOwner := pending.hasPendingDelivery() || pending.processExited || pending.hasFailedResumeBinding()
		s.mu.Unlock()
		flushUsage()
		if l != nil && r.Status.LastWorkState != capturedWorkState {
			if _, err = s.sessionStatus(ref, func(r *resource.Session) {
				if r.Status.State == "offline" {
					return
				}
				r.Status.LastWorkState = capturedWorkState
				r.Status.State = "closing"
			}); err != nil {
				return r, failClose(err)
			}
		}
		if l == nil && hasDeliveryOwner {
			finish = closetrace.Start(ctx, "pending_delivery")
			l, err = s.settlePendingEvents(ctx, run, pending, key, r)
			finish(err)
			if err != nil {
				return r, failClose(err)
			}
			adoptedPending = true
		}
		if l == nil {
			if interruptPending {
				interruptForArchive(ctx, pending.binding)
			}
			if err := s.closePendingTarget(ctx, run, pending); err != nil {
				nativeReleaseFailed = true
				return r, failClose(err)
			}
			s.mu.Lock()
			settled := openingSettled(pending)
			released := pending.released
			s.mu.Unlock()
			if released {
				closetrace.NativeReleased(ctx, true)
			}
			if !settled {
				return r, failClose(runtime.FailedPrecondition("original session responsibility remains unsettled"))
			}
			closed, closeErr := s.closeWithoutHandle(ctx, ref, r, prior, true, true)
			if closeErr == nil {
				s.mu.Lock()
				if run.pending[key] == pending {
					delete(run.pending, key)
				}
				s.mu.Unlock()
			}
			return closed, closeErr
		}
	}

	attempt := &laneClose{done: make(chan struct{})}
	s.mu.Lock()
	binding := closeBinding{run: run, lane: l, source: l.source}
	l.closeAttempt = attempt
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if l.closeAttempt == attempt {
			l.closeAttempt = nil
		}
		attempt.value, attempt.err = value, resultErr
		close(attempt.done)
		s.mu.Unlock()
	}()
	failLaneClose := func(cause error) error {
		s.mu.Lock()
		if l.closeAttempt == attempt {
			l.closeAttempt = nil
		}
		s.mu.Unlock()
		return failClose(cause)
	}

	if guard == nil || adoptedPending {
		if err := s.retryLaneHistory(ctx, l); err != nil {
			return r, failLaneClose(err)
		}
		s.mu.Lock()
		buffering := pending != nil && pending.binding == l.binding && pending.buffering
		s.mu.Unlock()
		if buffering {
			err := s.flushOpening(ctx, run, l, pending)
			s.mu.Lock()
			buffering = pending.buffering
			s.mu.Unlock()
			if buffering {
				return r, failLaneClose(err)
			}
		}
		s.mu.Lock()
		retained := l.binding.blocked
		l.settlingDelivery = true
		matches := retained != nil && retained.ownedBy(run, l)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			l.settlingDelivery = false
			s.mu.Unlock()
		}()
		if retained != nil && retained.entry.item.Route().SessionID == id {
			if !matches {
				return r, failLaneClose(runtime.FailedPrecondition("retained delivery belongs to another owner"))
			}
			finish = closetrace.Start(ctx, "retained_delivery_handoff")
			err = s.handoffDelivery(ctx, run, retained)
			finish(err)
			if err != nil {
				return r, failLaneClose(err)
			}
		}
	}
	s.mu.Lock()
	openingDeliveryPending := pending != nil && pending.restoring && run.pending[key] == pending &&
		(pending.buffering || pending.hasPendingDelivery())
	s.mu.Unlock()
	if openingDeliveryPending {
		return r, failLaneClose(runtime.FailedPrecondition("original opening delivery remains unsettled"))
	}
	finish = closetrace.Start(ctx, "lane_seal")
	err = s.sealLane(ctx, l)
	finish(err)
	if err != nil {
		return r, failLaneClose(err)
	}
	if mode == archiveForce {
		interruptForArchive(ctx, l.binding)
	}
	loadClosed, err := s.closeHistoryLoad(ctx, run, l, true)
	if err != nil {
		l.load.mu.Lock()
		nativeReleaseFailed = l.load.cleanupErr != nil
		l.load.mu.Unlock()
		return r, failLaneClose(err)
	}
	if loadClosed {
		s.mu.Lock()
		l.nativeClosed = true
		s.mu.Unlock()
	}
	s.mu.Lock()
	nativeClosed, nativeCloseErr := l.nativeClosed, l.nativeCloseErr
	s.mu.Unlock()
	if !nativeClosed {
		finish = closetrace.Start(ctx, "session_close")

		closeErr := l.binding.release(ctx, false)
		exited := l.binding.exited(ctx)
		finish(closeErr)
		nativeCloseErr = closeErr
		nativeClosed = closeErr == nil || errors.Is(closeErr, runtime.ErrResourcesReleased)
		s.mu.Lock()
		l.processExited = l.processExited || exited
		l.nativeClosed = nativeClosed
		if nativeClosed {
			l.nativeCloseErr = closeErr
		}
		s.mu.Unlock()
	}
	closetrace.NativeReleased(ctx, nativeClosed)
	if nativeCloseErr != nil {
		nativeReleaseFailed = !nativeClosed
		return r, failLaneClose(nativeCloseErr)
	}
	closed, err := s.settleReleasedLane(ctx, run, l, releasedLaneSettlement{
		reason:             resource.SessionReasonOwnerReleased,
		requirePublication: true,
		retirePendingLocked: func() {
			if run.pending[key] == pending {
				delete(run.pending, key)
			}
		},
	})
	if err != nil {
		if ctxErr := ctx.Err(); guard != nil && ctxErr != nil && errors.Is(err, ctxErr) {
			attempt.drainRetry = &binding
		}
		return r, failLaneClose(err)
	}
	return closed, nil
}

// Close can help the original Stop recover its history while waiting. A Session
// with a committed release keeps its result even if another part of Stop fails.
func (s *Service) awaitStoppedSession(ctx context.Context, run *runBinding, attempt *runtimeStop, r resource.Session) (resource.Session, error) {
	retryErr := s.retryStoppingHistory(ctx, run, attempt)
	id := r.Status.SessionID
	s.mu.Lock()
	closed, settled := attempt.sessions[id]
	s.mu.Unlock()
	if settled && closed.Metadata.UID == r.Metadata.UID {
		return closed, nil
	}
	if retryErr == nil && attempt.err == nil {
		// Stop can settle an opening before collecting the active lanes.
		closed, err := s.readSession(resource.SessionRef{SessionID: id})
		if err == nil && closed.Metadata.UID == r.Metadata.UID && closed.Status.State == "offline" {
			return closed, nil
		}
	}
	return r, closeOperationError()
}

// A pending owner can outlive its reservation with a verified native target but
// without a lane. Close must release that target before settling local state.
func (s *Service) closePendingTarget(ctx context.Context, run *runBinding, pending *opening) error {
	s.mu.Lock()
	native := pending.native
	released := pending.released
	s.mu.Unlock()
	if released || pending.binding == nil || native.SessionID == "" && runtime.ExitedRuntimeProcess(ctx, run.core) == nil {
		return nil
	}
	finish := closetrace.Start(ctx, "session_close")
	err := pending.binding.release(ctx, false)
	finish(err)
	exited := pending.binding.exited(ctx)
	s.mu.Lock()
	pending.processExited = pending.processExited || exited
	pending.released = err == nil
	if l := run.lanes[pending.requested.Status.SessionID]; exited && l != nil && l.source.SameRun(native.Source) {
		l.processExited = true
	}
	s.mu.Unlock()
	return err
}

// A pending opening can have accepted events before its delivery lane exists.
// Register a closing lane and move that bounded prefix into it before releasing
// the native target, so close-time facts still have their original owner.
func (s *Service) settlePendingEvents(ctx context.Context, run *runBinding, pending *opening, key string, r resource.Session) (*lane, error) {
	s.mu.Lock()
	native := pending.native
	if run.pending[key] != pending || native.SessionID != r.Status.NativeID || resource.ValidateSessionID(native.SessionID) != nil || !native.Source.SameRun(native.Source) {
		s.mu.Unlock()
		return nil, runtime.FailedPrecondition("original session responsibility remains unsettled")
	}
	if (pending.hasFailedResumeBinding() || pending.hasInterruptedRestore()) &&
		(r.Metadata.UID != pending.requested.Metadata.UID || r.Spec.RuntimeRef != run.runtimeName) {
		s.mu.Unlock()
		return nil, runtime.FailedPrecondition("original Session identity changed")
	}
	if run.lanes[r.Status.SessionID] != nil {
		s.mu.Unlock()
		return nil, runtime.FailedPrecondition("original Session delivery owner changed")
	}

	retained := pending.retainedTail()
	facts, err := pending.closingFacts(r, retained)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if len(facts) > laneRetentionCapacity {
		s.mu.Unlock()
		return nil, runtime.Exhausted("pending Session delivery exceeds lane capacity")
	}
	l := &lane{session: r, ledger: &dialogueState{}, queue: newDeliveryQueue(laneRetentionCapacity), done: make(chan struct{})}
	l.binding = pending.binding
	l.source = native.Source
	l.closing = true
	l.releasing = true
	l.processExited = pending.processExited
	l.nativeClosed = pending.released
	l.nativeCloseErr = nil
	l.lastWorkState = workStateFromPersisted(r.Status)
	l.workStateCaptured = true
	l.err = errors.Join(l.err, pending.err)
	for _, e := range facts {
		l.queue.push(s.admitDeliveryLocked(l, e))
	}
	pending.events = nil
	pending.buffering = false
	run.lanes[r.Status.SessionID] = l
	if retained != nil {
		if run.stop != nil && run.stop.ownsSessions {
			run.stop.settlingDelivery = true
		}
		retained.resumeLocked()
	}
	if pending.hasInterruptedRestore() {
		s.queueObservationGapLocked(run, l)
		pending.streamInterrupted = false
	}
	delete(run.pending, key)
	s.mu.Unlock()
	go s.process(context.WithoutCancel(ctx), run, l)
	return l, nil
}

func (s *Service) closeWithoutHandle(ctx context.Context, ref resource.SessionRef, r resource.Session, prior events.SessionState, allowOpening, allowClosing bool) (resource.Session, error) {
	if unresolvedHistoryLoad(r) {
		return r, s.failClose(ctx, ref, runtime.FailedPrecondition("unresolved history load remains owned"))
	}
	switch prior {
	case "offline":
		return s.closeOffline(ctx, ref)
	case events.Unknown:
		return s.closeOffline(ctx, ref)
	case "opening":
		if allowOpening || r.Status.AppliedGeneration == 0 {
			return s.closeOffline(ctx, ref)
		}
	case "closing":
		if allowClosing || r.Status.AppliedGeneration == 0 {
			return s.closeOffline(ctx, ref)
		}
	}
	return r, s.failClose(ctx, ref, runtime.FailedPrecondition("session release not confirmed in this process"))
}

func unresolvedHistoryLoad(r resource.Session) bool {
	h := r.Status.HistoryLoad
	return h != nil && h.Phase != "completed" && !h.CleanupCompleted
}

func (s *Service) closeOffline(ctx context.Context, ref resource.SessionRef) (resource.Session, error) {
	finish := closetrace.Start(ctx, "offline_commit")
	closed, err := s.sessionStatus(ref, func(r *resource.Session) {
		previous := r.Status
		offlineStatus(r)
		if previous.State == "offline" {
			r.Status.Reason = previous.Reason
		}
	})
	finish(err)
	if err != nil {
		return closed, s.failClose(ctx, ref, err)
	}
	return closed, nil
}

// A pending owner has settled only when it either produced no native target or
// proved that the target was released. A nil error without a handle is also
// settled for reservations that were removed after local-only acceptance.
func openingSettled(op *opening) bool {
	if op.hasPendingDelivery() {
		return false
	}
	if op.native.SessionID == "" {
		err := errors.Join(op.operationErr, op.err)
		return op.released || err == nil || errors.Is(err, runtime.ErrResourcesReleased)
	}
	return op.released
}

// A close during history load terminates that operation's local responsibility
// instead of opening another native target. A successful load cleanup has
// already released its own connection, so no second SDK close is required.
func (s *Service) closeHistoryLoad(ctx context.Context, run *runBinding, l *lane, retryCleanup bool) (_ bool, err error) {
	h := l.load
	if h == nil || h.complete.Load() {
		return false, nil
	}
	finish := closetrace.Start(ctx, "history_load_cleanup")
	defer func() { finish(err) }()
	s.mu.Lock()
	loadOwnsBinding := h.source == l.source
	processExited := l.processExited
	s.mu.Unlock()
	if !loadOwnsBinding {
		return false, nil
	}
	if processExited {
		s.failLoad(ctx, run, l, "failed", runtime.FailedPrecondition("native process exited during history load"))
	} else {
		s.failLoad(ctx, run, l, "canceled", runtime.FailedPrecondition("session closed during history load"))
	}
	h.mu.Lock()
	launched := h.cleanupStarted
	h.mu.Unlock()
	if !launched {
		return false, nil
	}
	select {
	case <-h.cleanupDone:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	h.mu.Lock()
	cleanupErr := h.cleanupErr
	settled := h.status.CleanupCompleted && h.cleanupStatusErr == nil
	h.mu.Unlock()
	if settled {
		return true, nil
	}
	if cleanupErr != nil {
		// Normal runtime stop observes the original load cleanup result.
		// A Session close or proven process exit can settle it explicitly.
		if !retryCleanup && !processExited {
			return false, cleanupErr
		}
		if err := s.cancelBoundHistoryLoad(ctx, run, l); err != nil {
			return false, err
		}
		h.mu.Lock()
		h.cleanupErr = nil
		h.mu.Unlock()
	}
	if err := s.drainLane(ctx, l); err != nil {
		return false, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status.CleanupCompleted = true
	h.cleanupStatusErr = s.writeLoad(l)
	return h.cleanupStatusErr == nil, h.cleanupStatusErr
}

func (s *Service) failClose(ctx context.Context, ref resource.SessionRef, cause error) error {
	return s.failCloseWithWorkState(ctx, ref, cause, false, "")
}

func (s *Service) failCloseWithWorkState(ctx context.Context, ref resource.SessionRef, cause error, hasWorkState bool, captured events.SessionState) error {
	if cause != nil {
		closetrace.Warn(ctx, "Session close unsuccessful", "reason", closetrace.Outcome(cause))
	}
	if _, err := s.sessionStatus(ref, func(r *resource.Session) {
		if hasWorkState {
			r.Status.LastWorkState = captured
		} else {
			r.Status.LastWorkState = workStateFromPersisted(r.Status)
		}
		r.Status.State = "closing"
		r.Status.Reason = sessionCloseFailed
	}); err != nil {
		closetrace.Warn(ctx, "Session close failure status was not committed", "reason", "status_commit_failed")
	}
	return closeOperationError()
}

func (s *Service) traceRetainedCloseDelivery(ctx context.Context, run *runBinding) {
	s.mu.Lock()
	retained := run.retained()
	paused := retained != nil && retained.owner != nil
	s.mu.Unlock()
	if paused {
		trace.SpanFromContext(ctx).AddEvent("close.delivery_retained", trace.WithAttributes(
			attribute.String("reason", "queue_capacity"),
			attribute.String("retained_session_id", retained.entry.item.Route().SessionID),
		))
	}
}
