package service

import (
	"errors"
	"slices"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// Subscription observes future events only; cancellation has no Agent side effect.
type Subscription = events.Subscription

// ChatSubscription filters interaction requests against the current Session run.
// A single consumer goroutine calls TakeInitial and Deliver.
type ChatSubscription struct {
	*Subscription
	service   *Service
	session   resource.Session
	initial   []events.SessionEvent
	delivered map[string]struct{}
	source    events.Source
}

func (s *Service) SubscribeChatEvents(ref resource.SessionRef) (*ChatSubscription, error) {
	if ref.SessionID == "" || ref.Namespace != "" || ref.Name != "" {
		return nil, runtime.InvalidArgument("chat subscription requires a Session ID")
	}
	session, live, err := s.subscribeEvents(ref, true)
	if err != nil {
		return nil, err
	}
	sub := &ChatSubscription{Subscription: live, service: s, session: session}
	candidates, _, _, err := sub.pending(events.Source{})
	if err == nil {
		err = live.Err()
	}
	if err != nil {
		_ = live.Close()
		return nil, err
	}
	sub.initial = candidates
	return sub, nil
}

// TakeInitial drains the candidates found at subscription time. Pass each to
// Deliver before sending it, just like events from the live queue.
func (sub *ChatSubscription) TakeInitial() []events.SessionEvent {
	initial := sub.initial
	sub.initial = nil
	return initial
}

// Deliver decides whether to forward an event. An error ends the subscription.
func (sub *ChatSubscription) Deliver(event events.SessionEvent) (bool, error) {
	if event.SessionID != sub.session.Status.SessionID ||
		event.Namespace != sub.session.Metadata.Namespace || event.SessionName != sub.session.Metadata.Name {
		return false, runtime.FailedPrecondition("chat event Session identity changed")
	}
	request, isRequest := event.Payload().(events.InteractionRequested)
	source := event.Source()
	id := string(request.Interaction)
	_, seen := sub.delivered[id]
	duplicate := sub.source.SameRun(source) && seen
	if !isRequest || !source.SameRun(source) || duplicate {
		sub.service.mu.Lock()
		_, err := sub.activeLaneLocked()
		sub.service.mu.Unlock()
		return !isRequest && err == nil, err
	}
	pending, current, supported, err := sub.pending(source)
	if err != nil || !current {
		return false, err
	}
	if supported && !slices.ContainsFunc(pending, func(candidate events.SessionEvent) bool {
		other, ok := candidate.Payload().(events.InteractionRequested)
		return ok && other.Interaction == request.Interaction && source.SameRun(candidate.Source()) &&
			candidate.SessionID == event.SessionID && candidate.Namespace == event.Namespace && candidate.SessionName == event.SessionName
	}) {
		return false, nil
	}
	if !sub.source.SameRun(source) {
		sub.source = source
		sub.delivered = make(map[string]struct{})
	}
	sub.delivered[id] = struct{}{}
	return true, nil
}

func (sub *ChatSubscription) pending(expected events.Source) ([]events.SessionEvent, bool, bool, error) {
	service := sub.service
	service.mu.Lock()
	active, err := sub.activeLaneLocked()
	if err != nil || active == nil || (expected.SameRun(expected) && !expected.SameRun(active.source)) {
		service.mu.Unlock()
		return nil, false, false, err
	}
	source := active.source
	route := active.route
	binding := active.binding
	service.mu.Unlock()
	pending, supported, err := binding.PendingInteractions()
	service.mu.Lock()
	current, identityErr := sub.activeLaneLocked()
	sameRun := current == active && active.route == route && active.source.SameRun(source)
	session := active.session
	service.mu.Unlock()
	if identityErr != nil {
		return nil, false, supported, identityErr
	}
	if !sameRun || pendingInteractionRunGone(err) {
		return nil, false, supported, nil
	}
	if err != nil {
		return nil, false, supported, err
	}
	mapped := make([]events.SessionEvent, len(pending))
	for index, event := range pending {
		item := events.StreamItem{Event: event}
		if !sessionRouteMatches(item.Route(), session) || !source.SameRun(event.Source()) {
			return nil, false, supported, nil
		}
		mapped[index] = mapSessionIdentity(item, session.Status.SessionID).Event
	}
	return mapped, true, supported, nil
}

func pendingInteractionRunGone(err error) bool {
	if errors.Is(err, runtime.ErrSessionUnavailable) {
		return true
	}
	native, ok := errors.AsType[*runtime.OperationError](err)
	return ok && native.Code == "conflict" && native.Reason == agent.ErrorReasonSessionClosed
}

func (sub *ChatSubscription) activeLaneLocked() (*lane, error) {
	service := sub.service
	id := sub.session.Status.SessionID
	broadcast := service.broadcasts[id]
	if broadcast == nil {
		return nil, nil
	}
	run := service.runs[broadcast.runtimeName]
	if run == nil {
		return nil, nil
	}
	active := run.lanes[id]
	if active != nil && (active.session.Status.SessionID != id || !sameSessionIdentity(sub.session.Metadata, active.session)) {
		return nil, runtime.FailedPrecondition("chat event Session identity changed")
	}
	// A failed lane is offline for this subscription, not a query failure.
	failed := active != nil && active.err != nil
	if active == nil || active.parked || run.stopping || run.processExited ||
		active.closing || active.releasing || active.processExited || active.nativeClosed || failed ||
		(active.load != nil && !active.load.complete.Load()) ||
		service.sessionCloseAcceptedLocked(id) {
		return nil, nil
	}
	return active, nil
}
