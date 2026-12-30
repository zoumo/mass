package service

import (
	"context"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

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

func (s *Service) admitDeliveryLocked(l *lane, item events.StreamItem) delivery {
	nativeRoute := item.Route()
	item = mapSessionIdentity(item, l.session.Status.SessionID)
	e := item.Event
	if item.Control == nil && e.Replay == nil && l.source.SameRun(e.Source()) {
		s.captureContextUsageLocked(l, e)
		switch payload := e.Payload().(type) {
		case events.StateUpdate:
			if e.Validate() == nil && sessionRouteMatches(nativeRoute, l.session) {
				l.observeStateLocked(payload.State)
			}
		case events.InteractionRequested:
			// Nonblocking requests still need the attachment to accept answers.
			if l.pendingRequests == nil {
				l.pendingRequests = make(map[agent.InteractionRef]struct{})
			}
			l.pendingRequests[payload.Interaction] = struct{}{}
			stopIdleTimerLocked(l)
		case events.InteractionClosed:
			delete(l.pendingRequests, payload.Interaction)
		}
	}
	business := item.Control != nil || e.Type() != string(agent.EventSessionNativeEvent)
	if business {
		l.queue.adjustBusiness(1)
	}
	return delivery{item: item, business: business}
}

func (s *Service) scheduleIdleLocked(ctx context.Context, run *runBinding, l *lane) {
	if l == nil {
		return
	}
	if !s.idleCurrentLocked(run, l) {
		if l.idleTimer != nil {
			stopIdleTimerLocked(l)
		}
		return
	}
	if l.idleTimer != nil || s.sessionCloseAcceptedLocked(l.session.Status.SessionID) {
		return
	}
	l.idleVersion++
	version := l.idleVersion
	timerCtx := context.WithoutCancel(ctx)
	l.idleTimer = s.clock.AfterFunc(s.idleTimeout, func() {
		go s.expireIdle(timerCtx, run, l, version)
	})
}

func (s *Service) releaseLaneAdmissionLocked(ctx context.Context, run *runBinding, l *lane) {
	l.admission.RUnlock()
	s.scheduleIdleLocked(ctx, run, l)
}

func (s *Service) expireIdle(ctx context.Context, run *runBinding, l *lane, version uint64) {
	s.mu.Lock()
	if l.idleVersion != version {
		s.mu.Unlock()
		return
	}
	if !s.idleCurrentLocked(run, l) {
		stopIdleTimerLocked(l)
		s.mu.Unlock()
		return
	}
	source := l.source
	ref := resource.SessionRef{SessionID: l.session.Status.SessionID}
	s.mu.Unlock()

	// The optional SDK snapshot can see a child request before its notification
	// reaches the lane. Query outside Service.mu and fence later events by version.
	pending, _, pendingErr := l.binding.PendingInteractions()
	if pendingErr == nil && len(pending) == 0 {
		// Keep the timer's generation armed while close competes for ownership.
		// The guard runs under Service.mu at close admission and before claiming release.
		ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
		closeCtx, span := s.telemetry.start(ctx, "mass.session.idle_close")
		span.SetAttributes(providerAttribute(run.provider))
		_, err := s.closeSessionWithGuard(closeCtx, ref, func(current resource.Session, queued bool) bool {
			return !queued && current.Metadata.UID == l.session.Metadata.UID &&
				l.idleVersion == version && l.source.SameRun(source) && s.idleCurrentLocked(run, l)
		})
		finishOperation(span, err, "")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if l.idleVersion == version {
		stopIdleTimerLocked(l)
		s.scheduleIdleLocked(ctx, run, l)
	}
}

func (s *Service) idleCurrentLocked(run *runBinding, l *lane) bool {
	if s.idleTimeout <= 0 || s.closing || run == nil || l == nil {
		return false
	}
	id := l.session.Status.SessionID
	key := addressKey(runtime.Address{Namespace: l.session.Metadata.Namespace, SessionName: l.session.Metadata.Name})
	if s.runs[l.session.Spec.RuntimeRef] != run || run.lanes[id] != l || run.pending[key] != nil {
		return false
	}
	if l.parked || run.stopping || run.admissionError() != nil || !run.started ||
		l.closing || l.releasing || l.overloaded || l.err != nil ||
		l.inputInFlight || len(l.pendingRequests) > 0 || (l.load != nil && !l.load.complete.Load()) {
		return false
	}
	if !l.admission.TryLock() {
		return false
	}
	l.admission.Unlock()
	return sdkStatusIdle(l.binding.Status())
}

func sdkStatusIdle(status agent.SessionStatus) bool {
	return status.State == agent.StateIdle && len(status.Background) == 0
}
