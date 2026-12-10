package service

import (
	"slices"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// Subscription observes future events only; cancellation has no Agent side effect.
type Subscription = events.Subscription

type pendingInteractionDriver interface {
	PendingInteractions(string, events.Source) ([]events.SessionEvent, bool, error)
}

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

func (sub *ChatSubscription) TakeInitial() []events.SessionEvent {
	initial := sub.initial
	sub.initial = nil
	return initial
}

func (sub *ChatSubscription) Deliver(event events.SessionEvent) (bool, error) {
	request, isRequest := event.Payload().(events.InteractionRequested)
	if !isRequest {
		return true, nil
	}
	if event.SessionID != sub.session.Status.SessionID ||
		event.Namespace != sub.session.Metadata.Namespace || event.SessionName != sub.session.Metadata.Name {
		return false, runtime.FailedPrecondition("chat event Session identity changed")
	}
	source := event.Source()
	if !source.SameRun(source) {
		return false, nil
	}
	id := string(request.Interaction)
	if sub.source.SameRun(source) {
		if _, ok := sub.delivered[id]; ok {
			return false, nil
		}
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
	active := sub.activeLaneLocked()
	if active == nil || (expected.SameRun(expected) && !expected.SameRun(active.source)) {
		service.mu.Unlock()
		return nil, false, false, nil
	}
	source := active.source
	id := sub.session.Status.SessionID
	driver, supported := service.runs[sub.session.Spec.RuntimeRef].driver.(pendingInteractionDriver)
	service.mu.Unlock()
	if !supported {
		return nil, true, false, nil
	}
	pending, supported, err := driver.PendingInteractions(id, source)
	service.mu.Lock()
	current := sub.activeLaneLocked() == active && active.source.SameRun(source)
	service.mu.Unlock()
	if !current {
		return nil, false, supported, nil
	}
	return pending, true, supported, err
}

func (sub *ChatSubscription) activeLaneLocked() *lane {
	service := sub.service
	run := service.runs[sub.session.Spec.RuntimeRef]
	if run == nil || run.stopping || run.processExited {
		return nil
	}
	id := sub.session.Status.SessionID
	active := run.lanes[id]
	if active == nil || active.closing || active.releasing || active.processExited || active.nativeClosed ||
		active.err != nil || active.load != nil || service.sessionCloseAcceptedLocked(id) ||
		!sameSessionIdentity(sub.session.Metadata, active.session) {
		return nil
	}
	return active
}
