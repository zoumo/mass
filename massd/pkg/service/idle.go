package service

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const DefaultSessionIdleTimeout = 10 * time.Minute

// Timer and Clock keep idle scheduling deterministic in tests.
type Timer interface {
	Stop() bool
}

type Clock interface {
	AfterFunc(time.Duration, func()) Timer
}

type systemClock struct{}

func (systemClock) AfterFunc(delay time.Duration, callback func()) Timer {
	return time.AfterFunc(delay, callback)
}

type Options struct {
	// ObserverCapacity bounds sessions with registered external handlers or subscriptions.
	// A nonpositive value selects the default service budget.
	ObserverCapacity   int
	InteractionPolicy  InteractionPolicy
	SessionIdleTimeout time.Duration
	Clock              Clock
	TracerProvider     trace.TracerProvider
	MeterProvider      metric.MeterProvider
}

type promptIdleFence struct {
	dispatchFloor uint64 // all idle observations must be newer than the dispatch boundary
	work          string // adapter-proven association for the latest accepted Prompt
	unresolved    bool   // only explicit lifecycle operations can release an unknown native Prompt
}

func (s *Service) invalidateIdleLocked(l *lane) {
	if l == nil {
		return
	}
	stopIdleTimerLocked(l)
}

func stopIdleTimerLocked(l *lane) {
	l.idleVersion++
	if l.idleTimer != nil {
		l.idleTimer.Stop()
		l.idleTimer = nil
	}
}

// A queued state or pending-work change can supersede the lane's idle facts
// before the delivery owner reaches it. Standalone native observations do not
// reset the idle deadline.
func (s *Service) admitDeliveryLocked(l *lane, item events.StreamItem) delivery {
	entry := delivery{item: item}
	e := item.Event
	if e.Type() == string(agent.EventSessionNativeEvent) {
		return entry
	}
	s.invalidateIdleLocked(l)
	if item.Control != nil || e.Replay != nil || !l.source.SameRun(e.Source()) {
		return entry
	}
	s.captureContextUsageLocked(l, e)
	switch payload := e.Payload().(type) {
	case events.StateUpdate, events.ToolChunk, events.ToolCall, events.ToolResult, events.InteractionClosed:
	case events.InteractionRequested:
		if !payload.Blocking {
			return entry
		}
	default:
		return entry
	}
	entry.idleChangeVersion = l.idleVersion
	l.idleChangeReceived = entry.idleChangeVersion
	return entry
}

func (s *Service) scheduleIdleLocked(ctx context.Context, run *runBinding, l *lane) {
	if l == nil {
		return
	}
	stopIdleTimerLocked(l)
	if !s.idleCurrentLocked(run, l, l.idleVersion) {
		l.idleAfterAdmission = false
		return
	}
	if !l.admission.TryLock() {
		l.idleAfterAdmission = true
		return
	}
	l.admission.Unlock()
	l.idleAfterAdmission = false

	version := l.idleVersion
	timerCtx := context.WithoutCancel(ctx)
	l.idleTimer = s.clock.AfterFunc(s.idleTimeout, func() {
		go s.expireIdle(timerCtx, run, l, version)
	})
}

// An eligible rearm follows the lane until every admitted operation has
// settled. Keep native state observations authoritative at each attempt.
func (s *Service) releaseLaneAdmissionLocked(ctx context.Context, run *runBinding, l *lane, rearmIdle bool) {
	l.admission.RUnlock()
	// Let input settle before processing any pending rearm. A Prompt
	// that may have applied requires an observation from its dispatch.
	if !l.inputInFlight && (rearmIdle || l.idleAfterAdmission) {
		l.idleAfterAdmission = true
		s.scheduleIdleLocked(ctx, run, l)
	}
}

func (s *Service) expireIdle(ctx context.Context, run *runBinding, l *lane, version uint64) {
	s.mu.Lock()
	if !s.idleCurrentLocked(run, l, version) {
		s.mu.Unlock()
		return
	}
	l.idleTimer = nil
	s.mu.Unlock()

	ref := resource.SessionRef{SessionID: l.session.Status.SessionID}
	// A rejected guard means newer activity won the race. Close failures are
	// recorded as closing by the shared close path and are never retried here.
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	ctx, span := s.telemetry.start(ctx, "mass.session.idle_close")
	span.SetAttributes(providerAttribute(run.provider))
	_, err := s.closeSessionWithGuard(ctx, ref, func(current resource.Session, queued bool) bool {
		return !queued && current.Status.State == events.Idle && s.idleCurrentLocked(run, l, version)
	})
	finishOperation(span, err, "")
}

func (s *Service) idleCurrentLocked(run *runBinding, l *lane, version uint64) bool {
	if s.idleTimeout <= 0 || s.closing || run == nil || l == nil {
		return false
	}
	id := l.session.Status.SessionID
	key := addressKey(runtime.Address{Namespace: l.session.Metadata.Namespace, SessionName: l.session.Metadata.Name})
	if s.runs[l.session.Spec.RuntimeRef] != run || run.lanes[id] != l || run.pending[key] != nil {
		return false
	}
	if run.stopping || run.admissionError() != nil || !run.started || l.idleVersion != version {
		return false
	}
	if l.closing || l.releasing || l.overloaded || !l.stateObserved || l.observedState != events.Idle {
		return false
	}
	if l.idlePrompt.unresolved || l.idleObservationVersion < l.idlePrompt.dispatchFloor {
		return false
	}
	if work := l.idlePrompt.work; work != "" &&
		(l.idleSettledWork != work || l.idleSettledVersion < l.idlePrompt.dispatchFloor) {
		return false
	}
	if l.idleChangeApplied < l.idleChangeReceived {
		return false
	}
	if len(l.activeTools) != 0 || len(l.interactions) != 0 {
		return false
	}
	if op := s.sessionOps[id]; op != nil && op.closing {
		return false
	}
	return true
}
