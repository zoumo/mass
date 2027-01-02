package service

import (
	"context"
	"log/slog"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (s *Service) ArchiveSession(ref resource.SessionRef) (resource.Session, error) {
	return s.ArchiveSessionWithForce(context.Background(), ref, false)
}

func (s *Service) ArchiveSessionWithForce(ctx context.Context, ref resource.SessionRef, force bool) (resource.Session, error) {
	if err := ctx.Err(); err != nil {
		return resource.Session{}, err
	}
	return awaitSessionLifecycle(ctx, func(owner context.Context) (resource.Session, error) {
		mode := archiveIdle
		if force {
			mode = archiveForce
		}
		return s.closeSession(owner, ref, nil, mode)
	})
}

func interruptForArchive(ctx context.Context, binding *sessionBinding) {
	if target, ok := binding.Session.(runtime.ArchiveInterrupter); ok {
		target.InterruptForArchive(ctx)
	}
}

// The close fence blocks new input while the attachment is inspected.
func (s *Service) archiveBusy(run *runBinding, r resource.Session) bool {
	if r.Status.State == events.Running || r.Status.State == events.RequiresAction {
		return true
	}
	if run == nil {
		return false
	}
	s.mu.Lock()
	l := run.lanes[r.Status.SessionID]
	if l == nil {
		// Close adopts this opening by address. Until release, its owner
		// may still be running even without a published lane.
		key := addressKey(runtime.Address{Namespace: r.Metadata.Namespace, SessionName: r.Metadata.Name})
		opening := run.pending[key]
		busy := opening != nil && !opening.released
		s.mu.Unlock()
		return busy
	}
	binding := l.binding
	busy := l.inputInFlight ||
		(l.stateObserved && (l.observedState == events.Running || l.observedState == events.RequiresAction))
	s.mu.Unlock()
	if busy || !l.admission.TryLock() {
		return true
	}
	l.admission.Unlock()
	status := binding.Status()
	if status.State == events.Running || status.State == events.RequiresAction || len(status.Background) > 0 {
		return true
	}
	pending, supported, err := binding.PendingInteractions()
	return err != nil || (supported && len(pending) > 0)
}

func (s *Service) UnarchiveSession(ref resource.SessionRef) (resource.Session, error) {
	r, err := s.readSession(ref)
	if err != nil {
		return r, err
	}
	unlock, err := s.sessionOperation(r.Status.SessionID)
	if err != nil {
		return r, err
	}
	defer unlock()
	fixed := resource.SessionRef{SessionID: r.Status.SessionID}
	if ref.NativeID != "" {
		current, err := s.readSession(fixed)
		if err != nil {
			return current, err
		}
		if !sameSessionRoute(r, current) {
			return current, runtime.FailedPrecondition("Session target changed before unarchive")
		}
	}
	return s.commitArchive(context.Background(), fixed, false)
}

func (s *Service) commitArchive(ctx context.Context, ref resource.SessionRef, archived bool) (resource.Session, error) {
	r, err := s.setSessionArchived(ref, archived)
	if err != nil {
		return r, err
	}
	if err := s.syncNativeArchive(ctx, r); err != nil {
		slog.WarnContext(ctx, "Native session archive update failed", "session_id", r.Status.SessionID, "archived", archived)
	}
	return r, nil
}

func (s *Service) syncNativeArchive(ctx context.Context, r resource.Session) error {
	name := r.Spec.RuntimeRef
	s.mu.Lock()
	run := s.runs[name]
	s.mu.Unlock()
	if run == nil {
		rt, err := s.GetRuntime(name)
		if err != nil || rt.Spec.Type != "codex" {
			return err
		}
		if _, err := s.StartRuntime(ctx, name); err != nil {
			return err
		}
		s.mu.Lock()
		run = s.runs[name]
		s.mu.Unlock()
	}
	if run == nil {
		return runtime.ErrResumeUnavailable
	}
	run.admission.RLock()
	defer run.admission.RUnlock()
	s.mu.Lock()
	available := s.runs[name] == run && run.started && !run.stopping && !s.closing
	s.mu.Unlock()
	if !available {
		return runtime.ErrResumeUnavailable
	}
	archiver, ok := run.core.(runtime.SessionArchiver)
	if !ok {
		return nil
	}
	return archiver.SetSessionArchived(ctx, r.Status.NativeID, r.Spec.Archived)
}
