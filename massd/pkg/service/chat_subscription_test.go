package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type chatTestDriver struct {
	*pendingCloseDriver
	mu    sync.Mutex
	query func(string, events.Source) ([]events.SessionEvent, bool, error)
}

func (*chatTestDriver) OpenSession(_ context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{SessionID: address.Namespace + "/" + address.SessionName, Source: events.NewSource()}, nil
}

func (*chatTestDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{SessionID: id, Source: events.NewSource()}, nil
}

func (*chatTestDriver) ValidateInitialInput(runtime.Input) error { return nil }

func (*chatTestDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (*chatTestDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{Result: agent.InputApplied, Submission: "resume", Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

func (d *chatTestDriver) PendingInteractions(id string, source events.Source) ([]events.SessionEvent, bool, error) {
	d.mu.Lock()
	query := d.query
	d.mu.Unlock()
	if query == nil {
		return nil, false, nil
	}
	return query(id, source)
}

func (d *chatTestDriver) setQuery(query func(string, events.Source) ([]events.SessionEvent, bool, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.query = query
}

func TestChatSubscriptionFencesPendingInteractions(t *testing.T) {
	driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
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
	refID := ref.SessionID
	request := func(ref agent.InteractionRef, source events.Source) events.SessionEvent {
		t.Helper()
		event, err := events.NewEvent(events.EventBase{
			Namespace: "one", SessionName: "same-name", SessionID: refID,
			EventID: uuid.NewString(), Time: time.Now().UTC(),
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
		if id != "one/same-name" || !current.SameRun(originalSource) {
			return nil, true, nil
		}
		require.NoError(t, broadcast.Publish(stale))
		require.NoError(t, broadcast.Publish(duplicate))
		return chatTestNativeEvents("one/same-name", duplicate), true, nil
	})
	sub, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	other, err := svc.SubscribeChatEvents(otherRef)
	require.NoError(t, err)
	defer other.Close()
	require.Empty(t, other.TakeInitial())
	initial := duplicate
	initial.Agent = &events.AgentOrigin{RuntimeName: "agent", SessionID: "one/same-name"}
	require.Equal(t, []events.SessionEvent{initial}, sub.TakeInitial())
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		return chatTestNativeEvents("one/same-name", duplicate, fresh), true, nil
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
		return chatTestNativeEvents("one/same-name", duplicate), true, nil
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
	// An accepted settlement can still be queued when the run is replaced.
	base := duplicate.EventBase
	base.EventID = uuid.NewString()
	settled, err := events.NewEvent(base, events.InteractionClosed{
		Interaction: "pending-at-query", Outcome: agent.InteractionCompleted,
	}, originalSource)
	require.NoError(t, err)
	require.NoError(t, broadcast.Publish(settled))
	closed, err := svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	offline, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	defer offline.Close()
	require.Empty(t, offline.TakeInitial())
	resumed, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("continue")}}})
	require.NoError(t, err)
	require.Nil(t, resumed.PromptError)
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
		return chatTestNativeEvents("one/same-name", recovered), true, nil
	})
	deliver(sub, duplicate, false)
	deliver(sub, read(sub.Subscription, settled), true)
	require.NoError(t, broadcast.Publish(recovered))
	deliver(offline, read(offline.Subscription, recovered), true)
	deliver(sub, read(sub.Subscription, recovered), true)
}

func chatTestNativeEvents(nativeID string, facts ...events.SessionEvent) []events.SessionEvent {
	for index := range facts {
		facts[index].SessionID = nativeID
	}
	return facts
}

func chatTestRequest(t *testing.T, session resource.Session, ref agent.InteractionRef, source events.Source) events.SessionEvent {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		Namespace: session.Metadata.Namespace, SessionName: session.Metadata.Name, SessionID: session.Status.SessionID,
		EventID: uuid.NewString(), Time: time.Now().UTC(),
	}, events.InteractionRequested{Interaction: ref, Request: agent.InteractionRequest{
		Kind: agent.InteractionPermission, Options: []agent.PermissionOption{{OptionID: "allow", Name: "Allow", Kind: agent.PermissionAllow, Scope: agent.PermissionScopeOnce}},
	}}, source)
	require.NoError(t, err)
	return event
}

func chatTestSession(t *testing.T, ctx context.Context, svc *Service) (resource.Session, resource.SessionRef, *lane) {
	t.Helper()
	session, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "chat"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: session.Status.SessionID}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return session, ref, svc.runs["agent"].lanes[ref.SessionID]
}

func readChatTestEvent(t *testing.T, ctx context.Context, sub *Subscription, want events.SessionEvent) events.SessionEvent {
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

type chatLoadDriver struct {
	*chatTestDriver
	source events.Source
}

func (d *chatLoadDriver) Replay(ctx context.Context, id string, address runtime.Address, _ runtime.SessionSpec, loadID string) error {
	route := events.StreamRoute{SessionID: id, Namespace: address.Namespace, SessionName: address.SessionName, Source: d.source}
	if err := d.pipe.SendLoadControl(ctx, events.LoadControl{
		StreamRoute: route, LoadID: loadID, Phase: "started", ResumedSession: &events.ResumedSession{SessionID: id},
	}); err != nil {
		return err
	}
	return d.pipe.SendLoadControl(ctx, events.LoadControl{
		StreamRoute: route, LoadID: loadID, Phase: "native_completed", ResumedSession: &events.ResumedSession{SessionID: id},
	})
}

func TestChatSubscriptionDeliversForCompletedLoad(t *testing.T) {
	driver := &chatLoadDriver{
		chatTestDriver: &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}},
		source:         events.NewSource(),
	}
	svc, ctx := newProcessService(t, driver, nil)
	loaded, err := svc.LoadSession(ctx, resource.SessionLoad{
		Metadata: resource.Metadata{Namespace: "one", Name: "load-chat"}, RuntimeRef: "agent",
		SessionID: "loaded-id", Cwd: t.TempDir(),
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: loaded.Session.Status.SessionID}
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		active := svc.runs["agent"].lanes[ref.SessionID]
		return active != nil && active.load != nil && active.load.complete.Load()
	}, 3*time.Second, time.Millisecond)

	initial := chatTestRequest(t, loaded.Session, "initial", driver.source)
	live := chatTestRequest(t, loaded.Session, "live", driver.source)
	// Initially only one request exists. The other arrives through the Driver stream.
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		return chatTestNativeEvents(loaded.Session.Status.NativeID, initial), true, nil
	})
	sub, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	initial.Agent = &events.AgentOrigin{RuntimeName: "agent", SessionID: loaded.Session.Status.NativeID}
	require.Equal(t, []events.SessionEvent{initial}, sub.TakeInitial())
	delivered, err := sub.Deliver(initial)
	require.NoError(t, err)
	require.True(t, delivered)
	driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
		return chatTestNativeEvents(loaded.Session.Status.NativeID, initial, live), true, nil
	})
	require.NoError(t, driver.pipe.Send(ctx, chatTestNativeEvents(loaded.Session.Status.NativeID, live)[0]))
	delivered, err = sub.Deliver(readChatTestEvent(t, ctx, sub.Subscription, live))
	require.NoError(t, err)
	require.True(t, delivered)
}

func TestChatSubscriptionPassesLiveRequestsWithoutPendingDriver(t *testing.T) {
	// Expose the base Driver interface only, without the optional query.
	driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
	svc, ctx := newProcessService(t, driver, nil)
	session, ref, active := chatTestSession(t, ctx, svc)
	sub, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	require.Empty(t, sub.TakeInitial())
	live := chatTestRequest(t, session, "live-only", active.source)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	require.NoError(t, broadcast.Publish(live))
	delivered, err := sub.Deliver(readChatTestEvent(t, ctx, sub.Subscription, live))
	require.NoError(t, err)
	require.True(t, delivered)
}

func TestChatSubscriptionRejectsSessionIdentityChange(t *testing.T) {
	for _, phase := range []string{"before query", "during query", "before delivery"} {
		t.Run(phase, func(t *testing.T) {
			driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
			svc, ctx := newProcessService(t, driver, nil)
			session, ref, active := chatTestSession(t, ctx, svc)
			request := chatTestRequest(t, session, "original", active.source)
			changeUID := func() {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				active.session.Metadata.UID = "replacement-uid"
			}
			driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
				require.NotEqual(t, "before query", phase, "mismatched identity must not query the Driver")
				if phase == "during query" {
					changeUID()
				}
				return chatTestNativeEvents(session.Status.NativeID, request), true, nil
			})
			if phase == "before query" {
				changeUID()
			}
			sub, err := svc.SubscribeChatEvents(ref)
			if phase == "before delivery" {
				require.NoError(t, err)
				defer sub.Close()
				request.Agent = &events.AgentOrigin{RuntimeName: "agent", SessionID: session.Status.NativeID}
				require.Equal(t, []events.SessionEvent{request}, sub.TakeInitial())
				changeUID()
				var delivered bool
				delivered, err = sub.Deliver(request)
				require.False(t, delivered)
			} else {
				require.Nil(t, sub)
			}
			require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
			require.ErrorContains(t, err, "chat event Session identity changed")
		})
	}
}

func TestChatSubscriptionDropsRequestsFromRunThatBecomesUnavailable(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		err     error
		wantEnd bool
	}{
		{name: "driver closing", err: runtime.ErrSessionUnavailable},
		{name: "native closed", err: agentrelay.MapError(&agent.Error{Code: agent.ErrorClosed, Reason: agent.ErrorReasonSessionClosed})},
		{name: "identity error", err: runtime.FailedPrecondition("agent event session identity mismatch"), wantEnd: true},
		{name: "query failure", err: errors.New("unexpected query failure"), wantEnd: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
			svc, ctx := newProcessService(t, driver, nil)
			session, ref, active := chatTestSession(t, ctx, svc)
			request := chatTestRequest(t, session, "old-run", active.source)
			queryStarted, nativeEnded := make(chan struct{}), make(chan struct{})
			markStarted := sync.OnceFunc(func() { close(queryStarted) })
			go func() {
				select {
				case <-queryStarted:
					close(nativeEnded)
				case <-ctx.Done():
				}
			}()
			driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
				markStarted()
				select {
				case <-nativeEnded:
					// The query sees closure before Service observes the run exit.
					return chatTestNativeEvents(session.Status.NativeID, request), true, scenario.err
				case <-ctx.Done():
					return nil, true, ctx.Err()
				}
			})
			sub, err := svc.SubscribeChatEvents(ref)
			if scenario.wantEnd {
				require.ErrorIs(t, err, scenario.err)
				require.Nil(t, sub)
				return
			}
			require.NoError(t, err)
			defer sub.Close()
			require.Empty(t, sub.TakeInitial())
			delivered, err := sub.Deliver(request)
			require.NoError(t, err)
			require.False(t, delivered)
			_, err = svc.CloseSession(ctx, ref)
			require.NoError(t, err)
			resumed, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("continue")}}})
			require.NoError(t, err)
			require.Nil(t, resumed.PromptError)
			svc.mu.Lock()
			source := svc.runs["agent"].lanes[ref.SessionID].source
			svc.mu.Unlock()
			recovered := chatTestRequest(t, session, "new-run", source)
			driver.setQuery(func(string, events.Source) ([]events.SessionEvent, bool, error) {
				return chatTestNativeEvents(session.Status.NativeID, recovered), true, nil
			})
			require.NoError(t, driver.pipe.Send(ctx, chatTestNativeEvents(session.Status.NativeID, recovered)[0]))
			delivered, err = sub.Deliver(readChatTestEvent(t, ctx, sub.Subscription, recovered))
			require.NoError(t, err)
			require.True(t, delivered)
		})
	}
}

func (d *chatTestDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	if request.ResumeID != "" {
		return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
	}
	return d.pendingCloseDriver.Open(ctx, address, request)
}
