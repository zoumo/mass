package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/internal/streamend"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

// Retry only a known conditional-write conflict, always from a fresh snapshot.
// Never retry a possibly committed file mutation or an Agent operation.
func (s *Service) runtimeStatus(name string, change func(*resource.RuntimeStatus)) (resource.Runtime, error) {
	for {
		r, err := s.meta.GetRuntime(name)
		if err != nil {
			return r, err
		}
		change(&r.Status)
		r, err = s.meta.UpdateRuntime(r)
		if !errors.Is(err, store.ErrConflict) {
			return r, err
		}
	}
}

func (s *Service) sessionStatus(ref resource.SessionRef, change func(*resource.Session)) (resource.Session, error) {
	return s.updateSession(ref, func(r *resource.Session) bool {
		change(r)
		return true
	})
}

func (s *Service) updateSession(ref resource.SessionRef, change func(*resource.Session) bool) (resource.Session, error) {
	for {
		r, err := s.GetSession(ref)
		if err != nil || !change(&r) {
			return r, err
		}
		ref = resource.SessionRef{SessionID: r.Status.SessionID}
		r, err = s.meta.UpdateSession(r)
		if !errors.Is(err, store.ErrConflict) {
			return r, err
		}
	}
}

func (s *Service) ArchiveSession(ref resource.SessionRef) (resource.Session, error) {
	return s.setSessionArchived(ref, true)
}

func (s *Service) UnarchiveSession(ref resource.SessionRef) (resource.Session, error) {
	return s.setSessionArchived(ref, false)
}

func (s *Service) setSessionArchived(ref resource.SessionRef, archived bool) (resource.Session, error) {
	return s.updateSession(ref, func(r *resource.Session) bool {
		if r.Archived == archived {
			return false
		}
		r.Archived = archived
		return true
	})
}

func (s *Service) ListSessions(q resource.SessionQuery) (resource.SessionPage, error) {
	if q.Namespace != "" && !validNamespace(q.Namespace) || q.RuntimeRef != "" && !validName(q.RuntimeRef) || q.Limit < 0 {
		return resource.SessionPage{}, runtime.InvalidArgument("invalid session query")
	}
	if err := resource.ValidateSessionState(q.State); err != nil {
		return resource.SessionPage{}, err
	}
	if err := resource.ValidateSessionArchiveFilter(q.Archive); err != nil {
		return resource.SessionPage{}, err
	}
	if q.Archive == "" {
		q.Archive = resource.SessionArchiveExclude
	}
	if q.SessionID != "" {
		if err := resource.ValidateSessionID(q.SessionID); err != nil {
			return resource.SessionPage{}, err
		}
	}
	page, err := s.meta.ListSessions(q)
	if err != nil {
		return resource.SessionPage{}, err
	}
	for i, r := range page.Items {
		if err := resource.ValidateSessionID(r.Status.SessionID); err != nil {
			return resource.SessionPage{}, err
		}
		page.Items[i] = s.contextUsageForRead(r)
	}
	return page, nil
}

func (s *Service) DeleteRuntime(name string) error {
	if !validName(name) {
		return runtime.InvalidArgument("invalid runtime name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[name] != nil {
		return runtime.FailedPrecondition("runtime still owns running or unsettled resources")
	}
	page, err := s.meta.ListSessions(resource.SessionQuery{RuntimeRef: name, Archive: resource.SessionArchiveAll, Limit: 1})
	if err != nil {
		return err
	}
	if len(page.Items) != 0 {
		return runtime.FailedPrecondition("runtime has persistent session references")
	}
	r, err := s.meta.GetRuntime(name)
	if err != nil {
		return err
	}
	// A cold process cannot infer release from an old running status.
	if r.Status.State != "stopped" {
		return runtime.FailedPrecondition("runtime release not confirmed")
	}
	return s.meta.DeleteRuntime(name, r.Metadata.ResourceVersion)
}

func (s *Service) drainLane(ctx context.Context, l *lane) error {
	s.mu.Lock()
	if l.commitErr != nil {
		err := l.commitErr
		s.mu.Unlock()
		return err
	}
	if l.deliveryFailed == nil {
		l.deliveryFailed = make(chan struct{})
	}
	failed := l.deliveryFailed
	s.mu.Unlock()
	b := make(chan struct{})
	select {
	case l.queue <- delivery{barrier: b}:
	case <-failed:
		return runtime.FailedPrecondition("original history commit requires explicit reconciliation")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-b:
	case <-failed:
		return runtime.FailedPrecondition("original history commit requires explicit reconciliation")
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return l.commitErr
}

func offlineStatus(r *resource.Session) {
	r.Status.State = "offline"
	r.Status.Reason = ""
	r.Status.AppliedGeneration = 0
	r.Status.RuntimeGeneration = 0
	r.Status.Capabilities = nil
	r.Status.EffectiveTools = nil
	r.Status.ContextUsage = contextUsageStale(r.Status.ContextUsage)
}

type releasedLaneSettlement struct {
	reason              string
	requirePublication  bool
	retirePendingLocked func()
}

func (s *Service) settleReleasedLane(ctx context.Context, run *runBinding, l *lane, settlement releasedLaneSettlement) (resource.Session, error) {
	finish := closetrace.Start(ctx, "service_drain")
	err := s.drainLane(ctx, l)
	if err == nil && settlement.requirePublication {
		s.mu.Lock()
		err = errors.Join(l.publicationErr, run.streamErr)
		s.mu.Unlock()
	}
	finish(err)
	if err != nil {
		return resource.Session{}, err
	}
	finish = closetrace.Start(ctx, "offline_commit")
	closed, err := streamend.WhileOpen(run.stream, func() (resource.Session, error) {
		return s.sessionStatus(resource.SessionRef{SessionID: l.session.Status.SessionID}, func(r *resource.Session) {
			offlineStatus(r)
			r.Status.Reason = settlement.reason
		})
	})
	finish(err)
	if err != nil {
		return resource.Session{}, err
	}
	s.mu.Lock()
	reclaimed := s.retireLane(run, l)
	settlement.retirePendingLocked()
	s.mu.Unlock()
	if reclaimed {
		<-l.done
	}
	return closed, nil
}

// closeOverloadedSession targets only the over-capacity owner observed by the
// stream reader. A later resume or explicit operation cannot become its victim.
func (s *Service) closeOverloadedSession(ctx context.Context, ref resource.SessionRef, expected *runBinding, source events.Source) (resource.Session, error) {
	return s.closeSessionWithGuard(ctx, ref, func(r resource.Session, queued bool) bool {
		l := expected.lanes[r.Status.SessionID]
		return !queued && s.runs[r.Spec.RuntimeRef] == expected && l != nil && l.overloaded && l.source.SameRun(source)
	})
}

// One attempt belongs to the original run; callers share its result and may
// abandon only their wait. Failed attempts retain stopping and can be explicitly
// settled by a later call without replacing the Driver.
type runtimeStop struct {
	done             chan struct{}
	value            resource.Runtime
	err              error
	sessions         map[string]resource.Session // Committed results, under Service.mu.
	closeReleaseErr  error                       // An overlapping Close's unresolved release, under Service.mu.
	ownsSessions     bool
	draining         bool
	settlingDelivery bool
}

func (run *runBinding) stopInProgressLocked() bool {
	if run.stop == nil {
		return false
	}
	select {
	case <-run.stop.done:
		return false
	default:
		return true
	}
}

func (s *Service) StopRuntime(ctx context.Context, name string) (resource.Runtime, error) {
	if err := ctx.Err(); err != nil {
		return resource.Runtime{}, err
	}
	r, err := s.GetRuntime(name)
	if err != nil {
		return r, err
	}
	s.mu.Lock()
	run := s.runs[name]
	if run == nil {
		r, err = s.meta.GetRuntime(name)
		s.mu.Unlock()
		if err != nil {
			return r, err
		}
		if r.Status.State == "stopped" {
			return r, nil
		}
		return r, runtime.FailedPrecondition("runtime release not confirmed in this process")
	}
	joined := run.stopInProgressLocked()
	attempt := s.startStopLocked(ctx, run)
	s.mu.Unlock()
	if joined {
		if err := s.retryStoppingHistory(ctx, run, attempt); err != nil {
			if ctx.Err() != nil {
				return r, stopWaitAbandoned()
			}
			return r, err
		}
	}
	select {
	case <-attempt.done:
		return attempt.value, attempt.err
	case <-ctx.Done():
		return r, stopWaitAbandoned()
	}
}

func (s *Service) startStopLocked(ctx context.Context, run *runBinding) *runtimeStop {
	if run.stopInProgressLocked() {
		return run.stop
	}
	attempt := &runtimeStop{done: make(chan struct{}), sessions: make(map[string]resource.Session)}
	run.stop = attempt
	run.stopping = true
	go func() {
		owner, span := s.telemetry.start(context.WithoutCancel(ctx), "mass.runtime.stop")
		span.SetAttributes(providerAttribute(run.provider), attribute.String("runtime.run_id", run.id))
		attempt.value, attempt.err = s.stopRuntime(owner, run, attempt)
		finishOperation(span, attempt.err, "")
		close(attempt.done)
	}()
	return attempt
}

func (s *Service) stopRuntime(ctx context.Context, run *runBinding, attempt *runtimeStop) (resource.Runtime, error) {
	name := run.runtimeName
	r, err := s.meta.GetRuntime(name)
	if err != nil {
		return r, err
	}
	// Publish the admission seal even while an original start is still settling.
	if _, err = s.runtimeStatus(name, func(status *resource.RuntimeStatus) { status.State = "stopping" }); err != nil {
		return r, err
	}
	if err := lockOperation(ctx, &run.op); err != nil {
		return r, err
	}
	defer run.op.Unlock()
	// Restores retain admission until their original native call settles. Signal
	// opening owners before waiting for that gate, not after it has drained.
	s.mu.Lock()
	var cancels []context.CancelFunc
	for _, op := range run.pending {
		if op.cancel != nil && !run.processExited {
			cancels = append(cancels, op.cancel)
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	defer func() {
		s.mu.Lock()
		run.stop.settlingDelivery = false
		s.mu.Unlock()
	}()
	if err := s.claimStopSessions(ctx, run); err != nil {
		return r, err
	}
	if run.drained {
		return s.meta.GetRuntime(name)
	}
	r, err = s.meta.GetRuntime(name)
	if err != nil {
		return r, err
	}
	if run.driver == nil && !errors.Is(run.err, runtime.ErrResourcesReleased) {
		return r, errors.New("runtime start failed without confirmed cleanup")
	}
	if _, err = s.runtimeStatus(name, func(status *resource.RuntimeStatus) { status.State = "stopping" }); err != nil {
		return r, err
	}
	s.mu.Lock()
	pending := make([]*opening, 0, len(run.pending))
	for _, op := range run.pending {
		pending = append(pending, op)
	}
	s.mu.Unlock()
	// Cancellation only requests cleanup; original owners must still confirm
	// release and settle their facts before their reservations can be removed.
	for _, op := range pending {
		select {
		case <-op.done:
		case <-ctx.Done():
			return r, ctx.Err()
		}
	}
	process := runtime.ExitedRuntimeProcess(ctx, run.driver)
	if process != nil {
		if err := process.WaitRelease(ctx); err != nil {
			return r, err
		}
	}
	for _, op := range pending {
		adopted, err := s.adoptExitedResumeForStop(ctx, run, op, process != nil)
		if err != nil {
			return r, err
		}
		if !adopted && process != nil {
			closed, err := s.settleExitedOpening(ctx, run, op)
			if err != nil {
				return r, err
			}
			s.recordStoppedSession(run, attempt, closed)
		}
	}
	s.mu.Lock()
	retained := run.blocked
	canSettleDelivery := run.stop.settlingDelivery ||
		!run.driverStopped && run.err == nil && (process != nil || run.processExited)
	if len(run.pending) != 0 || retained != nil && (!canSettleDelivery || !retained.ownedBy(run, run.lanes[retained.entry.item.Route().SessionID])) {
		s.mu.Unlock()
		return r, unknownOutcome("runtime_stop_unsettled", "Runtime stop remains unsettled by retained opening or stream responsibility; inspect state before further action")
	}
	if retained != nil {
		// The owner may already have a free slot from before Stop claimed it.
		run.stop.settlingDelivery = true
		s.tryHandoffLocked(ctx, run, retained, retained.owner)
	}
	run.stop.draining = true
	run.signalHistoryChangedLocked()
	lanes := make(map[string]*lane, len(run.lanes))
	deliveryOwners := make(map[*lane]struct{}, len(run.lanes)+len(run.retired))
	for id, l := range run.lanes {
		l.closing = true
		l.processExited = l.processExited || process != nil
		stopIdleTimerLocked(l)
		s.clearContextBindingLocked(l)
		lanes[id] = l
		deliveryOwners[l] = struct{}{}
	}
	// A resumed lane can appear in both indexes. Snapshot them together,
	// keeping one queue owner for each lane until the stream ends.
	retired := make([]*lane, 0, len(run.retired))
	for _, l := range run.retired {
		if _, exists := deliveryOwners[l]; exists {
			continue
		}
		deliveryOwners[l] = struct{}{}
		retired = append(retired, l)
		s.clearContextBindingLocked(l)
	}
	s.mu.Unlock()
	// Any Driver Close can Flush the shared reader. Give each original owner a
	// chance to recover its history before starting native cleanup on any lane.
	for id, l := range lanes {
		if _, err = s.updateSession(resource.SessionRef{SessionID: id}, func(r *resource.Session) bool {
			if r.Status.State == "offline" || r.Status.State == "closing" {
				return false
			}
			r.Status.State = "closing"
			return true
		}); err != nil {
			return r, err
		}
		if err := s.retryLaneHistory(ctx, l); err != nil {
			return r, err
		}
	}
	for id, l := range lanes {
		if !l.nativeClosed {
			l.nativeClosed, err = s.closeHistoryLoad(ctx, run, l, false)
			if err != nil {
				return r, err
			}
		}
		if err := s.sealLane(ctx, l); err != nil {
			return r, err
		}
		if !l.nativeClosed {
			exited, err := s.closeForStop(ctx, run, id, l.source)
			s.mu.Lock()
			l.processExited = l.processExited || exited
			l.nativeClosed = err == nil
			if err != nil {
				l.releasing = l.processExited
			}
			s.mu.Unlock()
			if err != nil {
				return r, err
			}
		}
		if err := s.drainLane(ctx, l); err != nil {
			return r, err
		}
	}
	for _, l := range retired {
		if err := s.retryLaneHistory(ctx, l); err != nil {
			return r, err
		}
		if err := s.drainLane(ctx, l); err != nil {
			return r, err
		}
	}
	if run.driver != nil && !run.driverStopped {
		if err := run.driver.Stop(ctx); err != nil {
			return r, &runtime.OperationError{
				Code:    "outcome_unknown",
				Reason:  "runtime_stop_unconfirmed",
				Message: "Runtime stop result unconfirmed; inspect state before further action",
			}
		}
		run.driverStopped = true
	}
	s.mu.Lock()
	run.stop.settlingDelivery = false
	readerDone := run.readerDone
	if readerDone == nil {
		readerDone = run.done
	}
	s.mu.Unlock()
	select {
	case <-readerDone:
	case <-ctx.Done():
		return r, ctx.Err()
	}
	s.mu.Lock()
	if run.blocked != nil || run.streamErr != nil {
		s.mu.Unlock()
		return r, &runtime.OperationError{Code: "outcome_unknown", Reason: "runtime_delivery_unsettled", Message: "Original stream delivery remains unsettled after Driver release"}
	}
	s.mu.Unlock()
	for _, l := range retired {
		if err := s.drainLane(ctx, l); err != nil {
			return r, err
		}
	}
	for _, l := range lanes {
		if err := s.drainLane(ctx, l); err != nil {
			return r, err
		}
	}
	// Driver Stop settles its native process. Recheck the retained exit evidence
	// after release and the final drains, even if the watcher has yet to run.
	if process == nil {
		process = runtime.ExitedRuntimeProcess(ctx, run.driver)
		if process != nil {
			if err := process.WaitRelease(ctx); err != nil {
				return r, err
			}
		}
	}
	if err := s.stopPublicationError(run, lanes, retired, process != nil); err != nil {
		return r, err
	}
	for id := range lanes {
		closed, err := s.updateSession(resource.SessionRef{SessionID: id}, func(r *resource.Session) bool {
			if r.Status.State == "offline" {
				return false
			}
			offlineStatus(r)
			r.Status.Reason = resource.SessionReasonOwnerReleased
			return true
		})
		if err != nil {
			return r, err
		}
		s.recordStoppedSession(run, attempt, closed)
	}
	s.mu.Lock()
	r, err = s.runtimeStatus(name, func(status *resource.RuntimeStatus) { *status = resource.RuntimeStatus{State: "stopped"} })
	if err != nil {
		s.mu.Unlock()
		return r, err
	}
	for l := range deliveryOwners {
		close(l.queue)
	}
	run.drained = true
	s.registry.Remove(name)
	delete(s.runs, name)
	s.mu.Unlock()
	for l := range deliveryOwners {
		<-l.done
	}
	return r, nil
}

func (s *Service) recordStoppedSession(run *runBinding, attempt *runtimeStop, closed resource.Session) {
	if closed.Status.State != "offline" || closed.Spec.RuntimeRef != run.runtimeName {
		return
	}
	s.mu.Lock()
	attempt.sessions[closed.Status.SessionID] = closed
	s.mu.Unlock()
}

func sessionRecoveryMissing() error {
	return &runtime.OperationError{
		Code:    "conflict",
		Reason:  resource.SessionReasonRecoveryMissing,
		Message: "Session recovery material is missing and its previous control is released",
	}
}

func resumeCapacityExceeded() error {
	return resumeRejection(runtime.ResumeReasonCapacity, "Session resume capacity exhausted")
}

func resumeRuntimeUnavailable() error {
	return resumeRejection(runtime.ResumeReasonRuntimeUnavailable, "Runtime cannot currently admit a session resume")
}

func resumeOwnerConflict() error {
	return resumeRejection(runtime.ResumeReasonOwnerConflict, "Session already has a controller or an unsettled lifecycle operation")
}

func resumeRejection(reason, message string) error {
	return errors.Join(runtime.ErrFailedPrecondition, &runtime.OperationError{Code: "conflict", Reason: reason, Message: message})
}

func unconfirmedResume(err error) error {
	if public, ok := errors.AsType[*runtime.OperationError](err); ok && public.Code == "outcome_unknown" {
		return err
	}
	return errors.Join(unknownOutcome("operation_unconfirmed", "Session resume outcome is unconfirmed; inspect state before further action"), err)
}

func upstreamResumeError(err error) error {
	if public, ok := errors.AsType[*runtime.OperationError](err); ok && public.Code == "conflict" {
		switch public.Reason {
		case runtime.ResumeReasonCapacity, runtime.ResumeReasonRuntimeUnavailable, runtime.ResumeReasonOwnerConflict,
			runtime.ResumeReasonRecoveryMaterialMissing, resource.SessionReasonRecoveryMissing:
			if errors.Is(err, runtime.ErrResourcesReleased) {
				return runtime.ErrResourcesReleased
			}
			return unconfirmedResume(err)
		}
	}
	return err
}

func resumeOpeningConflictLocked(run *runBinding, sessionID, key string) string {
	switch {
	case run == nil:
		return ""
	case run.lanes[sessionID] != nil:
		return "active_lane"
	case run.pending[key] != nil:
		return "pending_opening"
	default:
		return ""
	}
}

func (s *Service) resumeSession(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (_ resource.SessionResumed, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.resume")
	defer func() { finishOperation(span, resultErr, "") }()
	recordSettlement := func(reason string) {
		span.SetAttributes(attribute.String("resume.pending_settlement", reason))
	}
	r, err := s.GetSession(ref)
	if err != nil {
		return resource.SessionResumed{Session: r}, err
	}
	reject := func(reason string) (resource.SessionResumed, error) {
		span.SetAttributes(attribute.String("resume.admission_rejection", reason))
		return resource.SessionResumed{Session: r}, resumeOwnerConflict()
	}
	ref = resource.SessionRef{SessionID: r.Status.SessionID}
	unlock, err := s.sessionOperation(r.Status.SessionID)
	if err != nil {
		return reject("session_close_accepted")
	}
	defer unlock()
	r, err = s.GetSession(ref)
	if err != nil {
		return resource.SessionResumed{Session: r}, err
	}
	spec := r.Spec.SessionSpec
	if options.SystemPrompt != nil {
		spec.SystemPrompt = *options.SystemPrompt
	}
	if err := validateSessionConfig(spec); err != nil {
		return resource.SessionResumed{Session: r}, err
	}
	switch r.Status.State {
	case "offline", events.Unknown:
	default:
		return reject("initial_persistent_state")
	}
	a := runtime.Address{Namespace: r.Metadata.Namespace, SessionName: r.Metadata.Name}
	k := addressKey(a)
	s.mu.Lock()
	conflict := resumeOpeningConflictLocked(s.runs[r.Spec.RuntimeRef], r.Status.SessionID, k)
	s.mu.Unlock()
	if conflict != "" {
		return reject(conflict)
	}
	// Read every committed page before touching the adapter or native process.
	if r.Status.HistoryLoad != nil && r.Status.HistoryLoad.Phase != "completed" {
		return resource.SessionResumed{Session: r}, runtime.FailedPrecondition("unresolved history load cannot be resumed or reimported")
	}
	q := store.HistoryQuery{Limit: 100}
	for {
		page, e := s.history.ListHistory(r.Status.SessionID, q)
		if e != nil {
			failure, ok := errors.AsType[*runtime.OperationError](e)
			if ok && failure.Code == "resource_exhausted" && failure.Reason == "history_page_capacity" && q.Limit > 1 {
				q.Limit /= 2
				continue
			}
			return resource.SessionResumed{Session: r}, e
		}
		for _, event := range page.Events {
			if e := event.Validate(); e != nil {
				return resource.SessionResumed{Session: r}, e
			}
			if event.SessionID != r.Status.SessionID || event.Namespace != r.Metadata.Namespace || event.SessionName != r.Metadata.Name || !event.Persistent() {
				return resource.SessionResumed{Session: r}, errors.New("invalid committed history identity")
			}
		}
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	if _, err := s.StartRuntime(ctx, r.Spec.RuntimeRef); err != nil {
		switch {
		case errors.Is(err, runtime.ErrResumeCapacity):
			err = resumeCapacityExceeded()
		case errors.Is(err, runtime.ErrResumeUnavailable):
			err = resumeRuntimeUnavailable()
		default:
			err = upstreamResumeError(err)
		}
		return resource.SessionResumed{Session: r}, err
	}
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	s.mu.Unlock()
	if run == nil {
		return resource.SessionResumed{Session: r}, resumeRuntimeUnavailable()
	}
	span.SetAttributes(providerAttribute(run.provider))
	resolvedSpec, err := s.resolveSessionSpec(run, spec, false)
	if err != nil {
		return resource.SessionResumed{Session: r}, err
	}
	var resumer runtime.ResumptionDriver
	initial := options.InitialInput
	if initial != nil {
		var ok bool
		resumer, ok = run.driver.(runtime.ResumptionDriver)
		if !ok {
			return resource.SessionResumed{Session: r}, runtime.Unsupported()
		}
		if err := resumer.ValidateInitialInput(*initial); err != nil {
			return resource.SessionResumed{Session: r}, err
		}
	}
	run.admission.RLock()
	defer run.admission.RUnlock()
	r, err = s.GetSession(ref)
	if err != nil {
		return resource.SessionResumed{Session: r}, err
	}
	switch r.Status.State {
	case "offline", events.Unknown:
	default:
		return reject("final_persistent_state")
	}
	nativeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	op := &opening{address: a, done: make(chan struct{}), requested: r, restoring: true, buffering: true, cancel: cancel}
	defer op.finish()
	s.mu.Lock()
	if conflict := resumeOpeningConflictLocked(run, r.Status.SessionID, k); conflict != "" {
		s.mu.Unlock()
		return reject(conflict)
	}
	if s.closing || run.stopping || !run.started {
		s.mu.Unlock()
		return resource.SessionResumed{Session: r}, resumeRuntimeUnavailable()
	}
	if err := run.admissionError(); err != nil {
		s.mu.Unlock()
		return resource.SessionResumed{Session: r}, upstreamResumeError(err)
	}
	if len(run.pending)+len(run.lanes) >= queueCapacity {
		s.mu.Unlock()
		return resource.SessionResumed{Session: r}, resumeCapacityExceeded()
	}
	run.pending[k] = op
	s.mu.Unlock()
	if _, err = s.sessionStatus(ref, func(r *resource.Session) {
		r.Status.State = "opening"
		r.Status.Reason = ""
	}); err != nil {
		s.mu.Lock()
		if run.pending[k] == op {
			delete(run.pending, k)
		}
		s.mu.Unlock()
		recordSettlement("not_dispatched")
		return resource.SessionResumed{Session: r}, err
	}
	settleFailure := func(released, deliveryPending bool) (resource.Session, error) {
		current, statusErr := s.sessionStatus(ref, func(r *resource.Session) {
			if released && !deliveryPending {
				r.Status = op.requested.Status
			} else {
				r.Status.State = events.Unknown
			}
		})
		switch {
		case !released:
			recordSettlement("release_unconfirmed")
		case statusErr != nil:
			recordSettlement("status_commit_failed")
		case deliveryPending:
			recordSettlement("delivery_unsettled")
		default:
			if err := s.settleFailedRestore(ctx, run, op, k); err != nil {
				recordSettlement("delivery_unsettled")
				return current, err
			}
			recordSettlement("released")
		}
		return current, statusErr
	}
	var native runtime.DriverSession
	promptResumer, _ := run.driver.(runtime.PromptOverrideResumptionDriver)
	switch {
	case options.SystemPrompt != nil && promptResumer != nil:
		native, err = promptResumer.ResumeSessionWithPromptOverride(nativeCtx, r.Status.SessionID, a, resolvedSpec, initial)
	case initial == nil:
		native, err = run.driver.ResumeSession(nativeCtx, r.Status.SessionID, a, resolvedSpec)
	default:
		native, err = resumer.ResumeSessionWithInput(nativeCtx, r.Status.SessionID, a, resolvedSpec, *initial)
	}
	if err != nil {
		// A failed input dispatch can still return a verified native connection.
		// Retain its source and settle only that original connection's resources.
		released := errors.Is(err, runtime.ErrResourcesReleased)
		observer, _ := run.driver.(runtime.SessionProcessLifecycle)
		watchExit := observer != nil && native.SessionID == r.Status.SessionID && native.Source.SameRun(native.Source)
		exitKnown := watchExit && sessionExitKnown(ctx, observer, native)
		if native.SessionID != "" {
			released = false
			if !exitKnown {
				exited, cleanup := s.tryCloseResumeBinding(ctx, run, op, native)
				exitKnown = exited
				released = cleanup == nil
				err = errors.Join(err, cleanup)
				if released {
					err = errors.Join(err, runtime.ErrResourcesReleased)
				}
			}
		}
		s.mu.Lock()
		op.native = native
		op.released = released
		op.processExited = exitKnown
		op.operationErr = err
		buffered := len(op.events) != 0
		deliveryPending := buffered && op.hasFailedResumeBinding()
		s.mu.Unlock()
		current, settlementErr := settleFailure(released, deliveryPending)
		if watchExit && (!released || exitKnown && (deliveryPending || settlementErr != nil)) {
			s.watchFailedResumeProcess(context.WithoutCancel(ctx), run, op, observer, native, exitKnown)
		}
		if !released || deliveryPending || settlementErr != nil {
			return resource.SessionResumed{Session: r}, unconfirmedResume(errors.Join(err, settlementErr))
		}
		if public, ok := errors.AsType[*runtime.OperationError](err); ok && public.Code == "outcome_unknown" {
			return resource.SessionResumed{Session: r}, err
		}
		beforeInput := native.SessionID == "" && native.InitialInputReceipt == nil && !buffered &&
			!errors.Is(err, runtime.ErrWorkUnsettled)
		if beforeInput {
			switch {
			case errors.Is(err, runtime.ErrResumeCapacity):
				return resource.SessionResumed{Session: current}, resumeCapacityExceeded()
			case errors.Is(err, runtime.ErrResumeUnavailable):
				return resource.SessionResumed{Session: current}, resumeRuntimeUnavailable()
			case errors.Is(err, runtime.ErrRecoveryMaterialMissing):
				switch {
				case op.requested.Status.State == "offline" && op.requested.Status.Reason == resource.SessionReasonRecoveryMissing:
					return resource.SessionResumed{Session: current}, sessionRecoveryMissing()
				case op.requested.Status.State == "offline" && op.requested.Status.Reason == resource.SessionReasonOwnerReleased:
					failed, writeErr := s.sessionStatus(ref, func(r *resource.Session) {
						r.Status.Reason = resource.SessionReasonRecoveryMissing
					})
					if writeErr != nil {
						return resource.SessionResumed{Session: r}, unconfirmedResume(writeErr)
					}
					return resource.SessionResumed{Session: failed}, sessionRecoveryMissing()
				case op.requested.Status.State == events.Unknown:
					return resource.SessionResumed{Session: current}, &runtime.OperationError{
						Code: "conflict", Reason: runtime.ResumeReasonRecoveryMaterialMissing,
						Message: "Recovery material for the original session is missing",
					}
				}
			}
		}
		if initial != nil && !beforeInput && errors.Is(err, runtime.ErrRecoveryMaterialMissing) {
			return resource.SessionResumed{Session: r}, unconfirmedResume(err)
		}
		return resource.SessionResumed{Session: r}, upstreamResumeError(err)
	}
	s.mu.Lock()
	op.native = native
	s.mu.Unlock()
	identityErr := resource.ValidateSessionID(native.SessionID)
	if identityErr == nil && native.SessionID != r.Status.SessionID {
		identityErr = errors.New("resume returned a replacement identity")
	}
	if identityErr != nil {
		if initial != nil {
			identityErr = errors.Join(&runtime.OperationError{Code: "outcome_unknown", Reason: "resume_input_unverified", Message: "New input may have been submitted without verified original identity; do not resend"}, identityErr)
		}
		cleanup := run.driver.CloseSession(context.WithoutCancel(ctx), native.SessionID)
		s.mu.Lock()
		op.released = cleanup == nil
		s.mu.Unlock()
		_, settlementErr := settleFailure(cleanup == nil, false)
		if cleanup != nil {
			return resource.SessionResumed{Session: r}, errors.Join(&runtime.OperationError{Code: "outcome_unknown", Reason: "resume_identity_cleanup_unknown", Message: "Unexpected resume identity cleanup remains unsettled"}, cleanup, settlementErr)
		}
		if settlementErr != nil {
			return resource.SessionResumed{Session: r}, unconfirmedResume(errors.Join(identityErr, settlementErr))
		}
		return resource.SessionResumed{Session: r}, identityErr
	}
	priorContextUsage := contextUsageStale(r.Status.ContextUsage)
	r, err = s.sessionStatus(ref, func(r *resource.Session) {
		r.Status = resource.SessionStatus{SessionID: r.Status.SessionID, State: events.Unknown, AppliedGeneration: r.Metadata.Generation, RuntimeGeneration: run.generation, Capabilities: new(native.Capabilities.Clone()), EffectiveTools: new(native.EffectiveTools), ContextUsage: priorContextUsage}
	})
	if err != nil {
		cleanupCtx := context.WithoutCancel(ctx)
		exited, cleanup := s.tryCloseResumeBinding(ctx, run, op, native)
		s.mu.Lock()
		op.operationErr = err
		op.released = cleanup == nil
		op.processExited = exited
		s.mu.Unlock()
		if (exited || cleanup != nil) && native.Source.SameRun(native.Source) {
			if observer, ok := run.driver.(runtime.SessionProcessLifecycle); ok {
				s.watchFailedResumeProcess(cleanupCtx, run, op, observer, native, exited)
			}
		}
		recordSettlement("status_commit_failed")
		if initial != nil {
			err = errors.Join(&runtime.OperationError{Code: "outcome_unknown", Reason: "resume_input_commit_unknown", Message: "New input was submitted but resume binding commit failed; do not resend"}, err)
		}
		return resource.SessionResumed{Session: r}, unconfirmedResume(errors.Join(err, cleanup))
	}
	s.mu.Lock()
	l := run.retiredSessionLane(r)
	fresh := l == nil
	if fresh {
		l = &lane{session: r, queue: make(chan delivery, laneRetentionCapacity), done: make(chan struct{})}
	}
	l.source = native.Source
	l.nativeClosed = false
	l.nativeCloseErr = nil
	l.deliveryClosed = events.Source{}
	l.overloaded = false
	l.closing = false
	l.closingRestore = false
	l.releasing = false
	l.processExited = false
	l.observedState = ""
	l.stateObserved = false
	l.idleObservationVersion = 0
	l.idleSettledWork = ""
	l.idleSettledVersion = 0
	l.idlePrompt = promptIdleFence{}
	l.idleChangeReceived = 0
	l.idleChangeApplied = 0
	l.idleAfterAdmission = false
	l.activeTools = nil
	l.interactions = nil
	l.err = op.err
	run.lanes[r.Status.SessionID] = l
	s.bindContextLocked(run, l)
	s.mu.Unlock()
	if fresh {
		go s.process(context.WithoutCancel(ctx), run, l)
	}
	s.watchObservation(context.WithoutCancel(ctx), run, l, native)
	s.watchSessionProcess(context.WithoutCancel(ctx), run, l, native.SessionID, native.Source)
	if err := s.flushOpening(ctx, run, l, op); err != nil {
		recordSettlement("delivery_unsettled")
		return resource.SessionResumed{Session: r}, unconfirmedResume(err)
	}
	s.mu.Lock()
	if run.pending[k] == op {
		delete(run.pending, k)
	}
	s.scheduleIdleLocked(ctx, run, l)
	resumeErr := l.err
	s.mu.Unlock()
	recordSettlement("bound")
	result := resource.SessionResumed{Session: r}
	if resumeErr == nil {
		result.InitialInputReceipt = native.InitialInputReceipt
	} else {
		resumeErr = unconfirmedResume(resumeErr)
	}
	return result, resumeErr
}

// control holds the original Runtime operation lock through a native dispatch.
func (s *Service) controlWork(ctx context.Context, r resource.Session, opts sessionWorkOptions) (*runBinding, *lane, error) {
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	var original *lane
	if run != nil {
		original = run.lanes[r.Status.SessionID]
	}
	s.mu.Unlock()
	if run == nil {
		return nil, nil, sessionResumeRequired(r.Status.State)
	}
	if original != nil && original.load != nil && !original.load.complete.Load() {
		load := original.load
		status := r.Status.HistoryLoad
		if status != nil && status.LoadID == load.id && status.DeliveryCompleted {
			// The store can expose the completed row before the write returns
			// to its owner. Wait for that result before checking lane admission.
			select {
			case <-load.completionSettled:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
	}
	run.admission.RLock()
	s.mu.Lock()
	closeAccepted := s.sessionCloseAcceptedLocked(r.Status.SessionID)
	l := run.lanes[r.Status.SessionID]
	if closeAccepted {
		s.mu.Unlock()
		run.admission.RUnlock()
		return nil, nil, sessionResumeRequired(r.Status.State)
	}
	if !opts.canceling && l != nil && l.overloaded {
		s.mu.Unlock()
		run.admission.RUnlock()
		return nil, nil, runtime.Exhausted(sessionDeliveryOverloaded)
	}
	state := r.Status.State
	live := l != nil && l == original
	if live && l.stateObserved {
		state = l.observedState
	}
	if !opts.canceling {
		switch state {
		case events.Idle, events.Running, events.RequiresAction:
		case events.Unknown:
			// Creation and resume can return before their initial asynchronous
			// observation. The current live lane and Driver dispatch still prove
			// the connection; a detached unknown has no lane.
			if !live || l.stateObserved && !opts.allowObservedUnknown {
				s.mu.Unlock()
				run.admission.RUnlock()
				return nil, nil, sessionResumeRequired(state)
			}
		default:
			s.mu.Unlock()
			run.admission.RUnlock()
			return nil, nil, sessionResumeRequired(state)
		}
	}
	pending := run.pending[addressKey(runtime.Address{Namespace: r.Metadata.Namespace, SessionName: r.Metadata.Name})]
	available := run.started && live && !l.releasing && pending == nil
	if l != nil && l.load != nil && !l.load.complete.Load() {
		available = false
	}
	if !opts.canceling {
		available = available && !s.closing && !run.stopping && run.admissionError() == nil && l.err == nil && !l.closing
	}
	if !available {
		s.mu.Unlock()
		run.admission.RUnlock()
		return nil, nil, sessionResumeRequired(r.Status.State)
	}
	if opts.input {
		// Reject a contender before taking lane admission or pausing idle
		// close. Admission and settlement both use s.mu.
		if err := claimInputLocked(l); err != nil {
			s.mu.Unlock()
			run.admission.RUnlock()
			return nil, nil, err
		}
	}
	l.admission.RLock()
	s.invalidateIdleLocked(l)
	s.mu.Unlock()
	return run, l, nil
}

func claimInputLocked(l *lane) error {
	if l.inputInFlight {
		return &runtime.OperationError{Code: "conflict", Reason: "input_in_flight", Message: "Another input is in flight; input was not sent"}
	}
	// Resume may reuse the lane with a new source after verified close.
	if l.source.SameRun(l.unknownInputSource) {
		return &runtime.OperationError{Code: "conflict", Reason: "input_outcome_unknown", Message: "Previous input outcome is unknown; reconcile before sending input"}
	}
	l.inputInFlight = true
	return nil
}

type sessionOperation struct {
	sync.Mutex
	users   int
	closing bool
}

var errSessionOperationGuardRejected = errors.New("session operation guard rejected")

// Caller holds s.mu, which makes close acceptance atomic with work admission.
func (s *Service) sessionCloseAcceptedLocked(id string) bool {
	op := s.sessionOps[id]
	return op != nil && op.closing
}

func (s *Service) sessionOperation(id string) (func(), error) {
	unlock, err := s.sessionOperationGuarded(id, false, nil)
	if err != nil {
		return nil, err
	}
	return func() { unlock(true) }, nil
}

func (s *Service) sessionOperationGuarded(id string, closing bool, guard func(queued bool) bool) (func(keepCloseFence bool), error) {
	s.mu.Lock()
	op := s.sessionOps[id]
	if op == nil {
		op = &sessionOperation{}
		s.sessionOps[id] = op
	}
	op.users++
	s.mu.Unlock()
	op.Lock()
	s.mu.Lock()
	if !closing && op.closing {
		op.users--
		if op.users == 0 {
			delete(s.sessionOps, id)
		}
		s.mu.Unlock()
		op.Unlock()
		return nil, runtime.FailedPrecondition("session close already accepted")
	}
	if closing && guard != nil && (op.closing || !guard(op.users != 1)) {
		op.users--
		if op.users == 0 {
			delete(s.sessionOps, id)
		}
		s.mu.Unlock()
		op.Unlock()
		return nil, errSessionOperationGuardRejected
	}
	alreadyClosing := op.closing
	if closing {
		op.closing = true
	}
	s.mu.Unlock()
	return func(keepCloseFence bool) {
		if closing && !keepCloseFence {
			// A rejected precondition owns no close. Restore any earlier
			// fence before the next operation inspects this one.
			s.mu.Lock()
			op.closing = alreadyClosing
			s.mu.Unlock()
		}
		op.Unlock()
		s.mu.Lock()
		op.users--
		if op.users == 0 {
			delete(s.sessionOps, id)
		}
		s.mu.Unlock()
	}, nil
}

// A normal runtime stop drains all publish calls, including those that already
// reported a handler failure. Releasing a lost process binding also requires
// successful delivery of that binding's accepted output.
func (s *Service) stopPublicationError(run *runBinding, lanes map[string]*lane, retired []*lane, exitConfirmed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	exitConfirmed = exitConfirmed || run.processExited
	for _, l := range retired {
		if (exitConfirmed || l.processExited) && l.publicationErr != nil {
			return l.publicationErr
		}
	}
	for _, l := range lanes {
		if (exitConfirmed || l.processExited) && l.publicationErr != nil {
			return l.publicationErr
		}
	}
	return nil
}

func (s *Service) closeForStop(ctx context.Context, run *runBinding, id string, source events.Source) (exited bool, err error) {
	// Manual close hands active work directly to SDK close. Stop additionally
	// cancels and waits for work to settle so final facts precede release.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if runtime.ExitedRuntimeProcess(ctx, run.driver) != nil {
			return false, run.driver.CloseSession(ctx, id)
		}
		process, supportsExit := run.driver.(runtime.SessionProcessLifecycle)
		if supportsExit {
			if exited, err := process.ReleaseExitedSession(ctx, id, source); exited {
				return true, err
			}
		}
		receipt, err := run.driver.Cancel(ctx, id)
		if err != nil || receipt.Result == "noActiveWork" {
			exited, closeErr := runtime.CloseBoundSessionWithExit(ctx, run.driver, id, source)
			if exited {
				return true, closeErr
			}
			// A terminal session failure can outlive its resources. The driver
			// supplies release proof only after draining its accepted events.
			if errors.Is(closeErr, runtime.ErrResourcesReleased) {
				return false, nil
			}
			if err != nil && !errors.Is(err, runtime.ErrFailedPrecondition) && runtime.ExitedRuntimeProcess(ctx, run.driver) == nil {
				return false, errors.Join(err, closeErr)
			}
			return false, closeErr
		}
		select {
		case <-ctx.Done():
			return false, fmtUnknown(ctx.Err())
		case <-ticker.C:
		}
	}
}

func fmtUnknown(err error) error {
	return errors.Join(unknownOutcome("operation_settlement_unknown", "Operation settlement remains unknown; inspect state before further action"), err)
}

func unknownOutcome(reason, message string) *runtime.OperationError {
	return &runtime.OperationError{Code: "outcome_unknown", Reason: reason, Message: message}
}

// Caller cancellation abandons only the wait. A bounded original restore owner
// keeps settling its SDK operation; no replacement resume is dispatched.
func (s *Service) ResumeSession(ctx context.Context, ref resource.SessionRef) (resource.Session, error) {
	result, err := s.resumeSessionOwned(ctx, ref, resource.SessionResume{})
	return result.Session, err
}

// ResumeSessionWithInput snapshots new caller input; it is never recovery config.
func (s *Service) ResumeSessionWithInput(ctx context.Context, ref resource.SessionRef, input runtime.Input) (resource.SessionResumed, error) {
	return s.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &input})
}

// ResumeSessionWithOptions snapshots values for the original restore owner.
func (s *Service) ResumeSessionWithOptions(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (resource.SessionResumed, error) {
	if options.InitialInput != nil {
		input, err := runtime.CopyInput(*options.InitialInput)
		if err != nil {
			return resource.SessionResumed{}, err
		}
		options.InitialInput = &input
	}
	if options.SystemPrompt != nil {
		prompt := *options.SystemPrompt
		options.SystemPrompt = &prompt
	}
	return s.resumeSessionOwned(ctx, ref, options)
}

func (s *Service) resumeSessionOwned(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (resource.SessionResumed, error) {
	if err := ctx.Err(); err != nil {
		return resource.SessionResumed{}, err
	}
	select {
	case s.resumeSlots <- struct{}{}:
	default:
		return resource.SessionResumed{}, resumeCapacityExceeded()
	}
	return awaitSessionLifecycle(ctx, func(owner context.Context) (resource.SessionResumed, error) {
		defer func() { <-s.resumeSlots }()
		return s.resumeSession(owner, ref, options)
	})
}

func lockOperation(ctx context.Context, op *sync.Mutex) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if op.TryLock() {
		return nil
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmtUnknown(ctx.Err())
		case <-ticker.C:
			if op.TryLock() {
				return nil
			}
		}
	}
}

func (s *Service) claimStopSessions(ctx context.Context, run *runBinding) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		claimed := run.admission.TryLock()
		s.mu.Lock()
		s.resumeStopOpeningDeliveryLocked(ctx, run)
		var closeErr error
		if claimed {
			run.stop.ownsSessions = true
			closeErr = run.stop.closeReleaseErr
			retained := run.blocked
			settlesRestore := false
			if retained != nil {
				owner := run.lanes[retained.entry.item.Route().SessionID]
				settlesRestore = retained.ownedBy(run, owner) && owner.closingRestore
			}
			run.stop.settlingDelivery = run.stop.settlingDelivery || !run.driverStopped && (retained == nil || settlesRestore)
		}
		s.mu.Unlock()
		if claimed {
			run.admission.Unlock()
			return closeErr
		}
		select {
		case <-ctx.Done():
			return fmtUnknown(ctx.Err())
		case <-ticker.C:
		}
	}
}

func (s *Service) resumeStopOpeningDeliveryLocked(ctx context.Context, run *runBinding) {
	retained := run.blocked
	if retained == nil || run.stop.settlingDelivery || run.driverStopped || run.err != nil {
		return
	}
	owner := retained.destination(run)
	if !retained.ownedBy(run, owner) || run.lanes[owner.session.Status.SessionID] != owner {
		return
	}
	for _, op := range run.pending {
		if op.cancel == nil || op.restoring {
			continue
		}
		select {
		case <-op.done:
			continue
		default:
			run.stop.settlingDelivery = true
			s.tryHandoffLocked(ctx, run, retained, owner)
			return
		}
	}
}

// Closing seals inputs/answers first. Cancels admitted during drain still belong
// to this lane; seal their admission atomically once all dispatches have settled.
func (s *Service) sealLane(ctx context.Context, l *lane) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		ready := l.admission.TryLock()
		if ready {
			l.releasing = true
			l.admission.Unlock()
		}
		s.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmtUnknown(ctx.Err())
		case <-ticker.C:
		}
	}
}

// Accepted lifecycle operations retain their original owner after the caller
// stops waiting. A late result remains observable through the persistent resource.
func awaitSessionLifecycle[T any](ctx context.Context, operation func(context.Context) (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() { r, err := operation(context.WithoutCancel(ctx)); done <- result{r, err} }()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		select {
		case r := <-done:
			return r.value, r.err
		default:
		}
		var zero T
		return zero, lifecycleWaitAbandoned()
	}
}

func lifecycleWaitAbandoned() error {
	return &runtime.OperationError{Code: "outcome_unknown", Reason: "lifecycle_wait_abandoned", Message: "Lifecycle operation remains owned by its original Session; inspect state before further action"}
}

func stopWaitAbandoned() error {
	return &runtime.OperationError{Code: "outcome_unknown", Reason: "runtime_stop_wait_abandoned", Message: "Stop remains owned by the original Runtime; inspect state before further action"}
}

// Without a connection delivery fence, keep the original queue until the
// shared stream ends. A reused queue can still own an older unfenced source,
// and history loads can have a separate reconciliation drain.
// Caller holds s.mu; state projection is sealed by l.closing.
func (s *Service) retireLane(run *runBinding, l *lane) bool {
	l.closingRestore = false
	stopIdleTimerLocked(l)
	s.clearContextBindingLocked(l)
	delete(run.lanes, l.session.Status.SessionID)
	//nolint:errorlint // A nested history failure cannot prove that it is the only fault.
	_, historyFailureOnly := l.err.(*historyCommitFailure)
	if l.source.SameRun(l.deliveryClosed) && l.load == nil && !l.overloaded &&
		l.commitErr == nil && (l.err == nil || historyFailureOnly) {
		for _, previous := range run.retired {
			if previous == l {
				return false
			}
		}
		close(l.queue)
		return true
	}
	if run.retired == nil {
		run.retired = map[events.Source]*lane{}
	}
	run.retired[l.source.WithWork("")] = l
	return false
}
