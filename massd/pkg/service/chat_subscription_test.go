package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type chatTestDriver struct {
	*pendingCloseDriver
	mu    sync.Mutex
	query func(string, events.Source) ([]events.SessionEvent, bool, error)
}

func (*chatTestDriver) OpenSession(_ context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	return runtime.DriverSession{SessionID: address.Namespace + "/" + address.SessionName, Source: events.NewSource()}, nil
}

func (*chatTestDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	return runtime.DriverSession{SessionID: id, Source: events.NewSource()}, nil
}

func (*chatTestDriver) ValidateInitialInput(runtime.Input) error { return nil }

func (*chatTestDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (*chatTestDriver) ResumeSessionWithInput(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec, _ runtime.Input) (runtime.DriverSession, error) {
	return runtime.DriverSession{
		SessionID: id, Source: events.NewSource(),
		InitialInputReceipt: &runtime.InputReceipt{Result: agent.InputAppliedNewWork, Submission: "resume", Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}},
	}, nil
}

func (d *chatTestDriver) PendingInteractions(id string, source events.Source) ([]events.SessionEvent, bool, error) {
	d.mu.Lock()
	query := d.query
	d.mu.Unlock()
	return query(id, source)
}

func (d *chatTestDriver) setQuery(query func(string, events.Source) ([]events.SessionEvent, bool, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.query = query
}

func TestChatSubscriptionFencesPendingInteractions(t *testing.T) {
	driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: events.NewEventPipe(8)}}
	svc, ctx := newProcessService(t, driver, nil)
	create := func(namespace string) resource.SessionRef {
		created, err := svc.CreateSession(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: namespace, Name: "same-name"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		})
		require.NoError(t, err)
		return resource.SessionRef{SessionID: created.Status.SessionID}
	}
	ref := create("one")
	otherRef := create("two")
	source := func() events.Source {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.runs["agent"].lanes[ref.SessionID].source
	}
	originalSource := source()
	request := func(ref agent.InteractionRef, source events.Source) events.SessionEvent {
		t.Helper()
		event, err := events.NewEvent(events.EventBase{
			Namespace: "one", SessionName: "same-name", SessionID: "one/same-name",
			EventID: uuid.NewString(), Time: time.Now().UTC(), ItemID: "request-item",
		}, events.InteractionRequested{Interaction: ref, Request: agent.InteractionRequest{
			Kind: agent.InteractionPermission, Options: []agent.PermissionOption{{OptionID: "allow", Name: "Allow", Kind: agent.PermissionAllow, Scope: agent.PermissionScopeOnce}},
		}}, source)
		require.NoError(t, err)
		return event
	}
	stale := request("settled-before-query", originalSource)
	duplicate := request("pending-at-query", originalSource)
	fresh := request("created-after-query", originalSource)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	ordinary, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer ordinary.Close()
	driver.setQuery(func(id string, current events.Source) ([]events.SessionEvent, bool, error) {
		if id != ref.SessionID || !current.SameRun(originalSource) {
			return nil, true, nil
		}
		require.NoError(t, broadcast.Publish(stale))
		require.NoError(t, broadcast.Publish(duplicate))
		return []events.SessionEvent{duplicate}, true, nil
	})
	sub, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	other, err := svc.SubscribeChatEvents(otherRef)
	require.NoError(t, err)
	defer other.Close()
	require.Empty(t, other.TakeInitial())
	require.Equal(t, []events.SessionEvent{duplicate}, sub.TakeInitial())
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		return []events.SessionEvent{duplicate, fresh}, true, nil
	})
	require.NoError(t, broadcast.Publish(fresh))
	deliver := func(sub *ChatSubscription, event events.SessionEvent, expected bool) {
		t.Helper()
		actual, err := sub.Deliver(event)
		require.NoError(t, err)
		require.Equal(t, expected, actual, event.EventID)
	}
	deliver(sub, duplicate, true)
	read := func(sub *Subscription, want events.SessionEvent) events.SessionEvent {
		t.Helper()
		select {
		case event := <-sub.Events():
			require.Equal(t, want.EventID, event.EventID)
			return event
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return events.SessionEvent{}
		}
	}
	for _, event := range []events.SessionEvent{stale, duplicate, fresh} {
		deliver(sub, read(sub.Subscription, event), event.EventID == fresh.EventID)
		require.False(t, read(ordinary, event).Source().SameRun(originalSource))
	}

	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		close(entered)
		<-release
		return []events.SessionEvent{duplicate}, true, nil
	})
	type result struct {
		sub *ChatSubscription
		err error
	}
	queried := make(chan result, 1)
	go func() {
		replacementSub, queryErr := svc.SubscribeChatEvents(ref)
		queried <- result{replacementSub, queryErr}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	closed, err := svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	offline, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	defer offline.Close()
	require.Empty(t, offline.TakeInitial())
	_, err = svc.ResumeSessionWithInput(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	require.NoError(t, err)
	unblock()
	select {
	case completed := <-queried:
		require.NoError(t, completed.err)
		defer completed.sub.Close()
		require.Empty(t, completed.sub.TakeInitial())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	recovered := request("pending-at-query", source())
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		return []events.SessionEvent{recovered}, true, nil
	})
	deliver(sub, duplicate, false)
	require.NoError(t, broadcast.Publish(recovered))
	deliver(offline, read(offline.Subscription, recovered), true)
	deliver(sub, read(sub.Subscription, recovered), true)
}
