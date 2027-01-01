package transport_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type notificationSession struct {
	agent.Session
	queue  chan agent.Event
	stop   chan struct{}
	end    sync.Once
	closed atomic.Bool
}

func (*notificationSession) ID() string { return "native-notifications" }
func (s *notificationSession) Events() (agent.EventStream, error) {
	return s, nil
}

func (s *notificationSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case event := <-s.queue:
		return event, nil
	case <-s.stop:
		return agent.Event{}, io.EOF
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func (s *notificationSession) Close(context.Context) error {
	if s.closed.CompareAndSwap(false, true) {
		s.end.Do(func() { close(s.stop) })
	}
	return nil
}

type notificationDriver struct {
	pipe   *runtimefixture.Outputs
	mu     sync.Mutex
	native *notificationSession
	relay  *agentrelay.Relay
}

func (d *notificationDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*notificationDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *notificationDriver) OpenSession(ctx context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	native := &notificationSession{queue: make(chan agent.Event, 32), stop: make(chan struct{})}
	source := events.NewSource()
	relay, err := agentrelay.Start(context.WithoutCancel(ctx), agentrelay.Config{
		Session: native, Address: address, Source: source, ExpectedEOF: native.closed.Load,
		Sink: d.pipe.Send,
	})
	if err != nil {
		return runtime.SessionInfo{}, err
	}
	d.mu.Lock()
	d.native, d.relay = native, relay
	pipe := d.pipe.Session(address.Namespace, address.SessionName)
	go func() { <-relay.Done(); pipe.End(relay.StreamError()) }()
	d.mu.Unlock()
	return runtime.SessionInfo{
		SessionID: native.ID(), Source: source,
		Capabilities: agent.Capabilities{},
	}, nil
}

func (d *notificationDriver) ResumeSession(ctx context.Context, _ string, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	return d.OpenSession(ctx, address, spec)
}

func (d *notificationDriver) CloseSession(ctx context.Context, _ string) error {
	d.mu.Lock()
	native, relay := d.native, d.relay
	d.mu.Unlock()
	if err := native.Close(ctx); err != nil {
		return err
	}
	select {
	case <-relay.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*notificationDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *notificationDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

func (d *notificationDriver) send(event agent.Event) {
	d.mu.Lock()
	native := d.native
	d.mu.Unlock()
	native.queue <- event
}

func (d *notificationDriver) disconnect() {
	d.mu.Lock()
	native := d.native
	d.mu.Unlock()
	native.end.Do(func() { close(native.stop) })
}

func TestSDKNotificationsThroughRPCHistoryStateAndResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	driver := &notificationDriver{pipe: runtimefixture.NewOutputs(32)}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": httpConfigFactoryWithDriver{driver}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		require.NoError(t, svc.Shutdown(cleanup))
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(handler.Shutdown)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	rpcClient, err := client.New(rpcURL(server), "", client.Options{
		WriteTimeout:              time.Second,
		SubscriptionQueueCapacity: 8,
	})
	require.NoError(t, err)
	defer rpcClient.Close()
	created, err := rpcClient.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "notifications"},
		Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{
			Cwd: "/work", Config: &runtime.InitialSessionConfig{Model: "literal-model", Effort: "literal-effort"},
			SystemPrompt: "Persistent additional instructions.",
		}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
	observer, err := rpcClient.Subscribe(ctx, resource.SessionRef{Namespace: "one", Name: "notifications"})
	require.NoError(t, err)
	defer observer.Close()

	raw, err := os.ReadFile("../../tests/testdata/session-events.json")
	require.NoError(t, err)
	var examples struct {
		Events             []map[string]json.RawMessage `json:"events"`
		SDKUserObservation map[string]json.RawMessage   `json:"sdkUserObservation"`
	}
	require.NoError(t, json.Unmarshal(raw, &examples))
	runtimeRecord, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	persistent := []events.SessionEvent{}
	var originalUser agent.Event
	userPosition := -1
	for _, example := range examples.Events {
		switch string(example["type"]) {
		case `"session.history_coverage"`:
			continue
		case `"dialogue.user"`:
			example = examples.SDKUserObservation
			example["_meta"] = json.RawMessage(`{"codex":{"sourceThreadId":"` + created.Status.Agent.SessionID + `","parentThreadId":42,"clientId":"not-trusted"},"extra":"not-public"}`)
		default:
			if sample := example["itemId"]; sample != nil {
				var id string
				require.NoError(t, json.Unmarshal(sample, &id))
				_, encoded, ok := strings.Cut(id, ".")
				require.True(t, ok)
				nativeID, err := base64.RawURLEncoding.DecodeString(encoded)
				require.NoError(t, err)
				example["itemId"], err = json.Marshal(string(nativeID))
				require.NoError(t, err)
			}
		}
		delete(example, "namespace")
		delete(example, "sessionName")
		delete(example, "replay") // This peer emits the underlying live SDK event.
		example["sessionId"], err = json.Marshal(created.Status.Agent.SessionID)
		require.NoError(t, err)
		wire, err := json.Marshal(example)
		require.NoError(t, err)
		var native agent.Event
		require.NoError(t, json.Unmarshal(wire, &native))
		driver.send(native)
		got, err := observer.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, native.EventID, got.EventID)
		require.Equal(t, created.Metadata.Namespace+"/"+created.Metadata.Name, got.SessionID)
		require.Equal(t, native.Time, got.Time)
		itemID := native.ItemID
		row, err := agent.ProjectUser(agent.UserObservation{Event: &native, NativeDomain: runtimeRecord.Metadata.UID}, nil)
		require.NoError(t, err)
		if row != nil {
			itemID = row.Key
		}
		if itemID != "" {
			itemID = base64.RawURLEncoding.EncodeToString([]byte(native.SessionID)) + "." + base64.RawURLEncoding.EncodeToString([]byte(itemID))
		}
		require.Equal(t, itemID, got.ItemID)
		if row == nil {
			require.Equal(t, string(native.Type()), got.Type())
		} else {
			require.Equal(t, events.DialogueUserType, got.Type())
			require.Equal(t, map[string]any{"codex": map[string]any{"sourceThreadId": created.Status.Agent.SessionID}}, got.Meta)
			originalUser, userPosition = native, len(persistent)
		}
		require.Equal(t, "one", got.Namespace)
		require.Equal(t, "notifications", got.SessionName)
		expected, err := agentrelay.MapEvent(runtime.Address{Namespace: got.Namespace, SessionName: got.SessionName}, events.Source{}, native)
		require.NoError(t, err)
		expected.SessionID = created.Metadata.Namespace + "/" + created.Metadata.Name
		expected.ItemID = itemID
		if row != nil {
			expected, err = events.NewEvent(expected.EventBase, *row, events.Source{})
			require.NoError(t, err)
		}
		expected.Agent = got.Agent
		require.NotNil(t, got.Agent)
		require.Equal(t, "agent", got.Agent.RuntimeName)
		require.Equal(t, created.Status.Agent.SessionID, got.Agent.SessionID)
		expectedJSON, err := json.Marshal(expected)
		require.NoError(t, err)
		actualJSON, err := json.Marshal(got)
		require.NoError(t, err)
		require.JSONEq(t, string(expectedJSON), string(actualJSON))
		if got.Persistent() {
			persistent = append(persistent, got.WithoutNative())
			history := fixture.AwaitHistory(t, got.EventID, func(page *store.HistoryPage) error {
				var err error
				*page, err = rpcClient.HistoryV7(ctx, ref, store.HistoryQuery{})
				return err
			})
			require.Equal(t, persistent, history.Events)
		}
	}
	require.Len(t, persistent, 5)

	idle := agent.Event{
		EventID: uuid.NewString(), SessionID: created.Status.Agent.SessionID, Time: time.Now().UTC(),
		Payload: agent.StateUpdatePayload{SessionStatus: agent.SessionStatus{State: agent.StateIdle}},
	}
	driver.send(idle)
	state, err := observer.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, idle.EventID, state.EventID)
	require.Equal(t, agent.StateUnknown, state.Payload().(events.StateUpdate).PreviousState)
	require.Eventually(t, func() bool {
		current, err := rpcClient.GetSessionV7(ctx, ref)
		return err == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	closed, err := rpcClient.CloseSessionV7(ctx, ref, nil)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Equal(t, created.Spec, closed.Spec)
	resumed, err := rpcClient.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})
	require.NoError(t, err)
	require.Equal(t, created.Spec, resumed.Spec)
	require.Equal(t, created.Metadata.Namespace, resumed.Metadata.Namespace)
	require.Equal(t, created.Metadata.Name, resumed.Metadata.Name)
	require.Equal(t, created.Status.Agent, resumed.Status.Agent)
	idle.EventID = uuid.NewString()
	driver.send(idle)
	state, err = observer.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, idle.EventID, state.EventID)
	history := fixture.AwaitHistory(t, persistent[len(persistent)-1].EventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = rpcClient.HistoryV7(ctx, ref, store.HistoryQuery{})
		return err
	})
	require.Equal(t, persistent, history.Events)

	require.GreaterOrEqual(t, userPosition, 0)
	require.Less(t, userPosition+1, len(persistent))
	oldPageQuery := store.HistoryQuery{Order: store.HistoryOrderAsc, Limit: userPosition + 1}
	var oldPage store.HistoryPage
	oldPage, err = rpcClient.HistoryV7(ctx, ref, oldPageQuery)
	require.NoError(t, err)
	require.Equal(t, persistent[:userPosition+1], oldPage.Events)
	require.NotEmpty(t, oldPage.Next)

	revision := originalUser
	revision.EventID = uuid.NewString()
	revision.Time = time.Now().UTC()
	user := originalUser.Payload.(agent.UserMessage)
	user.Content = []agent.ContentBlock{events.Text("revised native occurrence")}
	revision.Payload = user
	driver.send(revision)
	revised, err := observer.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, revision.EventID, revised.EventID)
	require.Equal(t, oldPage.Events[userPosition].ItemID, revised.ItemID)
	require.Equal(t, oldPage.Events[userPosition].Meta, revised.Meta)
	row := revised.Payload().(agent.DialogueUser)
	require.True(t, row.Revision)
	require.Empty(t, row.AliasOf, "no new source or local attempt identity is inferred")
	require.Equal(t, user.Content, row.Content)
	persistent[userPosition] = revised
	freshHistory := fixture.AwaitHistory(t, revision.EventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = rpcClient.HistoryV7(ctx, ref, store.HistoryQuery{})
		return err
	})
	require.Equal(t, persistent, freshHistory.Events)
	var revisedPage, afterPage store.HistoryPage
	revisedPage, err = rpcClient.HistoryV7(ctx, ref, oldPageQuery)
	require.NoError(t, err)
	require.Equal(t, persistent[:userPosition+1], revisedPage.Events)
	oldPageQuery.After = oldPage.Next
	afterPage, err = rpcClient.HistoryV7(ctx, ref, oldPageQuery)
	require.NoError(t, err)
	require.Equal(t, persistent[userPosition+1].EventID, afterPage.Events[0].EventID)
	driver.disconnect()
	require.Eventually(t, func() bool {
		current, err := rpcClient.GetSessionV7(ctx, ref)
		return err == nil &&
			current.Status.State == events.Unknown && current.Status.Reason == "session_observation_lost"
	}, time.Second, time.Millisecond)
	_, err = rpcClient.CloseSessionV7(ctx, ref, nil)
	require.NoError(t, err)
}

type httpConfigFactoryWithDriver struct{ runtimefixture.Scenario }

func (httpConfigFactoryWithDriver) Validate(runtime.Config) error { return nil }

func (httpConfigFactoryWithDriver) ValidateInitialInput(runtime.Input) error {
	return runtime.Unsupported()
}

func (f httpConfigFactoryWithDriver) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.Scenario), nil
}

func (d *notificationDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}

func (*notificationSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
