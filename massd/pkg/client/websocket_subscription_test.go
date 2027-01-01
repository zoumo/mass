package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

type clientSubscriptionAPI struct {
	service.RuntimeService
	service.SessionService

	broadcast *events.EventBroadcast

	mu          sync.Mutex
	prePublish  []events.SessionEvent
	cancelCalls int
}

func (a *clientSubscriptionAPI) SubscribeEvents(resource.SessionRef) (*service.Subscription, error) {
	subscription, err := a.broadcast.Subscribe()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	pending := append([]events.SessionEvent(nil), a.prePublish...)
	a.mu.Unlock()
	for _, event := range pending {
		if err := a.broadcast.Publish(event); err != nil {
			_ = subscription.Close()
			return nil, err
		}
	}
	return subscription, nil
}

func (*clientSubscriptionAPI) GetSession(resource.SessionRef) (resource.Session, error) {
	return resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "observed"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: "observed", NativeID: "observed", State: events.Idle},
	}, nil
}

func (a *clientSubscriptionAPI) Cancel(context.Context, resource.SessionRef) (runtime.CancelReceipt, error) {
	a.mu.Lock()
	a.cancelCalls++
	a.mu.Unlock()
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (a *clientSubscriptionAPI) setPrePublish(subscriptions ...events.SessionEvent) {
	a.mu.Lock()
	a.prePublish = subscriptions
	a.mu.Unlock()
}

func (a *clientSubscriptionAPI) cancelCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelCalls
}

type clientSubscriptionFixture struct {
	api       *clientSubscriptionAPI
	transport *transport.Server
	http      *httptest.Server
	broadcast *events.EventBroadcast
}

func newClientSubscriptionFixture(t *testing.T) *clientSubscriptionFixture {
	t.Helper()
	broadcast, err := events.NewBroadcast("demo", "observed", "observed", 64)
	require.NoError(t, err)
	api := &clientSubscriptionAPI{broadcast: broadcast}
	server, err := transport.New(api, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		_ = broadcast.Close()
		server.Shutdown()
		httpServer.Close()
	})
	return &clientSubscriptionFixture{api: api, transport: server, http: httpServer, broadcast: broadcast}
}

func clientSubscriptionEvent(t *testing.T, text string) events.SessionEvent {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   "demo",
		SessionName: "observed",
		SessionID:   "observed",
		ItemID:      uuid.NewString(),
		Time:        time.Now().UTC(),
	}, events.AgentMessage{MessageID: uuid.NewString(), Content: []events.ContentBlock{events.Text(text)}}, events.Source{})
	require.NoError(t, err)
	return event
}

func nextClientSubscription(t *testing.T, subscription *client.Subscription) events.SessionEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	event, err := subscription.Next(ctx)
	require.NoError(t, err)
	return event
}

func TestClientChatSubscriptionV7(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstCode  int64
		lastCode   int64
		closeEarly bool
	}{
		{name: "current server"},
		{name: "invalid parameters are not retried", firstCode: rpc2.CodeInvalidParams, lastCode: rpc2.CodeInvalidParams},
		{name: "other RPC error", firstCode: rpc2.CodeMethodNotFound, lastCode: rpc2.CodeMethodNotFound},
		{name: "close before consuming", closeEarly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := []events.SessionEvent{clientSubscriptionEvent(t, "first event"), clientSubscriptionEvent(t, "second event")}
			notifications := make([][]byte, 0, len(live))
			for _, event := range live {
				eventJSON, err := json.Marshal(rpcwire.ObservedEvent{SessionEvent: event})
				require.NoError(t, err)
				notifications = append(notifications, fmt.Appendf(nil,
					`{"jsonrpc":"2.0","method":"session/event","params":{"subscriptionId":"1","event":%s}}`, eventJSON))
			}
			sent := make(chan struct{})
			requests := make(chan []rpc2.Request, 1)
			server := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var received []rpc2.Request
				defer func() { requests <- received }()
				reply := func(body string) bool {
					var req rpc2.Request
					if err := conn.ReadJSON(&req); err != nil {
						return false
					}
					received = append(received, req)
					return conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,%s}`, req.ID, body)) == nil
				}
				if !reply(`"result":{"protocolVersion":"` + rpcwire.Version + `","serverInfo":{"name":"mass","version":"test"}}`) {
					return
				}
				subscribed := `"result":{"subscriptionId":"1"}`
				result := func(code int64) string {
					if code == 0 {
						return subscribed
					}
					return fmt.Sprintf(`"error":{"code":%d,"message":"Rejected"}`, code)
				}
				if !reply(result(tc.firstCode)) {
					return
				}
				if tc.lastCode == 0 {
					for _, notification := range notifications {
						if conn.WriteMessage(websocket.TextMessage, notification) != nil {
							return
						}
					}
					close(sent)
				}
				// Keep the connection alive and record any unexpected attempt before close.
				reply(subscribed)
			})
			c, err := client.New(websocketURL(server), "", client.Options{
				WriteTimeout: time.Second, SubscriptionQueueCapacity: 1, ChatSubscriptionQueueWait: time.Minute,
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, c.Close()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sub, err := c.SubscribeChat(ctx, resource.SessionRef{NativeID: "observed"})
			if tc.lastCode == 0 {
				require.NoError(t, err)
				select {
				case <-sent:
				case <-ctx.Done():
					t.Fatal("WebSocket peer did not send both events")
				}
				if !tc.closeEarly {
					for _, expected := range live {
						observed, err := sub.Next(ctx)
						require.NoError(t, err)
						require.Equal(t, expected.EventID, observed.EventID)
					}
				}
				closed := make(chan error, 1)
				go func() { closed <- sub.Close() }()
				select {
				case err := <-closed:
					require.NoError(t, err)
				case <-ctx.Done():
					t.Fatal("closing the subscription waited for the queue")
				}
				require.ErrorIs(t, sub.Err(), io.EOF)
			} else {
				var rpcErr *rpcwire.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, tc.lastCode, rpcErr.Code)
			}
			var received []rpc2.Request
			select {
			case received = <-requests:
			case <-ctx.Done():
				t.Fatal("WebSocket peer did not finish")
			}
			expected := []string{`{"sessionRef":{"sessionId":"observed"},"pendingInteractions":true}`}
			require.Len(t, received, 1+len(expected))
			require.Equal(t, "initialize", received[0].Method)
			for i, params := range expected {
				require.Equal(t, "session/subscribe", received[i+1].Method)
				require.NotNil(t, received[i+1].Params)
				require.JSONEq(t, params, string(*received[i+1].Params))
			}
		})
	}
}

func TestClientSubscriptionConnectionsAndOwnership(t *testing.T) {
	fixture := newClientSubscriptionFixture(t)
	prePublished := clientSubscriptionEvent(t, "pre-published")
	fixture.api.setPrePublish(prePublished)
	wsClient := newTestClient(t, websocketURL(fixture.http), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	var initializeResult initialized
	require.NoError(t, wsClient.Initialize(t.Context(), nil, &initializeResult))
	first, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)
	fixture.api.setPrePublish()
	second, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)
	require.NotSame(t, first, second)
	require.Equal(t, prePublished.EventID, nextClientSubscription(t, first).EventID)

	event := clientSubscriptionEvent(t, "both")
	require.NoError(t, fixture.broadcast.Publish(event))
	require.Equal(t, event.EventID, nextClientSubscription(t, first).EventID)
	require.Equal(t, event.EventID, nextClientSubscription(t, second).EventID)

	require.NoError(t, first.Close())
	require.ErrorIs(t, first.Err(), io.EOF)
	after := clientSubscriptionEvent(t, "after first close")
	require.NoError(t, fixture.broadcast.Publish(after))
	require.Equal(t, after.EventID, nextClientSubscription(t, second).EventID)

	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(wsClient.GetSessionV7(t.Context(), resource.SessionRef{NativeID: "observed"})))
	require.Equal(t, "observed", session.Status.Agent.SessionID)

	require.NoError(t, wsClient.Close())
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = second.Next(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "client is closed")
	require.Equal(t, 0, fixture.api.cancelCount())
}

func TestClientSubscriptionPreservesNativeJSONValues(t *testing.T) {
	for _, carrier := range []string{"attached", "standalone"} {
		for name, extra := range map[string]string{
			"ordinary":  ``,
			"duplicate": `,"option":1,"opti\u006fn":2`,
			"surrogate": `,"text":"\uD800"`,
		} {
			t.Run(carrier+"/"+name, func(t *testing.T) {
				fixture := newClientSubscriptionFixture(t)
				event := clientSubscriptionEvent(t, "native message")
				raw := `{"future":{"values":[null,9007199254740993,"中文\uD83D\uDE00"]` + extra + `}}`
				event.Native = &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(raw)}
				if carrier == "standalone" {
					base := event.EventBase
					base.ItemID = ""
					var err error
					event, err = events.NewEvent(base, events.NativeEventPayload{Reason: agent.NativeEventConsumed}, events.Source{})
					require.NoError(t, err)
				}
				next := clientSubscriptionEvent(t, "next message")
				fixture.api.setPrePublish(event, next)

				wsClient := newTestClient(t, websocketURL(fixture.http), "test-token")
				t.Cleanup(func() { _ = wsClient.Close() })
				sub, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
				require.NoError(t, err)
				got := nextClientSubscription(t, sub)
				require.Equal(t, event.EventID, got.EventID)
				require.Equal(t, event.Payload(), got.Payload())
				require.NotNil(t, got.Native)
				require.Equal(t, "codex", got.Native.AgentType)
				var received map[string]map[string]any
				require.NoError(t, rpcwire.DecodeStrict(got.Native.Raw, &received))
				require.Equal(t, []any{nil, json.Number("9007199254740993"), "中文😀"}, received["future"]["values"])
				require.Equal(t, raw, string(event.Native.Raw))
				got = nextClientSubscription(t, sub)
				require.Equal(t, next.EventID, got.EventID)
				require.Equal(t, next.Payload(), got.Payload())
				require.Nil(t, got.Native)
			})
		}
	}
}

func TestClientSubscriptionNaturalTermination(t *testing.T) {
	fixture := newClientSubscriptionFixture(t)
	wsClient := newTestClient(t, websocketURL(fixture.http), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })
	subscription, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)

	require.NoError(t, fixture.broadcast.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = subscription.Next(ctx)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 0, fixture.api.cancelCount())
}

func TestClientSubscriptionLocalOverflowFailsObservation(t *testing.T) {
	fixture := newClientSubscriptionFixture(t)
	wsClient, err := client.New(websocketURL(fixture.http), "test-token", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = wsClient.Close() })
	subscription, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, fixture.broadcast.Publish(clientSubscriptionEvent(t, "flood")))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.Eventually(t, func() bool { return subscription.Err() != nil }, 5*time.Second, 10*time.Millisecond)
	_, err = subscription.Next(ctx)
	require.NoError(t, err)
	_, terminal := subscription.Next(ctx)
	var operation *runtime.OperationError
	require.ErrorAs(t, terminal, &operation)
	require.Equal(t, "resource_exhausted", operation.Code)
	require.Equal(t, "slow_subscriber", operation.Reason)
	require.Equal(t, 0, fixture.api.cancelCount())
}

func TestClientBusinessSubscriptionPreservesBusinessOverflow(t *testing.T) {
	fixture := newClientSubscriptionFixture(t)
	const capacity = 32
	c, err := client.New(websocketURL(fixture.http), "test-token", client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: capacity,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	first := clientSubscriptionEvent(t, "business with native data")
	first.Native = &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(`{"method":"item/completed"}`)}
	base := first.EventBase
	base.EventID = uuid.NewString()
	base.ItemID = ""
	native, err := events.NewEvent(base, events.NativeEventPayload{Reason: agent.NativeEventConsumed}, events.Source{})
	require.NoError(t, err)

	business := []events.SessionEvent{first}
	for range capacity {
		business = append(business, clientSubscriptionEvent(t, "business flood"))
	}
	fixture.api.setPrePublish(append([]events.SessionEvent{native}, business...)...)
	sub, err := c.SubscribeBusiness(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return sub.Err() != nil }, 5*time.Second, 10*time.Millisecond)
	for _, want := range business[:capacity] {
		got := nextClientSubscription(t, sub)
		require.Equal(t, want.EventID, got.EventID)
		require.Equal(t, want.Native, got.Native)
	}
	_, err = sub.Next(t.Context())
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "resource_exhausted", operation.Code)
	require.Equal(t, "slow_subscriber", operation.Reason)
	require.ErrorIs(t, sub.Unsubscribe(t.Context()), err)
	require.Zero(t, fixture.api.cancelCount())
}

func TestClientSubscriptionEOFWithoutClosedIsAbnormal(t *testing.T) {
	httpServer := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
		for range 2 {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var request struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(data, &request) != nil {
				return
			}
			switch request.Method {
			case "initialize":
				_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil,
					`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"`+rpcwire.Version+`","serverInfo":{"name":"mass","version":"test"}}}`,
					request.ID,
				))
			case "session/subscribe":
				_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil,
					`{"jsonrpc":"2.0","id":%s,"result":{"subscriptionId":"1"}}`,
					request.ID,
				))
			default:
				return
			}
		}
	})
	wsClient := newTestClient(t, websocketURL(httpServer), "")
	t.Cleanup(func() { _ = wsClient.Close() })
	subscription, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = subscription.Next(ctx)
	require.Error(t, err)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotErrorIs(t, err, io.EOF)
}

func TestClientSubscriptionRejectsMalformedNotification(t *testing.T) {
	httpServer := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
		for range 2 {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var request struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(data, &request) != nil {
				return
			}
			if request.Method == "initialize" {
				_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil,
					`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"`+rpcwire.Version+`","serverInfo":{"name":"mass","version":"test"}}}`,
					request.ID,
				))
			} else {
				_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil,
					`{"jsonrpc":"2.0","id":%s,"result":{"subscriptionId":"1"}}`,
					request.ID,
				))
			}
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(
			`{"jsonrpc":"2.0","method":"session/event","params":{"subscriptionId":"other"}}`,
		))
	})
	wsClient := newTestClient(t, websocketURL(httpServer), "")
	t.Cleanup(func() { _ = wsClient.Close() })
	subscription, err := wsClient.Subscribe(t.Context(), resource.SessionRef{NativeID: "observed"})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = subscription.Next(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, io.EOF)
	require.True(t, strings.Contains(err.Error(), "invalid session/event notification") || errors.Is(err, io.ErrUnexpectedEOF))
}

func TestInProcessSlowSubscriptionDoesNotCloseOtherConnections(t *testing.T) {
	fixture := newClientSubscriptionFixture(t)
	c, err := client.NewInProcess(fixture.transport.Connect, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	ref := resource.SessionRef{NativeID: "observed"}
	slow, err := c.Subscribe(t.Context(), ref)
	require.NoError(t, err)
	fast, err := c.Subscribe(t.Context(), ref)
	require.NoError(t, err)
	for _, text := range []string{"one", "two", "three"} {
		event := clientSubscriptionEvent(t, text)
		require.NoError(t, fixture.broadcast.Publish(event))
		require.Equal(t, event.EventID, nextClientSubscription(t, fast).EventID)
	}
	require.Eventually(t, func() bool { return slow.Err() != nil }, time.Second, 10*time.Millisecond)
	var operation *runtime.OperationError
	require.ErrorAs(t, slow.Err(), &operation)
	require.Equal(t, "slow_subscriber", operation.Reason)
	var found rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&found)(c.GetSessionV7(t.Context(), ref)))
	require.Equal(t, ref.NativeID, found.Status.Agent.SessionID)
	require.NoError(t, fast.Close())
	require.NoError(t, rpcfixture.SaveResult(&found)(c.GetSessionV7(t.Context(), ref)))
}

func TestInProcessSlowChatSubscriptionTimesOutWithoutClosingOtherConnections(t *testing.T) {
	svc, _, stores := newTypedSessionService(t)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(endpoint.Shutdown)
	const queueWait = 500 * time.Millisecond
	c, err := client.NewInProcess(endpoint.Connect, client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 1, ChatSubscriptionQueueWait: queueWait,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(c.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "observed"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})))
	ref := resource.SessionRef{NativeID: session.Status.Agent.SessionID}
	slow, err := c.SubscribeChat(ctx, ref)
	require.NoError(t, err)
	fast, err := c.SubscribeChat(ctx, ref)
	require.NoError(t, err)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	stored, err := stores.Meta.GetSession(ref)
	require.NoError(t, err)
	publish := func(text string) string {
		t.Helper()
		id := uuid.NewString()
		event, err := events.NewEvent(events.EventBase{
			EventID: id, ItemID: id, Time: time.Now().UTC(),
			Namespace: session.Metadata.Namespace, SessionName: session.Metadata.Name, SessionID: stored.Metadata.UID,
		}, events.MessageChunk{MessageID: id, Content: []events.ContentBlock{events.Text(text)}}, events.Source{})
		require.NoError(t, err)
		require.NoError(t, broadcast.Publish(event))
		return id
	}
	first := publish("first event fills the slow queue")
	require.Equal(t, first, nextClientSubscription(t, fast).EventID)
	filled := time.Now()
	second := publish("second event waits for space")
	require.Equal(t, second, nextClientSubscription(t, fast).EventID)
	var found rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&found)(c.GetSessionV7(ctx, ref)))
	require.Equal(t, ref.NativeID, found.Status.Agent.SessionID)

	require.Eventually(t, func() bool { return slow.Err() != nil }, 5*time.Second, 5*time.Millisecond)
	require.GreaterOrEqual(t, time.Since(filled), queueWait)
	require.Equal(t, first, nextClientSubscription(t, slow).EventID)
	_, err = slow.Next(ctx)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "resource_exhausted", operation.Code)
	require.Equal(t, "slow_subscriber", operation.Reason)
	third := publish("healthy observer continues after timeout")
	require.Equal(t, third, nextClientSubscription(t, fast).EventID)
	require.NoError(t, rpcfixture.SaveResult(&found)(c.GetSessionV7(ctx, ref)))
	require.Equal(t, session.Status.State, found.Status.State)
}

func TestUnsubscribePreservesOrderedTail(t *testing.T) {
	for _, mode := range []string{"websocket", "in-process"} {
		t.Run(mode, func(t *testing.T) {
			f := newClientSubscriptionFixture(t)
			var c *client.Client
			if mode == "websocket" {
				c = newTestClient(t, websocketURL(f.http), "test-token")
			} else {
				var err error
				c, err = client.NewInProcess(f.transport.Connect, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 32})
				require.NoError(t, err)
			}
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sub, err := c.SubscribeBusiness(ctx, resource.SessionRef{NativeID: "observed"})
			require.NoError(t, err)
			tail := []events.SessionEvent{clientSubscriptionEvent(t, "first"), clientSubscriptionEvent(t, "second")}
			for _, event := range tail {
				require.NoError(t, f.broadcast.Publish(event))
			}
			require.NoError(t, sub.Unsubscribe(ctx))
			for _, want := range tail {
				got, err := sub.Next(ctx)
				require.NoError(t, err)
				require.Equal(t, want.EventID, got.EventID)
			}
			_, err = sub.Next(ctx)
			require.ErrorIs(t, err, io.EOF)
			require.NoError(t, sub.Close())
			require.Zero(t, f.api.cancelCount())
		})
	}
}

func TestUnsubscribeRequiresServerClosure(t *testing.T) {
	for _, mode := range []string{"local close", "timeout", "disconnect", "reply only", "remote error", "closed without reply"} {
		t.Run(mode, func(t *testing.T) {
			requested := make(chan struct{})
			server := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
				for {
					var req struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
					}
					if conn.ReadJSON(&req) != nil {
						return
					}
					var result any
					switch req.Method {
					case "initialize":
						result = map[string]any{"protocolVersion": rpcwire.Version, "serverInfo": map[string]string{"name": "mass", "version": "test"}}
					case "session/subscribe":
						result = map[string]string{"subscriptionId": "one"}
					case "session/unsubscribe":
						close(requested)
						switch mode {
						case "local close", "timeout":
							_, _, _ = conn.ReadMessage()
							return
						case "disconnect":
							return
						case "remote error", "closed without reply":
							params := map[string]any{"subscriptionId": "one"}
							if mode == "remote error" {
								params["error"] = map[string]string{"code": "unavailable", "reason": "lost", "message": "lost"}
							}
							_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "method": "subscription/closed", "params": params})
							return
						}
					default:
						return
					}
					if conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) != nil {
						return
					}
				}
			})
			c := newTestClient(t, websocketURL(server), "")
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			sub, err := c.SubscribeBusiness(t.Context(), resource.SessionRef{NativeID: "observed"})
			require.NoError(t, err)
			timeout := 3 * time.Second
			if mode == "timeout" {
				timeout = 250 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- sub.Unsubscribe(ctx) }()
			select {
			case <-requested:
			case <-ctx.Done():
				t.Fatal("missing unsubscribe request")
			}
			if mode == "local close" {
				require.NoError(t, sub.Close())
			}
			err = <-result
			switch mode {
			case "closed without reply":
				require.NoError(t, err)
			case "timeout":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case "remote error":
				var op *runtime.OperationError
				require.ErrorAs(t, err, &op)
				require.Equal(t, "lost", op.Reason)
			default:
				require.Error(t, err)
			}
		})
	}
}
