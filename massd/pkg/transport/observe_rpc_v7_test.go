package transport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type observeV7Socket struct{ *websocket.Conn }

func observeV7URL(endpoint *httptest.Server) string {
	return "ws" + strings.TrimPrefix(endpoint.URL, "http") + rpcwire.WebSocketPath
}

func serveV7Fixture(t *testing.T, api API) *httptest.Server {
	t.Helper()
	server, err := New(api, Options{WriteTimeout: time.Second, ServerVersion: "test"})
	require.NoError(t, err)
	endpoint := httptest.NewServer(server)
	t.Cleanup(endpoint.Close)
	t.Cleanup(server.Shutdown)
	return endpoint
}

type observeV7Frame struct {
	ID     string            `json:"id"`
	Method string            `json:"method"`
	Params json.RawMessage   `json:"params"`
	Result json.RawMessage   `json:"result"`
	Error  *rpcwire.RPCError `json:"error"`
}

func openObserveV7Socket(t *testing.T, server *httptest.Server) observeV7Socket {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(observeV7URL(server), nil)
	if response != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	socket := observeV7Socket{conn}
	socket.result(t, "initialize", fmt.Sprintf(`{"protocolVersion":%q}`, rpcwire.Version))
	return socket
}

func (socket observeV7Socket) send(t *testing.T, method, params string) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, socket.SetWriteDeadline(time.Now().Add(time.Second)))
	require.NoError(t, socket.WriteMessage(websocket.TextMessage,
		fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%q,"method":%q,"params":%s}`, id, method, params)))
	return id
}

func (socket observeV7Socket) read(t *testing.T) observeV7Frame {
	t.Helper()
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(3*time.Second)))
	var frame observeV7Frame
	require.NoError(t, socket.ReadJSON(&frame))
	return frame
}

func (socket observeV7Socket) result(t *testing.T, method, params string) json.RawMessage {
	t.Helper()
	id := socket.send(t, method, params)
	frame := socket.read(t)
	require.Equal(t, id, frame.ID)
	require.Nil(t, frame.Error)
	require.NotEmpty(t, frame.Result)
	return frame.Result
}

func (socket observeV7Socket) reject(t *testing.T, method, params string, code int64) {
	t.Helper()
	id := socket.send(t, method, params)
	frame := socket.read(t)
	require.Equal(t, id, frame.ID)
	require.NotNil(t, frame.Error)
	require.Equal(t, code, frame.Error.Code, string(frame.Error.Data))
	require.Empty(t, frame.Result)
}

func decodeObserveResult[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var result T
	require.NoError(t, json.Unmarshal(raw, &result))
	return result
}

func newObserveV7Fixture(t *testing.T, authority string, factories map[string]runtime.CoreFactory) (*service.Service, backend.Store, *eventfile.Store) {
	t.Helper()
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
	require.NoError(t, err)
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	api := service.NewWithOptions(meta, history, runtime.NewCoreRegistry(factories), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, errors.Join(api.Shutdown(ctx), history.Close(), meta.Close()))
	})
	require.NoError(t, api.Prepare(t.Context()))
	return api, meta, history
}

func seedObservedSession(t *testing.T, meta backend.Store, name string, pending, archived bool) resource.Session {
	t.Helper()
	state := events.SessionState("offline")
	if pending {
		state = "opening"
	}
	session, err := meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: name},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Archived: archived, SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "native/" + name, State: state},
		Recovery: resource.SessionRecovery{ImportPending: pending},
	})
	require.NoError(t, err)
	return session
}

func TestObserveV7Lists(t *testing.T) {
	for _, authority := range []string{"file", "sqlite"} {
		t.Run(authority, func(t *testing.T) {
			api, meta, _ := newObserveV7Fixture(t, authority, nil)
			socket := openObserveV7Socket(t, serveV7Fixture(t, api))
			for _, method := range []string{"runtime/list", "session/list"} {
				require.JSONEq(t, `{"items":[]}`, string(socket.result(t, method, `{}`)))
				for _, params := range []string{
					`{"page":{"limit":0}}`, `{"page":{"limit":-1}}`, `{"page":{"limit":null}}`, `{"page":{"limit":1.5}}`,
					`{"page":{"Limit":1}}`, `{"page":{"after":""}}`, `{"page":null}`, `{"query":{"page":{"limit":1}}}`,
				} {
					socket.reject(t, method, params, -32602)
				}
			}
			socket.reject(t, "session/list", `{"query":{"runtimeRef":"agent"}}`, -32602)
			socket.reject(t, "session/list", `{"query":{"runtimeRef":{"Name":"agent"}}}`, -32602)

			for index := range 101 {
				name := fmt.Sprintf("item-%03d", index)
				_, err := meta.CreateRuntime(resource.Runtime{
					Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
					Status: resource.RuntimeStatus{State: "stopped"},
				})
				require.NoError(t, err)
				seedObservedSession(t, meta, name, false, false)
			}
			seedObservedSession(t, meta, "a-pending-first", true, false)
			seedObservedSession(t, meta, "item-099-pending", true, false)
			seedObservedSession(t, meta, "z-pending-last", true, false)
			seedObservedSession(t, meta, "archived", false, true)

			const runtimeQuery = `"query":{"type":"fixture","state":"stopped"}`
			firstRuntime := decodeObserveResult[resource.RuntimePage](t, socket.result(t, "runtime/list", "{"+runtimeQuery+"}"))
			require.Len(t, firstRuntime.Items, 100)
			require.Equal(t, "item-000", firstRuntime.Items[0].Metadata.Name)
			require.NotEmpty(t, firstRuntime.Next)
			runtimeLast := socket.result(t, "runtime/list", fmt.Sprintf(`{%s,"page":{"after":%q,"limit":1}}`, runtimeQuery, firstRuntime.Next))
			lastRuntime := decodeObserveResult[resource.RuntimePage](t, runtimeLast)
			require.Len(t, lastRuntime.Items, 1)
			require.Equal(t, "item-100", lastRuntime.Items[0].Metadata.Name)
			require.NotContains(t, string(runtimeLast), `"next"`)
			socket.reject(t, "runtime/list", fmt.Sprintf(`{"query":{"state":"running"},"page":{"after":%q}}`, firstRuntime.Next), rpcwire.CodeServiceError)

			type sessionPage struct {
				Items []rpcwire.SessionV7 `json:"items"`
				Next  string              `json:"next"`
			}
			const sessionQuery = `"query":{"namespace":"demo","runtimeRef":{"name":"agent"}}`
			first := socket.result(t, "session/list", "{"+sessionQuery+"}")
			require.NotContains(t, string(first), `"uid"`)
			page := decodeObserveResult[sessionPage](t, first)
			require.Len(t, page.Items, 100)
			require.Equal(t, "item-000", page.Items[0].Metadata.Name)
			require.Equal(t, "item-099", page.Items[99].Metadata.Name)
			require.Equal(t, rpcwire.RuntimeRef{Name: "agent"}, page.Items[0].Spec.RuntimeRef)
			require.NotEmpty(t, page.Next)
			last := socket.result(t, "session/list", fmt.Sprintf(`{%s,"page":{"after":%q,"limit":2}}`, sessionQuery, page.Next))
			sessionLast := decodeObserveResult[sessionPage](t, last)
			require.Len(t, sessionLast.Items, 1)
			require.Equal(t, "item-100", sessionLast.Items[0].Metadata.Name)
			require.NotContains(t, string(last), `"next"`)
			socket.reject(t, "session/list", fmt.Sprintf(`{"query":{"namespace":"demo","archive":"all","runtimeRef":{"name":"agent"}},"page":{"after":%q}}`, page.Next), rpcwire.CodeServiceError)
			socket.reject(t, "session/list", fmt.Sprintf(`{"page":{"after":%q}}`, firstRuntime.Next), rpcwire.CodeServiceError)
			archived := decodeObserveResult[sessionPage](t, socket.result(t, "session/list", `{"query":{"archive":"only"}}`))
			require.Len(t, archived.Items, 1)
			require.True(t, archived.Items[0].Spec.Archived)
			require.JSONEq(t, `{"items":[]}`, string(socket.result(t, "session/list", `{"query":{"archive":"all","state":"opening"},"page":{"limit":1}}`)))
		})
	}
}

type observeV7Driver struct {
	fixture.WorkDriver
	pending atomic.Pointer[events.SessionEvent]
}

func (driver *observeV7Driver) PendingInteractions(_ string, _ events.Source) ([]events.SessionEvent, bool, error) {
	if pending := driver.pending.Load(); pending != nil {
		return []events.SessionEvent{*pending}, true, nil
	}
	return nil, true, nil
}

type observeV7Factory struct {
	fixture.WorkFactory
	driver *observeV7Driver
}

func (factory observeV7Factory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(factory.driver), nil
}

type observeV7Event struct {
	Namespace   string                 `json:"namespace"`
	SessionName string                 `json:"sessionName"`
	SessionID   json.RawMessage        `json:"sessionId"`
	EventID     string                 `json:"eventId"`
	Agent       rpcwire.SessionAgentV7 `json:"agent"`
	Replay      json.RawMessage        `json:"replay"`
}

func expectObserveEvent(t *testing.T, got observeV7Event, eventID, runtimeName, nativeID string) {
	t.Helper()
	require.Equal(t, "demo", got.Namespace)
	require.Equal(t, "work", got.SessionName)
	require.Empty(t, got.SessionID)
	require.Equal(t, eventID, got.EventID)
	require.Equal(t, rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: runtimeName}, SessionID: nativeID}, got.Agent)
}

func readObserveNotification(t *testing.T, socket observeV7Socket, subscriptionID string) observeV7Event {
	t.Helper()
	frame := socket.read(t)
	require.Equal(t, "session/event", frame.Method)
	require.Empty(t, frame.ID)
	require.Nil(t, frame.Error)
	notification := decodeObserveResult[struct {
		SubscriptionID string         `json:"subscriptionId"`
		Event          observeV7Event `json:"event"`
	}](t, frame.Params)
	require.Equal(t, subscriptionID, notification.SubscriptionID)
	return notification.Event
}

func TestObserveV7HistoryAndSubscriptions(t *testing.T) {
	driver := &observeV7Driver{}
	driver.Pipe = runtimefixture.NewOutputs(16)
	api, meta, history := newObserveV7Fixture(t, "sqlite", map[string]runtime.CoreFactory{
		"fixture": observeV7Factory{driver: driver},
	})
	for _, name := range []string{"agent", "next-agent"} {
		_, err := api.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
		require.NoError(t, err)
	}
	current, err := api.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "work"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	})
	require.NoError(t, err)
	uid, nativeID := current.Status.SessionID, current.Status.NativeID
	const byName = `"sessionRef":{"namespace":"demo","name":"work"}`
	byNative := fmt.Sprintf(`"sessionRef":{"sessionId":%q}`, nativeID)
	internal := resource.SessionRef{SessionID: uid}
	server := serveV7Fixture(t, api)
	historySocket := openObserveV7Socket(t, server)
	require.JSONEq(t, `{"events":[],"syncedEventId":null}`, string(historySocket.result(t, "session/history", "{"+byName+"}")))
	for _, extra := range []string{
		`"query":{"types":[]}`, `"query":{"types":null}`, `"query":{"types":["unknown"]}`,
		`"query":{"limit":1}`, `"query":{"order":"ASC"}`, `"page":{"limit":0}`,
	} {
		historySocket.reject(t, "session/history", "{"+byName+","+extra+"}", -32602)
	}
	historySocket.reject(t, "session/history", fmt.Sprintf(`{"sessionRef":{"sessionId":%q}}`, uid), rpcwire.CodeServiceError)

	newFact := func(payload events.Payload) events.SessionEvent {
		t.Helper()
		var itemID string
		if message, ok := payload.(events.AgentMessage); ok {
			itemID = message.MessageID
		}
		event, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), ItemID: itemID, Namespace: "demo", SessionName: "work",
			SessionID: nativeID, Time: time.Now().UTC(),
		}, payload, driver.Source)
		require.NoError(t, err)
		return event
	}
	pending := newFact(events.InteractionRequested{
		Interaction: "pending-approval",
		Request: agent.InteractionRequest{
			Kind: agent.InteractionPermission, Options: []agent.PermissionOption{{OptionID: "allow", Name: "Allow", Kind: agent.PermissionAllow, Scope: agent.PermissionScopeOnce}},
		},
	})
	driver.pending.Store(&pending)
	type observation struct {
		socket observeV7Socket
		id     string
	}
	var observers []observation
	for _, ref := range []string{byName, byNative} {
		socket := openObserveV7Socket(t, server)
		socket.reject(t, "session/subscribe", "{"+ref+`,"pendingInteractions":null}`, -32602)
		ready := decodeObserveResult[subscribedRPC](t, socket.result(t, "session/subscribe", "{"+ref+`,"pendingInteractions":true}`))
		require.NotEmpty(t, ready.SubscriptionID)
		got := readObserveNotification(t, socket, ready.SubscriptionID)
		expectObserveEvent(t, got, pending.EventID, "agent", nativeID)
		observers = append(observers, observation{socket, ready.SubscriptionID})
	}
	awaitHistory := func(last string) {
		t.Helper()
		require.Eventually(t, func() bool {
			watermark, err := history.GetSyncProgress(uid)
			return err == nil && watermark != nil && *watermark == last
		}, 3*time.Second, 5*time.Millisecond)
	}
	newMessage := func(messageID string) events.SessionEvent {
		t.Helper()
		return newFact(events.AgentMessage{MessageID: messageID, Content: []events.ContentBlock{events.Text(messageID)}})
	}
	first, second := newMessage("first"), newMessage("second")
	for _, event := range []events.SessionEvent{first, second} {
		require.NoError(t, driver.Pipe.Send(t.Context(), event))
		for _, observer := range observers {
			expectObserveEvent(t, readObserveNotification(t, observer.socket, observer.id), event.EventID, "agent", nativeID)
		}
	}
	awaitHistory(second.EventID)

	type historyPage struct {
		Events        []observeV7Event `json:"events"`
		Next          string           `json:"next"`
		SyncedEventID *string          `json:"syncedEventId"`
		ResumeAfter   string           `json:"resumeAfter"`
	}
	cursorWithoutUID := func(token string) {
		t.Helper()
		require.NotEmpty(t, token)
		decoded, err := base64.RawURLEncoding.DecodeString(token)
		require.NoError(t, err)
		require.NotContains(t, string(decoded), uid)
	}
	desc := decodeObserveResult[historyPage](t, historySocket.result(t, "session/history", "{"+byName+`,"query":{"types":["agent.message"],"order":"desc"},"page":{"limit":1}}`))
	require.Len(t, desc.Events, 1)
	expectObserveEvent(t, desc.Events[0], second.EventID, "agent", nativeID)
	require.Equal(t, &second.EventID, desc.SyncedEventID)
	cursorWithoutUID(desc.Next)
	cursorWithoutUID(desc.ResumeAfter)
	legacy, err := api.ListHistoryEvents(internal, store.HistoryQuery{Order: store.HistoryOrderDesc, Limit: 1})
	require.NoError(t, err)
	historySocket.reject(t, "session/history", fmt.Sprintf(`{%s,"query":{"order":"desc"},"page":{"after":%q}}`, byNative, legacy.Next), rpcwire.CodeServiceError)
	for _, query := range []string{`{"types":["agent.message"],"order":"asc"}`, `{"order":"desc"}`} {
		historySocket.reject(t, "session/history", fmt.Sprintf(`{%s,"query":%s,"page":{"after":%q}}`, byNative, query, desc.Next), rpcwire.CodeServiceError)
	}
	olderRaw := historySocket.result(t, "session/history", fmt.Sprintf(`{%s,"query":{"types":["agent.message","agent.message"],"order":"desc"},"page":{"after":%q}}`, byNative, desc.Next))
	older := decodeObserveResult[historyPage](t, olderRaw)
	require.Len(t, older.Events, 1)
	expectObserveEvent(t, older.Events[0], first.EventID, "agent", nativeID)
	require.NotContains(t, string(olderRaw), `"next"`)
	require.NotContains(t, string(olderRaw), `"resumeAfter"`)
	require.NoError(t, historySocket.Close())

	_, err = api.CloseSession(t.Context(), internal)
	require.NoError(t, err)
	saved, err := meta.GetSession(internal)
	require.NoError(t, err)
	nextRuntime, err := meta.GetRuntime("next-agent")
	require.NoError(t, err)
	saved.Recovery.Previous = map[string]resource.SessionTarget{
		"agent": {NativeID: nativeID, Spec: saved.Spec.SessionSpec, RuntimeUID: saved.Recovery.RuntimeUID, ReleaseConfirmed: true},
	}
	saved.Recovery.Route++
	saved.Recovery.RuntimeUID = nextRuntime.Metadata.UID
	saved.Spec.RuntimeRef, saved.Status.NativeID = "next-agent", "rebound-native"
	_, err = meta.UpdateSession(saved)
	require.NoError(t, err)

	broadcast, err := api.EventBroadcast(resource.SessionRef{NativeID: "rebound-native"})
	require.NoError(t, err)
	rebound := newMessage("rebound")
	rebound.SessionID = uid
	rebound.Agent = &events.AgentOrigin{RuntimeName: "next-agent", SessionID: "rebound-native"}
	rebound.Replay = &events.ReplaySource{LoadID: "fixture-load", NativeRecordID: "fixture-record"}
	_, err = history.Append(uid, []events.SessionEvent{rebound})
	require.NoError(t, err)
	require.NoError(t, broadcast.Publish(rebound))
	for _, observer := range observers {
		got := readObserveNotification(t, observer.socket, observer.id)
		expectObserveEvent(t, got, rebound.EventID, "next-agent", "rebound-native")
		require.Empty(t, got.Replay)
	}
	awaitHistory(rebound.EventID)

	reconnected := openObserveV7Socket(t, server)
	reconnected.reject(t, "session/history", "{"+byNative+"}", rpcwire.CodeServiceError)
	other := seedObservedSession(t, meta, "other", false, false)
	reconnected.reject(t, "session/history", fmt.Sprintf(`{"sessionRef":{"sessionId":%q},"query":{"types":["agent.message"],"order":"asc"},"page":{"after":%q}}`, other.Status.NativeID, desc.ResumeAfter), rpcwire.CodeServiceError)
	catchup := decodeObserveResult[historyPage](t, reconnected.result(t, "session/history", fmt.Sprintf(`{"sessionRef":{"sessionId":"rebound-native"},"query":{"types":["agent.message"],"order":"asc"},"page":{"after":%q}}`, desc.ResumeAfter)))
	require.Len(t, catchup.Events, 1)
	expectObserveEvent(t, catchup.Events[0], rebound.EventID, "next-agent", "rebound-native")
	require.Empty(t, catchup.Events[0].Replay)
	cursorWithoutUID(catchup.ResumeAfter)
	asc := decodeObserveResult[historyPage](t, reconnected.result(t, "session/history", "{"+byName+`,"query":{"order":"asc"},"page":{"limit":1}}`))
	require.Len(t, asc.Events, 1)
	expectObserveEvent(t, asc.Events[0], first.EventID, "agent", nativeID)
	cursorWithoutUID(asc.Next)
	remaining := decodeObserveResult[historyPage](t, reconnected.result(t, "session/history", fmt.Sprintf(`{%s,"query":{"order":"asc"},"page":{"after":%q}}`, byName, asc.Next)))
	require.Len(t, remaining.Events, 2)
	expectObserveEvent(t, remaining.Events[0], second.EventID, "agent", nativeID)
	expectObserveEvent(t, remaining.Events[1], rebound.EventID, "next-agent", "rebound-native")

	olderFormat := make([]events.SessionEvent, 101)
	for index := range olderFormat {
		row := newMessage(fmt.Sprintf("legacy-format-%03d", index))
		row.SessionID = uid
		olderFormat[index] = row
	}
	_, err = history.Append(uid, olderFormat)
	require.NoError(t, err)
	awaitHistory(olderFormat[len(olderFormat)-1].EventID)
	defaultPage := decodeObserveResult[historyPage](t, reconnected.result(t, "session/history", "{"+byName+"}"))
	require.Len(t, defaultPage.Events, 100)
	require.Equal(t, olderFormat[0].EventID, defaultPage.Events[3].EventID)
	require.Zero(t, defaultPage.Events[3].Agent)
	require.Empty(t, defaultPage.ResumeAfter)
	cursorWithoutUID(defaultPage.Next)

	canceled := observers[0]
	unsubscribe := fmt.Sprintf(`{"subscriptionId":%q}`, canceled.id)
	unsubscribeID := canceled.socket.send(t, "session/unsubscribe", unsubscribe)
	assertClosed := func(observer observation) {
		t.Helper()
		closed := observer.socket.read(t)
		require.Equal(t, "subscription/closed", closed.Method)
		require.Empty(t, closed.ID)
		require.JSONEq(t, fmt.Sprintf(`{"subscriptionId":%q}`, observer.id), string(closed.Params))
	}
	assertClosed(canceled)
	response := canceled.socket.read(t)
	require.Equal(t, unsubscribeID, response.ID)
	require.Equal(t, "null", string(response.Result))
	require.Equal(t, "null", string(canceled.socket.result(t, "session/unsubscribe", unsubscribe)))
	require.NoError(t, api.Shutdown(t.Context()))
	assertClosed(observers[1])
}
