package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type historyLoad struct {
	ctx               context.Context
	span              trace.Span
	started           time.Time
	mu                sync.Mutex
	id                string
	status            resource.HistoryLoadStatus
	complete          atomic.Bool
	source            events.Source // guarded by Service.mu; only the first legal marker binds the run
	nativeTerminal    bool          // guarded by historyLoad.mu
	cleanupStarted    bool
	cancel            context.CancelFunc
	done              chan struct{}
	cleanupDone       chan struct{}
	cleanupErr        error
	cleanupStatusErr  error
	capabilities      agent.Capabilities
	effectiveTools    agent.EffectiveTools
	completionSettled chan struct{}
}

func (s *Service) LoadSession(ctx context.Context, input resource.SessionLoad) (resource.SessionLoadAccepted, error) {
	if err := ctx.Err(); err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	m := input.Metadata
	if err := validateMetadata(m, true); err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	if uuidSessionName.MatchString(m.Name) || m.UID != "" || m.Generation != 0 || m.ResourceVersion != "" || !m.CreatedAt.IsZero() || !validName(input.RuntimeRef) || !filepath.IsAbs(input.Cwd) {
		return resource.SessionLoadAccepted{}, runtime.InvalidArgument("invalid load metadata, runtime or absolute cwd")
	}
	if title, present := m.Annotations[resource.SessionTitleAnnotation]; present {
		if err := resource.ValidateSessionTitle(title); err != nil {
			return resource.SessionLoadAccepted{}, err
		}
	}
	if err := resource.ValidateSessionID(input.SessionID); err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	if err := validateSessionConfig(runtime.SessionSpec{Cwd: input.Cwd, Config: input.Config, Tools: input.Tools, MCPServers: input.MCPServers}); err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	s.mu.Lock()
	run := s.runs[input.RuntimeRef]
	s.mu.Unlock()
	if run == nil {
		return resource.SessionLoadAccepted{}, runtime.FailedPrecondition("runtime not started")
	}
	run.admission.RLock()
	defer run.admission.RUnlock()
	spec, err := s.resolveSessionSpec(run, runtime.SessionSpec{
		Config:     input.Config,
		Cwd:        input.Cwd,
		Tools:      input.Tools,
		MCPServers: input.MCPServers,
	}, false)
	if err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	// MetaStore atomically reserves both the name and global ID before production.
	// No native resources exist yet, so an uncertain write is never reissued.
	s.mu.Lock()
	address := runtime.Address{Namespace: m.Namespace, SessionName: m.Name}
	key := addressKey(address)
	if s.closing || run.stopping || run.admissionError() != nil || !run.started || run.pending[key] != nil || len(run.lanes)+len(run.pending) >= queueCapacity {
		s.mu.Unlock()
		return resource.SessionLoadAccepted{}, runtime.FailedPrecondition("runtime unavailable")
	}
	// Reserve bounded acceptance capacity while durable metadata is in flight.
	reservation := &opening{address: address, done: make(chan struct{})}
	run.pending[key] = reservation
	s.mu.Unlock()
	defer close(reservation.done)
	defer func() {
		s.mu.Lock()
		if run.pending[key] == reservation {
			delete(run.pending, key)
		}
		s.mu.Unlock()
	}()
	if err := s.flushHistory(input.SessionID); err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	_, end, err := s.history.CommittedBounds(input.SessionID, "")
	if err != nil {
		return resource.SessionLoadAccepted{}, err
	}
	if end != 0 {
		return resource.SessionLoadAccepted{}, store.ErrConflict
	}
	load := &historyLoad{
		id:                uuid.NewString(),
		done:              make(chan struct{}),
		cleanupDone:       make(chan struct{}),
		completionSettled: make(chan struct{}),
	}
	load.status = resource.HistoryLoadStatus{LoadID: load.id, Phase: "accepted"}
	initial := load.status
	r := resource.Session{Metadata: m, Spec: resource.SessionSpec{RuntimeRef: input.RuntimeRef, SessionSpec: runtime.SessionSpec{Config: input.Config, Cwd: input.Cwd, Tools: input.Tools, MCPServers: input.MCPServers}}, Status: resource.SessionStatus{SessionID: input.SessionID, State: "opening", RuntimeGeneration: run.generation, HistoryLoad: &initial}}
	r, err = s.meta.CreateSession(r)
	if err != nil {
		// A lost write acknowledgement is not permission to repeat acceptance.
		// Adopt only the exact durable reservation created by this operation.
		saved, readErr := s.meta.GetSession(resource.SessionRef{SessionID: input.SessionID})
		if readErr != nil || saved.Status.HistoryLoad == nil || saved.Status.HistoryLoad.LoadID != load.id || saved.Metadata.Namespace != m.Namespace || saved.Metadata.Name != m.Name || saved.Spec.RuntimeRef != input.RuntimeRef || saved.Spec.Cwd != input.Cwd || !sameSessionOverrides(saved.Spec.SessionSpec, r.Spec.SessionSpec) {
			return resource.SessionLoadAccepted{}, err
		}
		r = saved
	}
	load.started = time.Now()
	loadCtx, span := s.telemetry.start(context.WithoutCancel(ctx), "mass.session.load")
	load.ctx, load.span = loadCtx, span
	load.span.SetAttributes(providerAttribute(run.provider))
	owner, cancel := context.WithCancel(loadCtx)
	load.cancel = cancel
	l := &lane{session: r, load: load, queue: make(chan delivery, laneRetentionCapacity), done: make(chan struct{})}
	s.mu.Lock()
	run.lanes[input.SessionID] = l
	delete(run.pending, key)
	s.mu.Unlock()
	go s.process(context.WithoutCancel(ctx), run, l)
	go func() {
		defer close(load.done)
		err := run.driver.LoadSession(owner, input.SessionID, address, spec, load.id)
		if err != nil {
			s.failLoad(ctx, run, l, "failed", err)
		}
	}()
	return resource.SessionLoadAccepted{Session: r, LoadID: load.id}, nil
}

// All load status transitions serialize with cancellation, including the durable
// completion write. Caller cancellation never revokes a background owner.
func (s *Service) writeLoad(l *lane) error {
	status := l.load.status
	_, err := s.sessionStatus(resource.SessionRef{SessionID: l.session.Status.SessionID}, func(r *resource.Session) {
		r.Status.HistoryLoad = &status
		if r.Status.State == "closing" || r.Status.State == "offline" {
			return
		}
		if status.Phase == "completed" {
			r.Status.State = events.Unknown
			r.Status.AppliedGeneration = r.Metadata.Generation
			r.Status.RuntimeGeneration = l.session.Status.RuntimeGeneration
			r.Status.Capabilities = new(l.load.capabilities.Clone())
			r.Status.EffectiveTools = new(l.load.effectiveTools)
		} else {
			r.Status.State = "opening"
		}
	})
	return err
}

func loadError(err error) *runtime.OperationError {
	if public, ok := errors.AsType[*runtime.OperationError](err); ok {
		v := *public
		return &v
	}
	return &runtime.OperationError{Code: "unavailable", Reason: "history_load_failed", Message: "History load did not settle; original ownership is retained"}
}

func (s *Service) failLoad(ctx context.Context, run *runBinding, l *lane, phase string, cause error) {
	h := l.load
	if h == nil {
		return
	}
	s.mu.Lock()
	loadOwnsBinding := h.source == l.source
	s.mu.Unlock()
	if !loadOwnsBinding {
		return
	}
	h.mu.Lock()
	if h.complete.Load() {
		h.mu.Unlock()
		return
	}
	if h.status.Error == nil {
		h.status.Phase = phase
		h.status.Error = loadError(cause)
	}
	_ = s.writeLoad(l)
	launch := !h.cleanupStarted
	h.cleanupStarted = true
	h.cancel()
	h.mu.Unlock()
	if launch {
		go func() {
			cleanupCtx := context.WithoutCancel(ctx)
			// The producer must finish registration before cancellation targets it.
			// This also covers cancellation immediately after durable acceptance.
			<-h.done
			err := s.cancelBoundHistoryLoad(cleanupCtx, run, l)
			var deliveryErr error
			if err == nil {
				deliveryErr = s.drainLane(cleanupCtx, l)
			}
			h.mu.Lock()
			s.mu.Lock()
			settled := l.commitErr == nil
			s.mu.Unlock()
			cleanupCompleted := err == nil && settled && deliveryErr == nil
			if cleanupCompleted {
				h.status.CleanupCompleted = true
			}
			h.cleanupErr = err
			h.cleanupStatusErr = s.writeLoad(l)
			outcome := h.status.Phase
			if errors.Join(err, deliveryErr, h.cleanupStatusErr) != nil || !settled {
				outcome = "outcome_unknown"
			}
			s.telemetry.finishLoad(h, run.provider, h.status.Error, outcome)
			h.mu.Unlock()
			close(h.cleanupDone)

			if cleanupCompleted {
				s.mu.Lock()
				exited, source := l.processExited, h.source
				s.mu.Unlock()
				if exited {
					// Cleanup may have removed the native binding before the
					// watcher could find it. Reuse the guarded exit close.
					s.releaseExitedSession(cleanupCtx, run, l, l.session.Status.SessionID, source)
				}
			}
		}()
	}
}

func (s *Service) cancelBoundHistoryLoad(ctx context.Context, run *runBinding, l *lane) error {
	id, h := l.session.Status.SessionID, l.load
	if driver, ok := run.driver.(runtime.HistoryLoadProcessLifecycle); ok {
		exited, err := driver.CancelHistoryLoadWithExit(ctx, id, h.id)
		if exited {
			s.recordLoadExit(run, l)
		}
		return err
	}
	if observer, ok := run.driver.(runtime.SessionProcessLifecycle); ok {
		s.mu.Lock()
		source := h.source
		s.mu.Unlock()
		if source.SameRun(source) && sessionExitKnown(ctx, observer, runtime.DriverSession{SessionID: id, Source: source}) {
			s.recordLoadExit(run, l)
		}
	}
	return run.driver.CancelHistoryLoad(ctx, id, h.id)
}

func (s *Service) recordLoadExit(run *runBinding, l *lane) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run.lanes[l.session.Status.SessionID] == l && l.source == l.load.source {
		l.processExited = true
	}
}

func (s *Service) CancelHistoryLoad(ctx context.Context, ref resource.SessionRef, id string) (resource.HistoryLoadStatus, error) {
	if err := ctx.Err(); err != nil {
		return resource.HistoryLoadStatus{}, err
	}
	r, err := s.GetSession(ref)
	if err != nil {
		return resource.HistoryLoadStatus{}, err
	}
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	var l *lane
	if run != nil {
		l = run.lanes[r.Status.SessionID]
	}
	current := l != nil && l.load != nil && l.load.source == l.source
	s.mu.Unlock()
	if id == "" || !current || l.load.id != id {
		return resource.HistoryLoadStatus{}, runtime.FailedPrecondition("original load unavailable")
	}
	h := l.load
	h.mu.Lock()
	if h.complete.Load() {
		h.mu.Unlock()
		return resource.HistoryLoadStatus{}, runtime.FailedPrecondition("history load already completed")
	}
	// Reserve cancellation while holding the same lock as durable completion.
	// A concurrent completion cannot win between the check and the transition.
	if h.status.Error == nil {
		h.status.Phase = "canceled"
		h.status.Error = &runtime.OperationError{Code: "failed_precondition", Reason: "history_load_canceled", Message: "History load canceled by its owner"}
	}
	h.mu.Unlock()
	s.failLoad(ctx, run, l, "canceled", &runtime.OperationError{Code: "failed_precondition", Reason: "history_load_canceled", Message: "History load canceled by its owner"})
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status, nil
}

func (s *Service) loadMarker(ctx context.Context, run *runBinding, l *lane, p events.LoadControl) {
	h := l.load
	if h == nil {
		return
	}
	h.mu.Lock()
	completed := false
	var observation runtime.SessionObservation
	err := p.Validate()
	if err == nil && (p.LoadID != h.id || h.nativeTerminal) {
		err = runtime.FailedPrecondition("history marker order or load identity mismatch")
	}
	if err == nil {
		switch p.Phase {
		case "started":
			if h.status.NativeResumed {
				err = runtime.FailedPrecondition("duplicate history start")
				break
			}
			h.status.NativeVerified = true
			h.status.NativeResumed = true
			h.capabilities = p.ResumedSession.Capabilities
			h.effectiveTools = p.ResumedSession.EffectiveTools
			if h.status.Error == nil && !h.status.NativeCompleted {
				h.status.Phase = "replaying"
			}
		case "native_completed":
			if !h.status.NativeResumed {
				err = runtime.FailedPrecondition("history completion before start")
				break
			}
			h.nativeTerminal = true
			h.status.NativeCompleted = true
			if h.status.Error == nil {
				s.mu.Lock()
				healthy := run.admissionError() == nil && l.err == nil && !l.closing && !l.releasing && !run.stopping
				s.mu.Unlock()
				if !healthy {
					err = runtime.FailedPrecondition("recovered binding unhealthy")
					break
				}
				if err = s.flushHistory(p.SessionID); err != nil {
					break
				}
				observation, err = loadSessionObservation(run.driver, p.SessionID)
				if err != nil {
					break
				}
				h.status.Phase = "completed"
				h.status.DeliveryCompleted = true
			}
		case "failed", "canceled":
			h.nativeTerminal = true
			if h.status.Error == nil {
				h.status.Phase = p.Phase
				h.status.Error = &runtime.OperationError{Code: "unavailable", Reason: "native_history_failed", Message: "Native history read did not complete"}
			}
		}
		if err == nil {
			err = s.writeLoad(l)
			if h.status.Phase == "completed" {
				if err == nil {
					h.complete.Store(true)
					completed = true
				} else {
					h.status.DeliveryCompleted = false
				}
				close(h.completionSettled)
				if err == nil {
					s.telemetry.finishLoad(h, run.provider, nil, "completed")
				}
			}
		}
	}
	failed := h.status.Error != nil
	h.mu.Unlock()
	if completed {
		s.watchObservation(ctx, run, l, runtime.DriverSession{SessionID: p.SessionID, Source: p.Source, Observation: observation})
	}
	if err != nil {
		s.failLoad(ctx, run, l, "failed", err)
	} else if failed {
		s.failLoad(ctx, run, l, "failed", errors.New("native history failed"))
	}
}

func loadSessionObservation(driver runtime.Driver, id string) (runtime.SessionObservation, error) {
	observer, ok := driver.(interface {
		SessionObservation(string) runtime.SessionObservation
	})
	if !ok {
		return nil, nil
	}
	observation := observer.SessionObservation(id)
	if observation == nil {
		return nil, runtime.FailedPrecondition("recovered session observation unavailable")
	}
	if err := observation.Err(); err != nil {
		return nil, err
	}
	select {
	case <-observation.Done():
		return nil, runtime.FailedPrecondition("recovered session observation ended")
	default:
		return observation, nil
	}
}

func (s *Service) validateLoadEvent(l *lane, e events.SessionEvent) error {
	if e.Replay == nil {
		return nil
	}
	h := l.load
	if h == nil {
		return runtime.FailedPrecondition("replay without original load")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.Replay.LoadID != h.id || e.Source().Work() != "" || h.nativeTerminal {
		return runtime.FailedPrecondition("replay identity or terminal order mismatch")
	}
	if !e.Persistent() || !h.status.NativeResumed || e.Replay.NativeRecordID == "" {
		return runtime.FailedPrecondition("history content lacks verified record identity")
	}
	return nil
}
