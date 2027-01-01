package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/attribute"

	"github.com/zoumo/mass/massd/internal/closetrace"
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
		r, err := s.readSession(ref)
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

func (s *Service) setSessionArchived(ref resource.SessionRef, archived bool) (resource.Session, error) {
	return s.updateSession(ref, func(r *resource.Session) bool {
		if r.Spec.Archived == archived {
			return false
		}
		r.Spec.Archived = archived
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
	q.PublishedOnly = true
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
	case l.queue.items <- delivery{barrier: b}:
		l.queue.wake()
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
	err := l.commitErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.flushHistory(l.session.Status.SessionID)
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
		err = l.publicationErr
		s.mu.Unlock()
	}
	finish(err)
	if err != nil {
		return resource.Session{}, err
	}
	finish = closetrace.Start(ctx, "offline_commit")
	s.mu.Lock()
	captured, hasCaptured := l.lastWorkState, l.workStateCaptured
	s.mu.Unlock()
	closed, err := s.sessionStatus(resource.SessionRef{SessionID: l.session.Status.SessionID}, func(r *resource.Session) {
		if hasCaptured {
			r.Status.LastWorkState = captured
		} else {
			r.Status.LastWorkState = workStateFromPersisted(r.Status)
		}
		offlineStatus(r)
		r.Status.Reason = settlement.reason
	})
	finish(err)
	if err != nil {
		return resource.Session{}, err
	}
	s.mu.Lock()
	s.retireLane(run, l)
	settlement.retirePendingLocked()
	s.mu.Unlock()
	<-l.done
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
// settled by a later call without replacing the Core.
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
	if run.core == nil && !errors.Is(run.err, runtime.ErrResourcesReleased) {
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
	process := runtime.ExitedRuntimeProcess(ctx, run.core)
	for _, op := range pending {
		adopted, err := s.adoptExitedResumeForStop(ctx, run, op, process != nil)
		if err != nil {
			return r, err
		}
		if op.handoff {
			if err := s.discardHandoffOpening(ctx, run, op, op.released); err != nil {
				return r, err
			}
			continue
		}
		if !adopted {
			exited := process != nil
			if !exited {
				s.mu.Lock()
				exited = run.processExited
				s.mu.Unlock()
			}
			if exited {
				closed, err := s.settleExitedOpening(ctx, run, op)
				if err != nil {
					return r, err
				}
				s.recordStoppedSession(run, attempt, closed)
			}
		}
	}
	s.mu.Lock()
	retired := make([]handoffSource, 0, len(run.retired))
	for _, old := range run.retired {
		old.processExited = old.processExited || process != nil || run.processExited
		retired = append(retired, handoffSource{run: run, lane: old, route: old.route})
	}
	s.mu.Unlock()
	for _, source := range retired {
		if s.settleHandoffSource(ctx, source, true) == "unconfirmed" {
			return r, unknownOutcome("handoff_source_release_unconfirmed", "The previous attachment has not been released")
		}
	}
	type statusSample struct {
		lane    *lane
		binding *sessionBinding
		version uint64
		state   events.SessionState
	}
	samples := map[string]statusSample{}
	s.mu.Lock()
	if len(run.pending) != 0 {
		s.mu.Unlock()
		return r, unknownOutcome("runtime_stop_unsettled", "Runtime stop remains unsettled by retained opening or stream responsibility; inspect state before further action")
	}
	if process == nil && !run.processExited {
		var toSample []struct {
			id      string
			lane    *lane
			binding *sessionBinding
			version uint64
		}
		for id, l := range run.lanes {
			if l.canSampleBindingStatusLocked(run) {
				toSample = append(toSample, struct {
					id      string
					lane    *lane
					binding *sessionBinding
					version uint64
				}{id: id, lane: l, binding: l.binding, version: l.stateVersion})
			}
		}
		if len(toSample) != 0 {
			s.mu.Unlock()
			for _, target := range toSample {
				samples[target.id] = statusSample{
					lane:    target.lane,
					binding: target.binding,
					version: target.version,
					state:   target.binding.Status().State,
				}
			}
			s.mu.Lock()
			if len(run.pending) != 0 {
				s.mu.Unlock()
				return r, unknownOutcome("runtime_stop_unsettled", "Runtime stop remains unsettled by retained opening or stream responsibility; inspect state before further action")
			}
		}
	}
	run.stop.settlingDelivery = true
	for _, lane := range run.lanes {
		if retained := lane.binding.blocked; retained != nil {
			retained.tryHandoffLocked(lane)
		}
	}
	run.stop.draining = true
	run.signalHistoryChangedLocked()
	lanes := make(map[string]*lane, len(run.lanes))
	capturedWorkStates := make(map[string]events.SessionState, len(run.lanes))
	var usageDrains []func()

	for id, l := range run.lanes {
		l.processExited = l.processExited || process != nil
		if sample, ok := samples[id]; ok && sample.lane == l && !run.processExited && !l.processExited {
			capturedWorkStates[id] = l.captureWorkStateWithSampleLocked(l.session, sample.state, sample.version)
		} else {
			capturedWorkStates[id] = l.captureWorkStateLocked(l.session)
		}
		l.closing = true
		stopIdleTimerLocked(l)
		usageDrains = append(usageDrains, s.detachUsageLocked(l))
		lanes[id] = l
	}
	s.mu.Unlock()
	for _, drain := range usageDrains {
		drain()
	}
	for id, l := range lanes {
		captured := capturedWorkStates[id]
		if _, err = s.updateSession(resource.SessionRef{SessionID: id}, func(r *resource.Session) bool {
			if r.Spec.RuntimeRef != name || r.Status.State == "offline" || r.Status.State == "closing" && r.Status.LastWorkState == captured {
				return false
			}
			r.Status.State = "closing"
			r.Status.LastWorkState = captured
			return true
		}); err != nil {
			return r, err
		}
		if err := s.retryLaneHistory(ctx, l); err != nil {
			return r, err
		}
	}
	for _, l := range lanes {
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
			err := l.binding.release(ctx, false)
			if errors.Is(err, runtime.ErrResourcesReleased) {
				err = nil
			}
			exited := l.binding.exited(ctx)
			s.mu.Lock()
			l.processExited = l.processExited || exited
			l.nativeClosed = err == nil
			if err != nil {
				l.releasing = l.processExited || l.binding.releasing.Load()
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
	if run.process == nil {
		if process != nil {
			run.process = process
		} else if owner, ok := run.core.(agent.LocalProcessOwner); ok {
			if local, valid := owner.LocalProcess(); valid {
				run.process = local
			}
		}
	}
	if run.core != nil && !run.coreStopped {
		if err := run.core.Stop(ctx); err != nil {
			return r, &runtime.OperationError{
				Code:    "outcome_unknown",
				Reason:  "runtime_stop_unconfirmed",
				Message: "Runtime stop result unconfirmed; inspect state before further action",
			}
		}
		run.coreStopped = true
	}
	if run.process != nil {
		if err := run.process.WaitRelease(ctx); err != nil {
			return r, err
		}
	}
	if err := s.stopPublicationError(lanes); err != nil {
		return r, err
	}
	for id := range lanes {
		captured := capturedWorkStates[id]
		closed, err := s.updateSession(resource.SessionRef{SessionID: id}, func(r *resource.Session) bool {
			if r.Spec.RuntimeRef != name || r.Status.State == "offline" {
				return false
			}
			offlineStatus(r)
			r.Status.LastWorkState = captured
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
	for _, l := range lanes {
		l.queue.close()
	}
	run.drained = true
	if run.core != nil {
		close(run.done)
	}
	s.registry.Remove(name)
	delete(s.runs, name)
	s.mu.Unlock()
	for _, l := range lanes {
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

// Resume shares only the original opening outcome. Each waiter
// reads its own snapshot and checks that the same lane is still current.
type resumeAttempt struct {
	rotating bool
	done     chan struct{}
	lane     *lane
	err      error
}

// A caller joining an already confirmed opening can finish its own input
// on that exact attachment even if the first status observation is unknown.
// A later Resume still needs a reusable observed state.
func (s *Service) reusableLaneLocked(r resource.Session, confirmed *lane) *lane {
	run := s.runs[r.Spec.RuntimeRef]
	id := r.Status.SessionID
	if run == nil || !run.started || run.stopping || s.closing || run.admissionError() != nil || s.sessionCloseAcceptedLocked(id) {
		return nil
	}
	l := run.lanes[id]
	key := addressKey(runtime.Address{Namespace: r.Metadata.Namespace, SessionName: r.Metadata.Name})
	if l == nil || l.parked || l.route != r.Recovery.Route || l.binding == nil || !sameSessionIdentity(l.session.Metadata, r) || run.pending[key] != nil ||
		l.closing || l.releasing || l.processExited || l.err != nil || l.overloaded || l.binding.releasing.Load() ||
		l.load != nil && !l.load.complete.Load() {
		return nil
	}
	switch r.Status.State {
	case events.Idle, events.Running, events.RequiresAction, events.Unknown:
		if l == confirmed || !l.stateObserved || l.observedState != events.Unknown {
			return l
		}
	}
	return nil
}

func (s *Service) resumeSession(ctx context.Context, r resource.Session, options resource.SessionResume, attempt *resumeAttempt) (_ resource.SessionTransition, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.resume")
	defer func() { finishOperation(span, resultErr, "") }()
	recordSettlement := func(reason string) {
		span.SetAttributes(attribute.String("resume.pending_settlement", reason))
	}
	initialTarget, runtimeName := r, r.Spec.RuntimeRef
	reject := func(reason string) (resource.SessionTransition, error) {
		span.SetAttributes(attribute.String("resume.admission_rejection", reason))
		return resource.SessionTransition{Session: r}, resumeOwnerConflict()
	}
	ref := resource.SessionRef{SessionID: r.Status.SessionID}
	unlock, err := s.sessionOperation(ref.SessionID)
	if err == nil {
		defer unlock()
	}
	defer func() {
		s.mu.Lock()
		delete(s.resumes, ref.SessionID)
		attempt.err = resultErr
		close(attempt.done)
		s.mu.Unlock()
	}()
	if err != nil {
		return reject("session_close_accepted")
	}
	r, err = s.readSession(ref)
	if err != nil {
		return resource.SessionTransition{Session: r}, err
	}
	if !sameSessionRoute(initialTarget, r) {
		return reject("session_identity_changed")
	}
	if result, known, err := s.resumeKnownInput(r, options.Prompt); known || err != nil {
		return result, err
	}
	s.mu.Lock()
	attempt.lane = s.reusableLaneLocked(r, nil)
	stopping := s.closing || s.runs[runtimeName] != nil && s.runs[runtimeName].stopping
	s.mu.Unlock()
	if stopping {
		return resource.SessionTransition{Session: r}, resumeRuntimeUnavailable()
	}
	if attempt.lane != nil {
		if options.CredentialRotation != nil {
			return reject("credential_rotation_online")
		}
		if options.Prompt == nil {
			state, lastWork, valid := s.currentSessionState(r, attempt.lane)
			if !valid {
				return reject("session_owner_changed")
			}
			r.Status.State = state
			r.Status.LastWorkState = lastWork
		}
		recordSettlement("reused")
		return resource.SessionTransition{Session: r}, nil
	}
	spec := r.Spec.SessionSpec
	if rotation := options.CredentialRotation; rotation != nil {
		spec.MCPServers, err = rotatedCredentialServers(r, *rotation)
		if err != nil {
			return resource.SessionTransition{Session: r}, err
		}
	}
	if options.SystemPrompt != nil {
		spec.SystemPrompt = *options.SystemPrompt
	}
	if err := validateSessionConfig(spec); err != nil {
		return resource.SessionTransition{Session: r}, err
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
		return resource.SessionTransition{Session: r}, runtime.FailedPrecondition("unresolved history load cannot be resumed or reimported")
	}
	runtimeRecord, err := s.GetRuntime(r.Spec.RuntimeRef)
	if err != nil {
		return resource.SessionTransition{Session: r}, err
	}
	if r.Recovery.RuntimeUID == "" || runtimeRecord.Metadata.UID != r.Recovery.RuntimeUID {
		return reject("runtime_identity_changed")
	}
	if err := s.validateCommittedHistory(ctx, r); err != nil {
		return resource.SessionTransition{Session: r}, err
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
		return resource.SessionTransition{Session: r}, err
	}
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	s.mu.Unlock()
	if run == nil || run.runtimeUID != r.Recovery.RuntimeUID {
		return resource.SessionTransition{Session: r}, resumeRuntimeUnavailable()
	}
	span.SetAttributes(providerAttribute(run.provider))
	resolvedSpec, err := s.resolveSessionSpec(run, spec, false)
	if err != nil {
		return resource.SessionTransition{Session: r}, err
	}
	initial := options.Prompt
	if initial != nil {
		if err := run.core.ValidateInitialInput(*initial); err != nil {
			return resource.SessionTransition{Session: r}, err
		}
	}
	run.admission.RLock()
	defer run.admission.RUnlock()
	r, err = s.readSession(ref)
	if err != nil {
		return resource.SessionTransition{Session: r}, err
	}
	if !sameSessionRoute(initialTarget, r) {
		return reject("session_identity_changed")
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
	if rotation := options.CredentialRotation; rotation != nil {
		if r.Metadata.ResourceVersion != rotation.ResourceVersion || r.Status.State != "offline" {
			return reject("credential_snapshot_changed")
		}
		// Reconciliation compares the requested spec with the persisted one.
		op.requested.Spec.MCPServers = spec.MCPServers
	}
	s.mu.Lock()
	if conflict := resumeOpeningConflictLocked(run, r.Status.SessionID, k); conflict != "" {
		s.mu.Unlock()
		return reject(conflict)
	}
	if s.closing || run.stopping || !run.started || s.runs[runtimeName] != run {
		s.mu.Unlock()
		return resource.SessionTransition{Session: r}, resumeRuntimeUnavailable()
	}
	if err := run.admissionError(); err != nil {
		s.mu.Unlock()
		return resource.SessionTransition{Session: r}, upstreamResumeError(err)
	}
	if len(run.pending)+len(run.lanes) >= queueCapacity {
		s.mu.Unlock()
		return resource.SessionTransition{Session: r}, resumeCapacityExceeded()
	}
	run.pending[k] = op
	s.mu.Unlock()
	markOpening := func(session *resource.Session) {
		session.Status.State = "opening"
		session.Status.Reason = ""
	}
	if options.CredentialRotation != nil {
		// A conflict invalidates the caller's snapshot. Never retry this write
		// against a newer generation or a different controller.
		openingSession := op.requested
		markOpening(&openingSession)
		_, err = s.meta.UpdateSession(openingSession)
		if errors.Is(err, store.ErrConflict) {
			err = resumeOwnerConflict()
		}
	} else {
		_, err = s.sessionStatus(ref, markOpening)
	}
	if err != nil {
		s.mu.Lock()
		if run.pending[k] == op {
			delete(run.pending, k)
		}
		s.mu.Unlock()
		recordSettlement("not_dispatched")
		return resource.SessionTransition{Session: r}, err
	}
	settleFailure := func() (resource.Session, bool, error) {
		s.mu.Lock()
		released, deliveryPending := op.released, op.failedRestoreDeliveryPending()
		s.mu.Unlock()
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
			if err := s.settleFailedRestore(run, op, k); err != nil {
				recordSettlement("delivery_unsettled")
				return current, true, err
			}
			recordSettlement("released")
		}
		return current, deliveryPending, statusErr
	}
	binding := s.bindOpening(nativeCtx, run, op)
	native, err := binding.Open(nativeCtx, runtime.OpenRequest{
		ResumeID:         r.Status.NativeID,
		Spec:             resolvedSpec,
		OverridePrompt:   options.SystemPrompt != nil,
		RecoverHistory:   true,
		HistoryAnchor:    r.Recovery.Anchor,
		ExpectedLocalCwd: r.Recovery.LocalCwd,
	})
	if err != nil {
		// A failed open can still return a verified native connection.
		// Retain its source and settle only that original connection's resources.
		released := errors.Is(err, runtime.ErrResourcesReleased)
		watchExit := native.SessionID == r.Status.NativeID && native.Source.SameRun(native.Source)
		exitKnown := watchExit && binding.terminal(ctx)
		if native.SessionID != "" {
			released = false
			if !exitKnown {
				exited, cleanup := s.tryCloseResumeBinding(ctx, op)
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
		buffered := op.hasPendingDelivery()
		s.mu.Unlock()
		current, deliveryPending, settlementErr := settleFailure()
		if watchExit && (!released || exitKnown && (deliveryPending || settlementErr != nil)) {
			s.watchFailedResumeProcess(context.WithoutCancel(ctx), run, op, native, exitKnown)
		}
		if !released || deliveryPending || settlementErr != nil {
			return resource.SessionTransition{Session: r}, unconfirmedResume(errors.Join(err, settlementErr))
		}
		if public, ok := errors.AsType[*runtime.OperationError](err); ok && public.Code == "outcome_unknown" {
			return resource.SessionTransition{Session: r}, err
		}
		noNativeEffects := native.SessionID == "" && !buffered && !errors.Is(err, runtime.ErrWorkUnsettled)
		if noNativeEffects {
			switch {
			case errors.Is(err, runtime.ErrResumeCapacity):
				return resource.SessionTransition{Session: current}, resumeCapacityExceeded()
			case errors.Is(err, runtime.ErrResumeUnavailable):
				return resource.SessionTransition{Session: current}, resumeRuntimeUnavailable()
			case errors.Is(err, runtime.ErrRecoveryMaterialMissing):
				switch {
				case op.requested.Status.State == "offline" && op.requested.Status.Reason == resource.SessionReasonRecoveryMissing:
					return resource.SessionTransition{Session: current}, sessionRecoveryMissing()
				case op.requested.Status.State == "offline" && op.requested.Status.Reason == resource.SessionReasonOwnerReleased:
					failed, writeErr := s.sessionStatus(ref, func(r *resource.Session) {
						r.Status.Reason = resource.SessionReasonRecoveryMissing
					})
					if writeErr != nil {
						return resource.SessionTransition{Session: r}, unconfirmedResume(writeErr)
					}
					return resource.SessionTransition{Session: failed}, sessionRecoveryMissing()
				case op.requested.Status.State == events.Unknown:
					return resource.SessionTransition{Session: current}, &runtime.OperationError{
						Code: "conflict", Reason: runtime.ResumeReasonRecoveryMaterialMissing,
						Message: "Recovery material for the original session is missing",
					}
				}
			}
		}
		return resource.SessionTransition{Session: r}, upstreamResumeError(err)
	}
	s.mu.Lock()
	op.native = native
	s.mu.Unlock()
	identityErr := resource.ValidateSessionID(native.SessionID)
	if identityErr == nil && native.SessionID != r.Status.NativeID {
		identityErr = errors.New("resume returned a replacement identity")
	}
	if identityErr != nil {
		cleanup := s.releaseOpening(ctx, op)
		s.mu.Lock()
		op.released = cleanup == nil
		s.mu.Unlock()
		_, _, settlementErr := settleFailure()
		if cleanup != nil {
			return resource.SessionTransition{Session: r}, errors.Join(&runtime.OperationError{Code: "outcome_unknown", Reason: "resume_identity_cleanup_unknown", Message: "Unexpected resume identity cleanup remains unsettled"}, cleanup, settlementErr)
		}
		if settlementErr != nil {
			return resource.SessionTransition{Session: r}, unconfirmedResume(errors.Join(identityErr, settlementErr))
		}
		return resource.SessionTransition{Session: r}, identityErr
	}
	openingState := binding.openingState(native.Source)
	r, err = s.sessionStatus(ref, func(r *resource.Session) {
		r.Recovery.RuntimeGeneration = run.generation
		if r.Recovery.LocalCwd == "" {
			r.Recovery.LocalCwd = native.LocalCwd
		}
		var lastWork events.SessionState
		if !confirmedOnlineState(openingState) {
			lastWork = workState(r.Status.LastWorkState)
		}
		r.Status = resource.SessionStatus{
			SessionID: r.Status.SessionID, NativeID: r.Status.NativeID, State: openingState, LastWorkState: lastWork, AppliedGeneration: r.Metadata.Generation,
			RuntimeGeneration: run.generation, Capabilities: new(native.Capabilities.Clone()),
			EffectiveTools: new(native.EffectiveTools), ContextUsage: contextUsageStale(r.Status.ContextUsage),
			TokenUsage: r.Status.TokenUsage,
		}
	})
	if err != nil {
		cleanupCtx := context.WithoutCancel(ctx)
		exited, cleanup := s.tryCloseResumeBinding(ctx, op)
		s.mu.Lock()
		op.operationErr = err
		op.released = cleanup == nil
		op.processExited = exited
		s.mu.Unlock()
		if (exited || cleanup != nil) && native.Source.SameRun(native.Source) {
			s.watchFailedResumeProcess(cleanupCtx, run, op, native, exited)
		}
		recordSettlement("status_commit_failed")
		return resource.SessionTransition{Session: r}, unconfirmedResume(errors.Join(err, cleanup))
	}
	s.mu.Lock()
	l := binding.openedLane(r, native.Source)
	if shared := s.sessionDialogueLocked(r.Status.SessionID); shared != nil {
		l.ledger = shared
	}
	l.err = op.err
	run.lanes[r.Status.SessionID] = l
	s.bindContextLocked(run, l)
	if report := native.HistoryCoverage; report != nil {
		reason := report.GapReason
		if reason == "" {
			reason = "delivery_boundary_unverified"
		}
		event, gapErr := coverageGap(l, reason)
		if gapErr != nil {
			l.err = errors.Join(l.err, gapErr)
		} else {
			l.queue.push(delivery{item: events.StreamItem{Event: event}})
		}
	}
	s.mu.Unlock()
	go s.process(context.WithoutCancel(ctx), run, l)
	s.watchSession(context.WithoutCancel(ctx), run, l, r.Status.SessionID, native.Source)
	if err := s.flushOpening(ctx, run, l, op); err != nil {
		recordSettlement("delivery_unsettled")
		return resource.SessionTransition{Session: r}, unconfirmedResume(err)
	}
	archived := r.Spec.Archived
	if archived {
		// Keep input admission closed until the original delivery and the
		// visibility update have settled. Never resubmit the initial input.
		err = s.drainLane(ctx, l)
		s.mu.Lock()
		err = errors.Join(err, l.err, l.publicationErr)
		s.mu.Unlock()
		if err != nil {
			recordSettlement("delivery_unsettled")
			return resource.SessionTransition{Session: r}, unconfirmedResume(err)
		}
		restored, err := s.setSessionArchived(ref, false)
		if err != nil {
			recordSettlement("status_commit_failed")
			return resource.SessionTransition{Session: r}, unconfirmedResume(err)
		}
		r = restored
	}
	s.mu.Lock()
	if run.pending[k] == op {
		delete(run.pending, k)
	}
	s.scheduleIdleLocked(ctx, run, l)
	// For archived sessions the delivery barrier above is the commit point.
	// Later events belong to the restored connection.
	var resumeErr error
	if !archived {
		resumeErr = l.err
	}
	attempt.lane = l
	s.mu.Unlock()
	recordSettlement("bound")
	result := resource.SessionTransition{Session: r}
	if resumeErr != nil {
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
	if closeAccepted || opts.expected != nil && s.reusableLaneLocked(r, opts.expected) != opts.expected {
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
			// observation. The current live lane and Session dispatch still prove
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
	otherAttachment := pending != nil && pending.handoff && l != nil &&
		pending.requested.Recovery.Route == l.route && pending.binding != l.binding
	available := run.started && live && !l.parked && l.route == r.Recovery.Route && !l.releasing && (pending == nil || otherAttachment)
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
			samePrompt := opts.promptID != "" && opts.promptID == l.promptInFlight
			s.mu.Unlock()
			run.admission.RUnlock()
			if samePrompt {
				return nil, nil, errSamePromptInFlight
			}
			return nil, nil, err
		}
		l.promptInFlight = opts.promptID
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
func (s *Service) stopPublicationError(lanes map[string]*lane) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lane := range lanes {
		if lane.publicationErr != nil {
			return lane.publicationErr
		}
	}
	return nil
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
	result, err := s.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{})
	return result.Session, err
}

// ResumeSessionWithOptions snapshots each caller’s input before sharing the restore.
func (s *Service) ResumeSessionWithOptions(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (resource.SessionTransition, error) {
	if options.CredentialRotation != nil {
		if options.Prompt != nil || options.SystemPrompt != nil || ref.SessionID == "" {
			return resource.SessionTransition{}, runtime.InvalidArgument("credential rotation requires a Session ID and excludes prompt and systemPrompt")
		}
		rotation := *options.CredentialRotation
		options.CredentialRotation = &rotation
	}
	if options.Prompt != nil {
		input, err := runtime.CopyInput(*options.Prompt)
		if err != nil {
			return resource.SessionTransition{}, err
		}
		options.Prompt = new(input.WithID())
	}
	if options.SystemPrompt != nil {
		prompt := *options.SystemPrompt
		options.SystemPrompt = &prompt
	}
	return s.resumeSessionOwned(ctx, ref, options)
}

func (s *Service) resumeSessionOwned(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (resource.SessionTransition, error) {
	if err := ctx.Err(); err != nil {
		return resource.SessionTransition{}, err
	}
	r, err := s.readSession(ref)
	if err != nil {
		return resource.SessionTransition{Session: r}, err
	}
	return s.resumeSessionSnapshot(ctx, r, options)
}

func (s *Service) ResumeSessionV7(ctx context.Context, ref resource.SessionRef, options resource.SessionResumeV7) (resource.Session, error) {
	rotation := options.CredentialRotation
	if ref.SessionID != "" {
		return resource.Session{}, runtime.InvalidArgument("internal Session ID is not a v7 reference")
	}
	if rotation != nil && (ref.NativeID != "" || options.SystemPrompt != nil) {
		return resource.Session{}, runtime.InvalidArgument("credential rotation requires a permanent Session name and excludes systemPrompt")
	}
	if err := ctx.Err(); err != nil {
		return resource.Session{}, err
	}
	snapshot, err := s.readSession(ref)
	if err != nil {
		return resource.Session{}, err
	}
	if err := rejectIncompleteLegacyLoad(snapshot); err != nil {
		return resource.Session{}, err
	}
	var resume resource.SessionResume
	if options.SystemPrompt != nil {
		prompt := *options.SystemPrompt
		if !utf8.ValidString(prompt) || strings.ContainsRune(prompt, 0) {
			return resource.Session{}, runtime.InvalidArgument("invalid systemPrompt")
		}
		resume.SystemPrompt = &prompt
	}
	if rotation != nil {
		resume.CredentialRotation = &resource.CredentialRotation{
			SessionUID: snapshot.Metadata.UID, ResourceVersion: rotation.ResourceVersion,
			PreviousPath: rotation.PreviousPath, Previous: rotation.Previous, Next: rotation.Next,
		}
	}
	result, err := s.resumeSessionSnapshot(ctx, snapshot, resume)
	return result.Session, err
}

func rejectIncompleteLegacyLoad(session resource.Session) error {
	if status := session.Status.HistoryLoad; status != nil && status.Phase != "completed" {
		return &runtime.OperationError{
			Code: "failed_precondition", Reason: "legacy_load_incomplete",
			Message: "The Session has an unfinished v6 load",
		}
	}
	return nil
}

func (s *Service) resumeSessionSnapshot(ctx context.Context, r resource.Session, options resource.SessionResume) (resource.SessionTransition, error) {
	id := r.Status.SessionID
	if options.Prompt != nil {
		if result, known, err := s.resumeKnownInput(r, options.Prompt); known || err != nil {
			return result, err
		}
		rt, err := s.GetRuntime(r.Spec.RuntimeRef)
		if err != nil {
			return resource.SessionTransition{}, err
		}
		if err := s.registry.ValidateInitialInput(rt.Spec.Type, r.Spec.RuntimeRef, *options.Prompt); err != nil {
			return resource.SessionTransition{}, err
		}
	}
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	if s.closing || run != nil && run.stopping {
		s.mu.Unlock()
		return resource.SessionTransition{Session: r}, resumeRuntimeUnavailable()
	}
	if r.Status.State == "closing" {
		s.mu.Unlock()
		return resource.SessionTransition{Session: r}, resumeOwnerConflict()
	}
	attempt := s.resumes[id]
	var result resource.SessionTransition
	var err error
	if attempt != nil {
		s.mu.Unlock()
		if attempt.rotating || options.CredentialRotation != nil {
			return resource.SessionTransition{Session: r}, resumeOwnerConflict()
		}
		result, err = s.waitForResume(ctx, r, attempt, options.Prompt)
	} else {
		select {
		case s.resumeSlots <- struct{}{}:
		default:
			s.mu.Unlock()
			return resource.SessionTransition{}, resumeCapacityExceeded()
		}
		attempt = &resumeAttempt{done: make(chan struct{}), rotating: options.CredentialRotation != nil}
		s.resumes[id] = attempt
		s.mu.Unlock()
		result, err = awaitSessionLifecycle(ctx, func(owner context.Context) (resource.SessionTransition, error) {
			defer func() { <-s.resumeSlots }()
			return s.resumeSession(owner, r, options, attempt)
		})
		// The original owner retains its accepted input if the caller leaves
		// during opening. Waiters never inherit or replay that input.
		if failure, ok := errors.AsType[*runtime.OperationError](err); ok && failure.Reason == "lifecycle_wait_abandoned" && options.Prompt != nil {
			go func() {
				<-attempt.done
				if attempt.err == nil && attempt.lane != nil {
					s.submitResumeInput(context.WithoutCancel(ctx), resource.SessionTransition{Session: r}, attempt.lane, *options.Prompt)
				}
			}()
		}
	}
	if err != nil || options.Prompt == nil || result.PromptReceipt != nil || result.PromptError != nil {
		return result, err
	}
	return s.submitResumeInput(ctx, result, attempt.lane, *options.Prompt), nil
}

func (s *Service) resumeKnownInput(session resource.Session, initial *runtime.Input) (resource.SessionTransition, bool, error) {
	result := resource.SessionTransition{Session: session}
	receipt, known, err := s.knownInitialInput(session, initial)
	if !known {
		return result, false, err
	}
	return resumeInputResult(result, receipt, err), true, nil
}

func (s *Service) knownInitialInput(session resource.Session, initial *runtime.Input) (runtime.InputReceipt, bool, error) {
	if initial == nil || initial.InputID == "" {
		return runtime.InputReceipt{}, false, nil
	}
	entry, found, err := s.findInput(session, initial.InputID)
	if err != nil || !found {
		return runtime.InputReceipt{}, false, err
	}
	input := *initial
	if input.Purpose == "" {
		input.Purpose = agent.UserInputPurposeUser
	}
	receipt, resultErr := inputResult(entry, session, input)
	return receipt, true, resultErr
}

// Only the binding is shared. A delayed caller must never target a successor.
func (s *Service) submitResumeInput(ctx context.Context, result resource.SessionTransition, l *lane, input runtime.Input) resource.SessionTransition {
	var err error
	receipt := runtime.InputReceipt{InputID: input.InputID, Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	if err = lockOperation(ctx, &l.resumeInput); err == nil {
		defer l.resumeInput.Unlock()
		receipt, err = s.sendPrompt(ctx, result.Session, input, promptAttachment{lane: l})
		if current, readErr := s.readSession(resource.SessionRef{SessionID: result.Status.SessionID}); readErr == nil {
			result.Session = current
		}
	}
	return resumeInputResult(result, receipt, err)
}

func resumeInputResult(result resource.SessionTransition, receipt runtime.InputReceipt, err error) resource.SessionTransition {
	result.PromptReceipt, result.PromptError = initialInputOutcome("resume", receipt, err)
	return result
}

func initialInputOutcome(operation string, receipt runtime.InputReceipt, err error) (*runtime.InputReceipt, *runtime.OperationError) {
	var evidence *runtime.InputReceipt
	if receipt != (runtime.InputReceipt{}) {
		evidence = &receipt
	}
	if public, ok := errors.AsType[*runtime.OperationError](err); ok {
		return evidence, public
	}
	if err != nil && receipt.Acceptance.Sent != nil && !*receipt.Acceptance.Sent {
		return evidence, &runtime.OperationError{Code: "conflict", Reason: "input_not_sent", Message: "Initial input was not sent"}
	}
	if err != nil {
		return evidence, &runtime.OperationError{Code: "outcome_unknown", Reason: operation + "_input_unverified", Message: "Initial input result unconfirmed"}
	}
	return evidence, resource.InitialInputError(operation, evidence)
}

func (s *Service) waitForResume(ctx context.Context, r resource.Session, current *resumeAttempt, initial *runtime.Input) (resource.SessionTransition, error) {
	id := r.Status.SessionID
	select {
	case <-ctx.Done():
		return resource.SessionTransition{}, lifecycleWaitAbandoned()
	case <-current.done:
	}
	latest, err := s.readSession(resource.SessionRef{SessionID: id})
	if err != nil {
		return resource.SessionTransition{}, err
	}
	if !sameSessionRoute(r, latest) {
		return resource.SessionTransition{}, resumeOwnerConflict()
	}
	if result, known, err := s.resumeKnownInput(latest, initial); known || err != nil {
		return result, err
	}
	if current.err != nil {
		return resource.SessionTransition{Session: latest}, current.err
	}
	s.mu.Lock()
	var confirmed *lane
	if initial != nil {
		confirmed = current.lane
	}
	valid := current.lane != nil && s.reusableLaneLocked(latest, confirmed) == current.lane
	s.mu.Unlock()
	if valid && initial == nil {
		latest.Status.State, latest.Status.LastWorkState, valid = s.currentSessionState(latest, current.lane)
	}
	if !valid {
		return resource.SessionTransition{}, resumeOwnerConflict()
	}
	return resource.SessionTransition{Session: latest}, nil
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
		var closeErr error
		if claimed {
			run.stop.ownsSessions = true
			closeErr = run.stop.closeReleaseErr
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

func (s *Service) retireLane(run *runBinding, l *lane) {
	stopIdleTimerLocked(l)
	s.clearContextBindingLocked(l)
	if run.lanes[l.session.Status.SessionID] == l {
		delete(run.lanes, l.session.Status.SessionID)
	}
	delete(run.retired, l.binding)
	l.queue.close()
}
