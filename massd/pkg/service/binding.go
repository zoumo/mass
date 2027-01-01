package service

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type sessionBinding struct {
	runtime.Session
	sessionID  string
	readerDone chan struct{}
	releasing  atomic.Bool
	releaseMu  sync.Mutex
	released   bool
	releaseErr error
	process    agent.LocalProcess
	blocked    *retainedDelivery
	streamErr  error
}

func (s *Service) bindOpening(ctx context.Context, run *runBinding, op *opening) *sessionBinding {
	binding := &sessionBinding{Session: run.core.NewSession(op.address), sessionID: op.requested.Status.SessionID, readerDone: make(chan struct{})}
	s.mu.Lock()
	op.binding = binding
	s.mu.Unlock()
	go s.consume(context.WithoutCancel(ctx), run, binding, binding.Events())
	return binding
}

// Read the opening snapshot before releasing buffered notifications. A provider
// may never emit a state change for the initial foreground state.
func (binding *sessionBinding) openingState(source events.Source) events.SessionState {
	if source == (events.Source{}) {
		return events.Unknown
	}
	switch state := binding.Status().State; state {
	case events.Idle, events.Running, events.RequiresAction:
		return state
	}
	return events.Unknown
}

func (binding *sessionBinding) openedLane(session resource.Session, source events.Source) *lane {
	observed := confirmedOnlineState(session.Status.State)
	var lastWork events.SessionState
	if !observed {
		lastWork = workState(session.Status.LastWorkState)
	}
	return &lane{
		binding: binding, session: session, source: source,
		ledger: &dialogueState{}, route: session.Recovery.Route,
		observedState: session.Status.State, stateObserved: observed,
		lastWorkState: lastWork,
		queue:         newDeliveryQueue(laneRetentionCapacity), done: make(chan struct{}),
	}
}

func (binding *sessionBinding) exited(ctx context.Context) bool {
	binding.releaseMu.Lock()
	defer binding.releaseMu.Unlock()
	return binding.process != nil && runtime.ProcessExitedUnexpectedly(ctx, binding.process)
}

func (binding *sessionBinding) terminal(ctx context.Context) bool {
	probe, cancel := context.WithCancel(ctx)
	cancel()
	return !errors.Is(binding.Wait(probe), context.Canceled)
}

func (binding *sessionBinding) nativeCloseInitiated() bool {
	state, ok := binding.Session.(interface{ NativeCloseInitiated() bool })
	return ok && state.NativeCloseInitiated()
}

func (binding *sessionBinding) release(ctx context.Context, load bool) error {
	binding.releaseMu.Lock()
	defer binding.releaseMu.Unlock()
	if !binding.released {
		binding.releasing.Store(true)
		if owner, ok := binding.Session.(agent.LocalProcessOwner); ok && binding.process == nil {
			if process, valid := owner.LocalProcess(); valid {
				binding.process = process
			}
		}
		var err error
		if load {
			err = binding.CancelHistoryLoad(ctx)
		} else {
			err = binding.Close(ctx)
		}
		if err != nil && !errors.Is(err, runtime.ErrResourcesReleased) {
			if !errors.Is(err, runtime.ErrNativeCloseInitiated) && !binding.nativeCloseInitiated() {
				binding.releasing.Store(false)
			}
			return err
		}
		binding.released = true
		binding.releaseErr = err
	}
	if binding.process != nil {
		if releaseErr := binding.process.WaitRelease(ctx); releaseErr != nil {
			return releaseErr
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-binding.readerDone:
		if binding.streamErr != nil {
			return binding.streamErr
		}
		return binding.releaseErr
	}
}

func (s *Service) streamEnded(ctx context.Context, run *runBinding, binding *sessionBinding, cause error) {
	if errors.Is(cause, io.EOF) && binding.releasing.Load() {
		return
	}
	s.telemetry.recordEventFailure(ctx, "session_stream")
	if errors.Is(cause, io.EOF) {
		cause = unknownOutcome("session_stream_unexpected_eof", "Session event stream ended unexpectedly")
	} else if _, observation := errors.AsType[*runtime.ObservationError](cause); !observation {
		binding.streamErr = cause
	}
	s.mu.Lock()
	for _, op := range run.pending {
		if op.binding == binding {
			op.err = errors.Join(op.err, cause)
			if op.restoring && (op.buffering || run.lanes[binding.sessionID] == nil) {
				op.streamInterrupted = true
				s.mu.Unlock()
				return
			}
		}
	}
	if lane := run.laneForBinding(binding); lane != nil {
		lane.err = errors.Join(lane.err, cause)
		s.invalidateIdleLocked(lane)
		flushUsage := s.detachUsageLocked(lane)
		retained := s.queueObservationGapLocked(run, lane)
		native := runtime.SessionInfo{SessionID: lane.session.Status.SessionID, Source: lane.source}
		s.mu.Unlock()
		if retained != nil {
			<-retained.routed
		}
		flushUsage()
		s.failLoad(ctx, run, lane, "failed", cause)
		go s.observationLost(run, lane, native)
		return
	}
	s.mu.Unlock()
}

func (s *Service) queueObservationGapLocked(run *runBinding, l *lane) *retainedDelivery {
	if s.runs[run.runtimeName] != run || run.drained || l.load != nil && !l.load.complete.Load() {
		return nil
	}
	gap, err := coverageGap(l, "observation_interrupted")
	if err != nil {
		return nil
	}
	entry := delivery{item: events.StreamItem{Event: gap}}
	if l.offerClosing(entry) {
		return nil
	}
	retained := l.binding.pauseLocked(entry, l, nil)
	retained.terminal = true
	retained.backpressure = true
	return retained
}

func (run *runBinding) retained() *retainedDelivery {
	for _, lane := range run.lanes {
		if lane.binding != nil && lane.binding.blocked != nil {
			return lane.binding.blocked
		}
	}
	for binding := range run.retired {
		if binding.blocked != nil {
			return binding.blocked
		}
	}
	for _, op := range run.pending {
		if op.binding != nil && op.binding.blocked != nil {
			return op.binding.blocked
		}
	}
	return nil
}

func (run *runBinding) laneForBinding(binding *sessionBinding) *lane {
	if lane := run.lanes[binding.sessionID]; lane != nil && lane.binding == binding {
		return lane
	}
	return run.retired[binding]
}

func (binding *sessionBinding) pauseLocked(entry delivery, owner *lane, op *opening) *retainedDelivery {
	binding.blocked = &retainedDelivery{entry: entry, owner: owner, opening: op, routed: make(chan struct{}), binding: binding}
	if op != nil && op.cancelClose != nil {
		op.cancelClose()
	}
	return binding.blocked
}

func (retained *retainedDelivery) resumeLocked() {
	retained.binding.blocked = nil
	close(retained.routed)
}

func (s *Service) watchSession(ctx context.Context, run *runBinding, l *lane, id string, source events.Source) {
	binding := l.binding
	go func() {
		_ = binding.Wait(ctx)
		s.mu.Lock()
		parked := l.parked
		s.mu.Unlock()
		if ctx.Err() == nil && (parked || !binding.releasing.Load()) {
			s.releaseExitedSession(ctx, run, l, id, source)
		}
	}()
}
