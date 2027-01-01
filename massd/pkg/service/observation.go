package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (s *Service) watchCore(ctx context.Context, run *runBinding) {
	core := run.core
	go func() {
		err := core.Wait(ctx)
		if ctx.Err() == nil {
			s.releaseExitedRuntime(ctx, run, agent.ProcessExit{WaitErr: err})
		}
	}()
}

func (s *Service) releaseExitedRuntime(ctx context.Context, run *runBinding, exit agent.ProcessExit) {
	s.mu.Lock()
	if s.runs[run.runtimeName] != run || run.processExited {
		s.mu.Unlock()
		return
	}
	run.processExited = true
	for _, l := range run.lanes {
		l.captureWorkStateLocked(l.session)
	}
	if run.stopping {
		s.mu.Unlock()
		return
	}
	attempt := s.startStopLocked(ctx, run)
	s.mu.Unlock()
	log := slog.With("scope", "runtime", "runtime", run.runtimeName, "run_id", run.id, "provider", run.provider, "wait_succeeded", exit.WaitErr == nil)
	log.Info("Runtime Core terminated", "stage", "core_wait")
	<-attempt.done
	if attempt.err != nil {
		log.Warn("Owner settlement incomplete", "stage", "runtime_stop", "reason", closetrace.Outcome(attempt.err))
	} else {
		log.Info("Owner settled", "stage", "runtime_stop")
	}
}

const sessionObservationLost = "session_observation_lost"

const (
	releaseTimeout = 30 * time.Second
)

func (s *Service) watchFailedResumeProcess(ctx context.Context, run *runBinding, op *opening, native runtime.SessionInfo, exitKnown bool) {
	go func() {
		if !exitKnown {
			_ = op.binding.Wait(ctx)
			if ctx.Err() != nil || op.binding.releasing.Load() {
				return
			}
		}
		s.releaseFailedResumeProcess(ctx, run, op, native)
	}()
}

func (s *Service) releaseFailedResumeProcess(ctx context.Context, run *runBinding, op *opening, native runtime.SessionInfo) {
	id := op.requested.Status.SessionID
	key := addressKey(op.address)
	currentLocked := func() bool {
		return s.runs[run.runtimeName] == run && run.pending[key] == op && run.lanes[id] == nil &&
			op.native.SessionID == native.SessionID && op.native.Source.SameRun(native.Source)
	}
	s.mu.Lock()
	current := currentLocked()
	if current {
		// Stop can take ownership before the watcher reaches the close guard.
		op.processExited = true
	}
	closeAllowed := current && !s.closing && !run.stopping
	s.mu.Unlock()
	if !closeAllowed {
		return
	}
	releaseCtx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	_, err := s.closeSessionWithGuard(releaseCtx, resource.SessionRef{SessionID: id}, func(current resource.Session, _ bool) bool {
		return current.Metadata.UID == op.requested.Metadata.UID && currentLocked() && !s.closing && !run.stopping
	})
	if err != nil && !errors.Is(err, errSessionOperationGuardRejected) {
		slog.Warn("Owner settlement incomplete", "runtime", run.runtimeName, "session_id", id,
			"stage", "failed_resume_release", "reason", closetrace.Outcome(err))
	}
}

func (s *Service) releaseExitedSession(ctx context.Context, run *runBinding, l *lane, id string, source events.Source) {
	currentLocked := func() bool {
		return s.runs[l.session.Spec.RuntimeRef] == run && run.lanes[id] == l && l.source.SameRun(source)
	}
	s.mu.Lock()
	if l.parked && s.runs[run.runtimeName] == run && (currentLocked() || run.retired[l.binding] == l) && l.source.SameRun(source) {
		l.processExited = true
		old := handoffSource{run: run, lane: l, route: l.route}
		s.mu.Unlock()
		s.stopHandoffSource(ctx, old)
		return
	}
	// Load cleanup can record the exit before the watcher claims release.
	if !currentLocked() || l.processExited && l.releasing {
		s.mu.Unlock()
		return
	}
	l.captureWorkStateLocked(l.session)
	l.processExited = true
	l.releasing = true
	s.invalidateIdleLocked(l)
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	log := slog.With("scope", "session", "runtime", l.session.Spec.RuntimeRef, "session_id", id, "source", source)
	_, err := s.closeSessionWithGuard(ctx, resource.SessionRef{SessionID: id}, func(current resource.Session, _ bool) bool {
		return current.Metadata.UID == l.session.Metadata.UID && current.Spec.RuntimeRef == l.session.Spec.RuntimeRef &&
			current.Status.NativeID == l.session.Status.NativeID &&
			!l.parked && currentLocked() && !s.closing && !run.stopping && !l.closing
	})
	if err == nil {
		log.Info("Owner settled", "stage", "session_release")
	} else if !errors.Is(err, errSessionOperationGuardRejected) {
		log.Warn("Owner settlement incomplete", "stage", "session_release", "reason", closetrace.Outcome(err))
	}
}

func (s *Service) observationLost(run *runBinding, l *lane, native runtime.SessionInfo) {
	unlock, err := s.sessionOperation(native.SessionID)
	if err != nil {
		return
	}
	defer unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.observationCurrentLocked(run, l, native) {
		return
	}
	_, err = s.sessionStatus(resource.SessionRef{SessionID: native.SessionID}, func(session *resource.Session) {
		if session.Metadata.UID != l.session.Metadata.UID || session.Status.State == "closing" || session.Status.State == "offline" {
			return
		}
		session.Status.LastWorkState = l.captureWorkStateLocked(*session)
		session.Status.State = events.Unknown
		session.Status.Reason = sessionObservationLost
	})
	if err != nil {
		slog.Warn("session observation loss status failed", "session_id", native.SessionID, "error", err)
	}
}

func (s *Service) observationCurrentLocked(run *runBinding, l *lane, native runtime.SessionInfo) bool {
	return !s.closing && !run.stopping && !l.parked && !l.closing && !l.releasing &&
		s.runs[l.session.Spec.RuntimeRef] == run && run.lanes[native.SessionID] == l && l.source.SameRun(native.Source)
}
