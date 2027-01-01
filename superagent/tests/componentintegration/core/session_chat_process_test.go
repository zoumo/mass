package core_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	"github.com/zoumo/mass/massd/pkg/service"
	massstore "github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	historyfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func chatFixtureTarget(binding sessionpkg.SessionBinding) map[string]any {
	return map[string]any{"namespace": binding.Namespace, "name": binding.Name, "sessionId": binding.SessionID, "bindingGeneration": binding.Generation}
}

func TestCurrentSessionChatBoundary(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.Mu.Lock()
	boundary.Driver.Answer = func(ref string, answer any) (runtime.Acceptance, error) {
		if value, ok := answer.(map[string]any); ref == "fixture-permission" && ok && value["optionId"] == "allow-once" {
			return runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}, nil
		}
		return runtime.Acceptance{}, errors.New("unexpected interaction answer")
	}
	boundary.Driver.Mu.Unlock()
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	msg := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("session-chat", "session-chat"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("session-chat", f.Dir, msg))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)

	create := corefixture.TicketInput(f.Dir, "session-chat")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	worker := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, worker.StartEventID, "sent")

	path := func(binding sessionpkg.SessionBinding) string {
		return "/apis/core/v1/session-bindings/" + binding.ID + "/chat"
	}
	answer := map[string]any{"action": "answer", "interaction": "fixture-permission", "answer": map[string]string{"optionId": "allow-once"}}
	for _, binding := range []sessionpkg.SessionBinding{issue, worker} {
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path(binding)+"/history", "", nil)
		require.Equal(t, http.StatusOK, status, string(data))
		answer["target"] = chatFixtureTarget(binding)
		status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(binding), "", answer)
		require.Equal(t, http.StatusOK, status, string(data))
		require.Contains(t, string(data), `"interaction":"fixture-permission"`)
	}
	status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, path(router)+"/history?order=desc", "", nil)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(issue), "", map[string]any{"action": "unknown", "target": chatFixtureTarget(issue)})
	errorCode(t, status, data, http.StatusBadRequest, "invalid_argument")

	for _, check := range []struct {
		origin, contentType string
		status              int
	}{
		{"https://foreign.example.test", "application/json", http.StatusForbidden},
		{"", "text/plain", http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.Endpoint+path(issue), bytes.NewBufferString(`{"action":"prompt","text":"ignore this"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", check.contentType)
		if check.origin != "" {
			req.Header.Set("Origin", check.origin)
		}
		resp, err := (&http.Client{Timeout: time.Second}).Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, check.status, resp.StatusCode)
	}

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.sessionUid','other-uid') WHERE id=?`, issue.ID)
	require.ErrorContains(t, err, "binding identity is immutable")
	ticket := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+worker.OwnerID)
	corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "cancel_ticket", corefixture.TicketLifecycle("retire-session-chat", ticket))
	status, data = corefixture.Request(t, http.MethodGet, p.Endpoint, path(worker)+"/history?order=desc", "", nil)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, path(worker), "", answer)
	errorCode(t, status, data, http.StatusNotFound, "not_found")
}

func TestCurrentSessionChatReissuesOriginalPendingInteraction(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	fixture, _ := corefixture.EventFixture(t, boundary.URL)
	process := fixture.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.ConversationInput("chat-reissue", "chat-reissue"))
	route := corefixture.Decide(t, process, corefixture.RoleToken(t, fixture, router), corefixture.NewRoute("chat-reissue", fixture.Dir, message))
	binding := corefixture.WaitBinding(t, process, "issue", route.Targets[0].IssueID, "ready")
	path := "/apis/core/v1/session-bindings/" + binding.ID
	nativeID := boundary.NativeID(t, binding.SessionID)
	boundary.Driver.Mu.Lock()
	source := boundary.Driver.Sources[nativeID]
	boundary.Driver.Mu.Unlock()
	base := events.EventBase{
		EventID: uuid.NewString(), Time: time.Now().UTC(),
		Namespace: binding.Namespace, SessionName: binding.Name, SessionID: nativeID,
	}
	request, err := events.NewEvent(base, events.InteractionRequested{
		Interaction: "original-approval", Request: events.InteractionRequest{
			Kind: events.InteractionPermission,
			Options: []events.PermissionOption{{
				OptionID: "allow", Name: "Allow", Kind: events.PermissionAllow, Scope: events.PermissionScopeOnce,
			}},
		},
	}, source)
	require.NoError(t, err)
	ordinary, err := client.New(boundary.URL, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	defer ordinary.Close()
	observer, err := ordinary.Subscribe(t.Context(), resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
	require.NoError(t, err)
	require.NoError(t, boundary.Driver.RequestInteraction(t.Context(), request))
	wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	observed, err := observer.Next(wait)
	cancel()
	require.NoError(t, err)
	require.Equal(t, request.EventID, observed.EventID)
	require.NoError(t, observer.Close())

	type frame struct {
		Kind  string
		Event json.RawMessage
	}
	read := func(stream *json.Decoder) frame {
		t.Helper()
		var next frame
		require.NoError(t, stream.Decode(&next))
		return next
	}
	open := func(suffix string) (*json.Decoder, func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, process.Endpoint+path+suffix, http.NoBody)
		require.NoError(t, err)
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = response.Body.Close() })
		require.Equal(t, http.StatusOK, response.StatusCode)
		stream := json.NewDecoder(response.Body)
		require.Equal(t, "connected", read(stream).Kind)
		return stream, func() {
			require.NoError(t, response.Body.Close())
			cancel()
		}
	}
	readRequest := func(stream *json.Decoder) {
		t.Helper()
		next := read(stream)
		require.Equal(t, "event", next.Kind)
		var event chatHTTPEvent
		require.NoError(t, json.Unmarshal(next.Event, &event))
		require.Equal(t, request.EventID, event.EventID)
		require.Equal(t, request.ItemID, event.ItemID)
		require.Equal(t, request.Type(), event.Type)
		require.JSONEq(t, encodeChatPayload(t, request.Payload()), string(event.Payload))
	}
	stream, closeStream := open("/chat/live")
	readRequest(stream)
	closeStream()
	preview, closePreview := open("/live")
	stream, closeStream = open("/chat/live")
	readRequest(stream)

	code, body := corefixture.Request(t, http.MethodPost, process.Endpoint, path+"/chat", "", map[string]any{
		"action": "answer", "interaction": "original-approval", "target": chatFixtureTarget(binding),
		"answer": map[string]any{"outcome": "selected", "optionId": "allow"},
	})
	require.Equal(t, http.StatusOK, code, string(body))
	closed := read(stream)
	require.Contains(t, string(closed.Event), `"type":"session.interaction_closed"`)
	require.Contains(t, string(closed.Event), `"interaction":"original-approval"`)
	require.Contains(t, string(read(preview).Event), `"type":"session.interaction_closed"`)
	closeStream()

	stream, closeStream = open("/chat/live")
	defer closeStream()
	base.EventID = uuid.NewString()
	base.ItemID = uuid.NewString()
	marker, err := events.NewEvent(base, events.MessageChunk{
		MessageID: "marker", Content: []events.ContentBlock{events.Text("after settlement")},
	}, source)
	require.NoError(t, err)
	require.NoError(t, boundary.Driver.Pipe.Send(t.Context(), marker))
	require.Contains(t, string(read(stream).Event), marker.EventID)
	previewEvent := string(read(preview).Event)
	require.Contains(t, previewEvent, marker.EventID)
	require.Contains(t, previewEvent, `"messageId":"marker"`)
	closePreview()

	historyBase := base
	historyBase.SessionID = binding.SessionID
	historyBase.EventID = uuid.NewString()
	historyBase.ItemID = uuid.NewString()
	persisted, err := events.NewEvent(historyBase, events.AgentMessage(events.MessagePayload{
		MessageID: "stored-message", Content: []events.ContentBlock{events.Text("stored history")},
	}), events.Source{})
	require.NoError(t, err)
	boundary.AppendHistory(t, binding.SessionID, []events.SessionEvent{persisted})
	historyfixture.AwaitHistory(t, persisted.EventID, func(page *massstore.HistoryPage) error {
		var readErr error
		*page, readErr = boundary.Svc.ListHistoryEvents(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name}, massstore.HistoryQuery{Limit: 1})
		return readErr
	})
	code, body = corefixture.Request(t, http.MethodGet, process.Endpoint, path+"/chat/history", "", nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var history chatHTTPHistory
	require.NoError(t, json.Unmarshal(body, &history))
	require.True(t, slices.ContainsFunc(history.Events, func(event chatHTTPEvent) bool {
		return event.EventID == persisted.EventID
	}), "history must still contain persisted events")
	for _, event := range history.Events {
		require.NotEqual(t, request.EventID, event.EventID)
		require.NotEqual(t, request.Type(), event.Type)
	}

	db, err := sql.Open("sqlite", filepath.Join(fixture.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET state='revoked',body=json_set(body,'$.state','revoked','$.retiredAt','then','$.retiredReason','replaced') WHERE id=?`, binding.ID)
	require.NoError(t, err)
	base.EventID = uuid.NewString()
	base.ItemID = ""
	next := request.Payload().(events.InteractionRequested)
	next.Interaction = "after-binding-change"
	lateRequest, err := events.NewEvent(base, next, source)
	require.NoError(t, err)
	require.NoError(t, boundary.Driver.RequestInteraction(t.Context(), lateRequest))
	var frameAfterChange frame
	require.ErrorIs(t, stream.Decode(&frameAfterChange), io.EOF, "the changed binding must close before forwarding the request")
}

func TestReadOnlyRouterPreviewDuringIdentityCheck(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		businessBurst  bool
		changeIdentity bool
	}{
		{name: "native burst preserves business"},
		{name: "business burst exhausts queue", businessBurst: true},
		{name: "changed identity rejects stream", changeIdentity: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate := &previewStartupGate{
				API: boundary.Svc, entered: make(chan struct{}), release: make(chan struct{}),
				done: ctx.Done(), changeIdentity: scenario.changeIdentity,
			}
			transportServer, err := transport.New(gate, transport.Options{FixtureV7Methods: true, WriteTimeout: time.Second, ServerVersion: "preview-startup-boundary"})
			require.NoError(t, err)
			server := httptest.NewServer(transportServer)
			t.Cleanup(func() {
				transportServer.Shutdown()
				server.Close()
			})
			endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
			burstEnd := uuid.NewString()
			forwarded := make(chan struct{}, 1)
			proxy := corefixture.ObserveRPCNotifications(t, endpoint, func(method string, params json.RawMessage) {
				if method == "session/event" && bytes.Contains(params, []byte(burstEnd)) {
					select {
					case forwarded <- struct{}{}:
					default:
					}
				}
			})
			fixture, _ := corefixture.EventFixture(t, proxy)
			process := fixture.Start()
			router := corefixture.WaitBinding(t, process, "router", "", "ready")
			ref := resource.SessionRef{Namespace: router.Namespace, Name: router.Name}

			wait, finish := context.WithTimeout(ctx, 10*time.Second)
			defer finish()
			public, err := client.New(boundary.URL, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 64})
			require.NoError(t, err)
			defer public.Close()
			observer, err := public.Subscribe(wait, ref)
			require.NoError(t, err)
			defer observer.Close()

			query := url.Values{"view": {"workspace"}, "sessionId": {router.SessionID}, "namespace": {router.Namespace}, "name": {router.Name}, "bindingGeneration": {strconv.Itoa(router.Generation)}}
			path := "/apis/core/v1/session-bindings/" + router.ID + "/live?" + query.Encode()
			req, err := http.NewRequestWithContext(wait, http.MethodGet, process.Endpoint+path, http.NoBody)
			require.NoError(t, err)
			response, httpErr := make(chan *http.Response), make(chan error, 1)
			go func() {
				reply, err := http.DefaultClient.Do(req)
				if err != nil {
					httpErr <- err
					return
				}
				select {
				case response <- reply:
				case <-wait.Done():
					_ = reply.Body.Close()
				}
			}()

			select {
			case <-gate.entered:
			case err := <-httpErr:
				t.Fatal(err)
			case <-wait.Done():
				t.Fatal("Core did not reach the post-subscribe identity check")
			}

			nativeID := boundary.NativeID(t, router.SessionID)
			boundary.Driver.Mu.Lock()
			source := boundary.Driver.Sources[nativeID]
			boundary.Driver.Mu.Unlock()
			decodeNative := func(raw json.RawMessage) any {
				t.Helper()
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				var value any
				require.NoError(t, decoder.Decode(&value))
				return value
			}
			send := func(id string, payload events.Payload, native *agent.NativeEvent) {
				t.Helper()
				base := events.EventBase{
					EventID: id, Time: time.Now().UTC(), Native: native,
					Namespace: router.Namespace, SessionName: router.Name, SessionID: nativeID,
				}
				if _, ok := payload.(events.MessageChunk); ok {
					base.ItemID = uuid.NewString()
				}
				event, err := events.NewEvent(base, payload, source)
				require.NoError(t, err)
				require.NoError(t, boundary.Driver.Pipe.Send(wait, event))
				seen, err := observer.Next(wait)
				require.NoError(t, err)
				require.Equal(t, event.EventID, seen.EventID)
				require.Equal(t, event.Type(), seen.Type())
				if native == nil {
					require.Nil(t, seen.Native)
					return
				}
				require.NotNil(t, seen.Native)
				require.Equal(t, native.AgentType, seen.Native.AgentType)
				require.Equal(t, decodeNative(native.Raw), decodeNative(seen.Native.Raw))
			}

			raw := &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(`{"method":"fixture:hidden","extra":[null,900719925474099312345]}`)}
			const capacity = 32
			burst := make([]string, capacity+1)
			chunk := events.MessageChunk{MessageID: "unfinished", Content: []events.ContentBlock{events.Text("Still working")}}
			for i := range burst {
				burst[i] = uuid.NewString()
				if i == capacity {
					burst[i] = burstEnd
				}
				if scenario.businessBurst {
					send(burst[i], chunk, raw)
				} else {
					send(burst[i], events.NativeEventPayload{Reason: agent.NativeEventConsumed}, raw)
				}
			}
			select {
			case <-forwarded:
			case <-wait.Done():
				t.Fatal("the proxy did not forward all 33 frames during the identity check")
			}
			firstPreviewID := uuid.NewString()
			if !scenario.businessBurst {
				send(firstPreviewID, chunk, raw)
			}
			// Give Core's WebSocket reader time to process the forwarded burst
			// while the preview handler is still waiting for the identity reply.
			time.Sleep(100 * time.Millisecond)
			close(gate.release)

			var reply *http.Response
			select {
			case reply = <-response:
			case err := <-httpErr:
				t.Fatal(err)
			case <-wait.Done():
				t.Fatal("Core did not finish the identity check")
			}
			defer reply.Body.Close()
			if scenario.changeIdentity {
				body, err := io.ReadAll(reply.Body)
				require.NoError(t, err)
				errorCode(t, reply.StatusCode, body, http.StatusServiceUnavailable, "unavailable")
				require.Contains(t, string(body), "MASS Session identity does not match the binding")
				require.NotContains(t, string(body), "connected")
				return
			}

			require.Equal(t, http.StatusOK, reply.StatusCode)
			decoder := json.NewDecoder(reply.Body)
			read := func(kind, id, text string) {
				t.Helper()
				var line json.RawMessage
				require.NoError(t, decoder.Decode(&line), "expected %s for %s after the identity check", kind, id)
				require.NotContains(t, string(line), `"native"`)
				var frame struct {
					Kind  string
					Event struct{ ID, Text string }
				}
				require.NoError(t, json.Unmarshal(line, &frame))
				require.Equal(t, kind, frame.Kind)
				require.Equal(t, id, frame.Event.ID)
				require.Equal(t, text, frame.Event.Text)
			}
			read("connected", "", "")
			if scenario.businessBurst {
				for _, id := range burst[:capacity] {
					read("preview", id, "Still working")
				}
				require.ErrorIs(t, decoder.Decode(new(json.RawMessage)), io.EOF, "business events still exhaust the preview queue")
				return
			}
			read("preview", firstPreviewID, "Still working")
			marker := uuid.NewString()
			send(marker, events.StateUpdate{State: events.Running}, nil)
			read("preview", marker, "running")
		})
	}
}

type previewStartupGate struct {
	transport.API
	armed          atomic.Bool
	entered        chan struct{}
	release        chan struct{}
	done           <-chan struct{}
	changeIdentity bool
}

func (gate *previewStartupGate) SubscribeEvents(ref resource.SessionRef) (*service.Subscription, error) {
	sub, err := gate.API.SubscribeEvents(ref)
	if err == nil {
		gate.armed.Store(true)
	}
	return sub, err
}

func (gate *previewStartupGate) GetSession(ref resource.SessionRef) (resource.Session, error) {
	pause := gate.armed.CompareAndSwap(true, false)
	if pause {
		close(gate.entered)
		select {
		case <-gate.release:
		case <-gate.done:
		}
	}
	session, err := gate.API.GetSession(ref)
	if pause && gate.changeIdentity {
		session.Status.NativeID = "replacement-native-id"
	}
	return session, err
}

func TestCurrentSessionChatReissuesPendingBurstDuringStartup(t *testing.T) {
	checkSessionChatStartup(t, sessionChatStartupScenario{pending: true})
}

func TestCurrentSessionChatDeliversRealtimeBurstDuringStartup(t *testing.T) {
	checkSessionChatStartup(t, sessionChatStartupScenario{})
}

func TestCurrentSessionChatRejectsBindingChangedDuringStartup(t *testing.T) {
	checkSessionChatStartup(t, sessionChatStartupScenario{changeBinding: true})
}

type sessionChatStartupScenario struct {
	pending       bool
	changeBinding bool
}

func checkSessionChatStartup(t *testing.T, scenario sessionChatStartupScenario) {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate := &sessionChatStartupGate{
		API: boundary.Svc, entered: make(chan struct{}), release: make(chan struct{}), done: ctx.Done(),
	}
	transportServer, err := transport.New(gate, transport.Options{FixtureV7Methods: true, WriteTimeout: time.Second, ServerVersion: "chat-startup-boundary"})
	require.NoError(t, err)
	server := httptest.NewServer(transportServer)
	t.Cleanup(func() {
		transportServer.Shutdown()
		server.Close()
	})
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
	lastEventID := uuid.NewString()
	lastDelivered := make(chan struct{}, 1)
	proxy := corefixture.ObserveRPCNotifications(t, endpoint, func(method string, params json.RawMessage) {
		if method != "session/event" {
			return
		}
		var notification struct {
			Event struct{ EventID string }
		}
		if json.Unmarshal(params, &notification) == nil && notification.Event.EventID == lastEventID {
			select {
			case lastDelivered <- struct{}{}:
			default:
			}
		}
	})
	fixture, _ := corefixture.EventFixture(t, proxy)
	process := fixture.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.ConversationInput("chat-startup", "chat-startup"))
	route := corefixture.Decide(t, process, corefixture.RoleToken(t, fixture, router), corefixture.NewRoute("chat-startup", fixture.Dir, message))
	binding := corefixture.WaitBinding(t, process, "issue", route.Targets[0].IssueID, "ready")
	// Finish the initial dispatch before arming the GetSession gate for Chat.
	corefixture.WaitDelivered(t, process, message.MessageID, "issue", binding.OwnerID)
	key := binding.Namespace + "/" + binding.Name
	gate.target.Store(&key)

	nativeID := boundary.NativeID(t, binding.SessionID)
	boundary.Driver.Mu.Lock()
	source := boundary.Driver.Sources[nativeID]
	boundary.Driver.Mu.Unlock()
	const burst = 33
	wait, finish := context.WithTimeout(ctx, 5*time.Second)
	defer finish()
	want := make([]events.SessionEvent, 0, burst)
	for index := range burst {
		id := fmt.Sprintf("startup-event-%d", index)
		eventID := uuid.NewString()
		if index == burst-1 {
			eventID = lastEventID
		}
		var payload events.Payload = events.MessageChunk{
			MessageID: id, Content: []events.ContentBlock{events.Text("during startup")},
		}
		itemID := uuid.NewString()
		if scenario.pending {
			itemID = ""
			payload = events.InteractionRequested{
				Interaction: events.InteractionRef(id), Request: events.InteractionRequest{
					Kind: events.InteractionPermission,
					Options: []events.PermissionOption{{
						OptionID: "allow", Name: "Allow", Kind: events.PermissionAllow, Scope: events.PermissionScopeOnce,
					}},
				},
			}
		}
		event, err := events.NewEvent(events.EventBase{
			EventID: eventID, ItemID: itemID, Time: time.Now().UTC(),
			Namespace: binding.Namespace, SessionName: binding.Name, SessionID: nativeID,
		}, payload, source)
		require.NoError(t, err)
		want = append(want, event)
	}
	if scenario.pending {
		ordinary, err := client.New(endpoint, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: burst})
		require.NoError(t, err)
		defer ordinary.Close()
		observer, err := ordinary.Subscribe(wait, resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
		require.NoError(t, err)
		for _, event := range want {
			require.NoError(t, boundary.Driver.RequestInteraction(wait, event))
			seen, err := observer.Next(wait)
			require.NoError(t, err)
			require.Equal(t, event.EventID, seen.EventID)
		}
		require.NoError(t, observer.Close())
	}

	path := "/apis/core/v1/session-bindings/" + binding.ID + "/chat/live"
	request, err := http.NewRequestWithContext(wait, http.MethodGet, process.Endpoint+path, http.NoBody)
	require.NoError(t, err)
	type chatResponse struct {
		response *http.Response
		err      error
	}
	httpResult := make(chan chatResponse)
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, err := http.DefaultClient.Do(request)
		select {
		case httpResult <- chatResponse{response: response, err: err}:
		case <-wait.Done():
			if response != nil {
				_ = response.Body.Close()
			}
		}
	}()
	defer func() {
		finish()
		<-requestDone
	}()
	select {
	case <-gate.entered:
	case <-wait.Done():
		t.Fatal("Core did not reach the post-subscribe state check")
	}
	if !scenario.pending {
		for _, event := range want {
			require.NoError(t, boundary.Driver.Pipe.Send(wait, event))
		}
	}
	select {
	case <-lastDelivered:
	case <-wait.Done():
		t.Fatal("peer did not forward the full burst before the state check was released")
	}
	if scenario.changeBinding {
		db, err := sql.Open("sqlite", filepath.Join(fixture.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
		require.NoError(t, err)
		defer db.Close()
		update, err := db.ExecContext(wait, `UPDATE session_bindings SET state='revoked',body=json_set(body,'$.state','revoked','$.retiredAt','then','$.retiredReason','replaced') WHERE id=?`, binding.ID)
		require.NoError(t, err)
		rows, err := update.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, rows)
	}
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		close(gate.release)
	case <-wait.Done():
		t.Fatal("state check exceeded the test deadline")
	}
	var result chatResponse
	select {
	case result = <-httpResult:
	case <-wait.Done():
		t.Fatal("Core did not finish the chat startup")
	}
	require.NoError(t, result.err)
	response := result.response
	defer response.Body.Close()
	if scenario.changeBinding {
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		errorCode(t, response.StatusCode, body, http.StatusNotFound, "not_found")
		require.NotContains(t, response.Header.Get("Content-Type"), "application/x-ndjson")
		require.NotContains(t, string(body), want[0].EventID)
		require.NotContains(t, string(body), `"kind":"connected"`)
		sub := gate.subscription.Load()
		require.NotNil(t, sub)
		select {
		case _, open := <-sub.Events():
			require.False(t, open, "Core must release the subscription for the changed binding")
		case <-wait.Done():
			t.Fatal("Core did not release the rejected chat subscription")
		}
		require.NoError(t, sub.Err())
		return
	}
	require.Equal(t, http.StatusOK, response.StatusCode)

	stream := json.NewDecoder(response.Body)
	type frame struct {
		Kind  string
		Event chatHTTPEvent
	}
	var first frame
	require.NoError(t, stream.Decode(&first))
	require.Equal(t, "connected", first.Kind)
	for index, expected := range want {
		var next frame
		require.NoError(t, stream.Decode(&next), "startup event %d of %d", index+1, len(want))
		require.Equal(t, "event", next.Kind)
		require.Equal(t, expected.EventID, next.Event.EventID)
		require.Equal(t, expected.Type(), next.Event.Type)
		require.JSONEq(t, encodeChatPayload(t, expected.Payload()), string(next.Event.Payload))
	}
	markerBase := want[0].EventBase
	markerBase.EventID = uuid.NewString()
	markerBase.ItemID = uuid.NewString()
	marker, err := events.NewEvent(markerBase, events.MessageChunk{
		MessageID: "marker", Content: []events.ContentBlock{events.Text("after startup")},
	}, source)
	require.NoError(t, err)
	require.NoError(t, boundary.Driver.Pipe.Send(wait, marker))
	var next frame
	require.NoError(t, stream.Decode(&next))
	require.Equal(t, "event", next.Kind)
	require.Equal(t, marker.EventID, next.Event.EventID)
}

type chatHTTPEvent struct {
	EventID    string
	ItemID     string
	Type       string
	SessionRef struct{ Namespace, Name string }
	Payload    json.RawMessage
}

type chatHTTPHistory struct {
	Events []chatHTTPEvent
	Next   string
}

func encodeChatPayload(t *testing.T, value events.Payload) string {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err)
	return string(body)
}

type sessionChatStartupGate struct {
	transport.API
	target       atomic.Pointer[string]
	subscription atomic.Pointer[service.ChatSubscription]
	armed        atomic.Bool
	entered      chan struct{}
	release      chan struct{}
	done         <-chan struct{}
}

func (gate *sessionChatStartupGate) SubscribeChatEvents(ref resource.SessionRef) (*service.ChatSubscription, error) {
	sub, err := gate.API.SubscribeChatEvents(ref)
	if target := gate.target.Load(); err == nil && target != nil && ref.Namespace+"/"+ref.Name == *target {
		gate.subscription.Store(sub)
		gate.armed.Store(true)
	}
	return sub, err
}

func (gate *sessionChatStartupGate) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if target := gate.target.Load(); target != nil && ref.Namespace+"/"+ref.Name == *target && gate.armed.CompareAndSwap(true, false) {
		close(gate.entered)
		select {
		case <-gate.release:
		case <-gate.done:
		}
	}
	return gate.API.GetSession(ref)
}

func TestSessionHistoryOrderThroughMASS(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	historyAPI := &sessionHistoryFaultAPI{API: boundary.Svc}
	transportServer, err := transport.New(historyAPI, transport.Options{FixtureV7Methods: true, WriteTimeout: time.Second, ServerVersion: "controlled-history-boundary"})
	require.NoError(t, err)
	server := httptest.NewServer(transportServer)
	t.Cleanup(func() {
		transportServer.Shutdown()
		server.Close()
	})
	f, _ := corefixture.EventFixture(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc")
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	msg := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("history-order", "history-order"))
	route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("history-order", f.Dir, msg))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, msg.MessageID, "issue", issue.OwnerID)

	for _, scenario := range []struct {
		name    string
		binding sessionpkg.SessionBinding
		limit   int
	}{
		{"chat", issue, 100},
		{"workspace", router, 50},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			binding := scenario.binding
			appendHistory := func(count int) []string {
				t.Helper()
				ids := make([]string, 0, count)
				batch := make([]events.SessionEvent, 0, count)
				for index := range count {
					id := uuid.NewString()
					ids = append(ids, id)
					payload := events.AgentMessage(events.MessagePayload{
						MessageID: id,
						Content:   []events.ContentBlock{events.Text(fmt.Sprintf("stored event %d", index))},
					})
					event, err := events.NewEvent(events.EventBase{
						EventID: id, ItemID: id, Namespace: binding.Namespace, SessionName: binding.Name,
						SessionID: binding.SessionID, Time: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
					}, payload, events.Source{})
					require.NoError(t, err)
					batch = append(batch, event)
				}
				boundary.AppendHistory(t, binding.SessionID, batch)
				// The fixture seeds the authoritative log. Establish the
				// projected snapshot before asserting Core's strict paging.
				ref := resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name}
				historyfixture.AwaitHistory(t, ids[len(ids)-1], func(page *massstore.HistoryPage) error {
					var err error
					*page, err = boundary.Svc.ListHistoryEvents(ref, massstore.HistoryQuery{Limit: 1})
					return err
				})
				return ids
			}

			path := "/apis/core/v1/session-bindings/" + binding.ID
			query := make(url.Values)
			if scenario.name == "chat" {
				path += "/chat"
			} else {
				query.Set("view", "workspace")
				query.Set("sessionId", binding.SessionID)
				query.Set("namespace", binding.Namespace)
				query.Set("name", binding.Name)
				query.Set("bindingGeneration", strconv.Itoa(binding.Generation))
			}
			path += "/history"
			request := func(order, cursor string) (int, []byte) {
				t.Helper()
				query.Set("order", order)
				query.Set("cursor", cursor)
				return corefixture.Request(t, http.MethodGet, p.Endpoint, path+"?"+query.Encode(), "", nil)
			}
			read := func(order, cursor string, statusCode int) (ids []string, next, resumeAfter string) {
				t.Helper()
				status, data := request(order, cursor)
				require.Equal(t, statusCode, status, string(data))
				if status != http.StatusOK {
					return nil, "", ""
				}
				var response struct {
					Next        string
					NextCursor  string
					ResumeAfter string
					Events      []struct {
						ID, EventID string
						Payload     json.RawMessage
					}
				}
				require.NoError(t, json.Unmarshal(data, &response))
				ids = make([]string, 0, len(response.Events))
				for _, event := range response.Events {
					if scenario.name == "chat" {
						require.NotEmpty(t, event.Payload)
						ids = append(ids, event.EventID)
					} else {
						require.Empty(t, event.Payload)
						ids = append(ids, event.ID)
					}
				}
				return ids, response.Next + response.NextCursor, response.ResumeAfter
			}
			readFailure := func(order, cursor string, wantStatus int, code string, retryable bool) {
				t.Helper()
				status, data := request(order, cursor)
				errorCode(t, status, data, wantStatus, code)
				var failure struct {
					Error struct{ Retryable *bool }
				}
				require.NoError(t, json.Unmarshal(data, &failure))
				require.NotNil(t, failure.Error.Retryable)
				require.Equal(t, retryable, *failure.Error.Retryable)
			}

			seed := appendHistory(scenario.limit + 2)
			latest, olderCursor, checkpoint := read("desc", "", http.StatusOK)
			want := slices.Clone(seed[2:])
			slices.Reverse(want)
			require.Equal(t, want, latest)
			require.NotEmpty(t, olderCursor)
			require.NotEmpty(t, checkpoint)
			read("asc", olderCursor, http.StatusBadRequest)
			read("sideways", "", http.StatusBadRequest)
			older, next, olderResume := read("desc", olderCursor, http.StatusOK)
			require.GreaterOrEqual(t, len(older), 2)
			require.Equal(t, []string{seed[1], seed[0]}, older[:2])
			require.Empty(t, next)
			require.Empty(t, olderResume)
			empty, next, emptyResume := read("asc", checkpoint, http.StatusOK)
			require.Empty(t, empty)
			require.Empty(t, next)
			require.NotEmpty(t, emptyResume)

			added := appendHistory(scenario.limit + 1)
			first, next, resume := read("asc", emptyResume, http.StatusOK)
			require.Equal(t, added[:scenario.limit], first)
			require.NotEmpty(t, next)
			require.Equal(t, next, resume)
			tail, next, resume := read("asc", resume, http.StatusOK)
			require.Equal(t, added[scenario.limit:], tail)
			require.Empty(t, next)
			require.NotEqual(t, checkpoint, resume)

			if scenario.name == "workspace" {
				query.Del("view")
				diagnostic, _, diagnosticResume := read("desc", "", http.StatusOK)
				legacy, _, _ := read("", "", http.StatusOK)
				require.Equal(t, legacy, diagnostic)
				require.Empty(t, diagnosticResume)
				query.Set("view", "workspace")
				query.Set("name", "wrong-name")
				readFailure("asc", resume, http.StatusServiceUnavailable, "unavailable", false)
				query.Set("name", binding.Name)
			}

			t.Cleanup(func() { historyAPI.fault.Store(nil) })
			after := resume
			recent := appendHistory(5)
			capacity := &runtime.OperationError{Code: "resource_exhausted", Reason: "history_page_capacity", Message: "Synthetic history capacity limit"}
			historyAPI.fault.Store(&sessionHistoryFault{failure: capacity})
			latest, olderCursor, _ = read("desc", "", http.StatusOK)
			want = append(slices.Clone(added), recent...)
			slices.Reverse(want)
			require.NotEmpty(t, latest)
			require.LessOrEqual(t, len(latest), historyFaultLimit)
			require.Equal(t, want[:len(latest)], latest)
			require.NotEmpty(t, olderCursor)
			older, _, _ = read("desc", olderCursor, http.StatusOK)
			require.NotEmpty(t, older)
			require.LessOrEqual(t, len(older), historyFaultLimit)
			require.Equal(t, want[len(latest):len(latest)+len(older)], older)

			var caughtUp []string
			cursor := after
			for range recent {
				pageIDs, next, resumeAfter := read("asc", cursor, http.StatusOK)
				require.NotEmpty(t, pageIDs)
				require.LessOrEqual(t, len(pageIDs), historyFaultLimit)
				caughtUp = append(caughtUp, pageIDs...)
				require.NotEmpty(t, resumeAfter)
				require.NotEqual(t, cursor, resumeAfter)
				if next == "" {
					break
				}
				require.Equal(t, next, resumeAfter)
				cursor = resumeAfter
			}
			require.Equal(t, recent, caughtUp)

			if scenario.name == "chat" {
				readFailure("", "", http.StatusBadRequest, "resource_exhausted", false)
			} else {
				readFailure("", "", http.StatusServiceUnavailable, "unavailable", true)
				query.Del("view")
				readFailure("desc", "", http.StatusServiceUnavailable, "unavailable", true)
				query.Set("view", "workspace")
			}

			historyAPI.fault.Store(&sessionHistoryFault{failure: &runtime.OperationError{
				Code: "resource_exhausted", Reason: "observer_capacity_exhausted", Message: "Synthetic observer capacity limit",
			}})
			if scenario.name == "chat" {
				readFailure("asc", after, http.StatusBadRequest, "resource_exhausted", false)
			} else {
				readFailure("asc", after, http.StatusServiceUnavailable, "unavailable", true)
			}
			historyAPI.fault.Store(&sessionHistoryFault{failure: &runtime.OperationError{
				Code: "unavailable", Reason: capacity.Reason, Message: "Synthetic history unavailability",
			}})
			readFailure("asc", after, http.StatusServiceUnavailable, "unavailable", true)

			historyAPI.fault.Store(&sessionHistoryFault{failure: capacity, wrongIdentity: true})
			if scenario.name == "chat" {
				readFailure("asc", after, http.StatusConflict, "conflict", false)
			} else {
				readFailure("asc", after, http.StatusServiceUnavailable, "unavailable", false)
				historyAPI.fault.Store(&sessionHistoryFault{wrongIdentity: true})
				query.Del("view")
				readFailure("", "", http.StatusServiceUnavailable, "unavailable", true)
			}
		})
	}
}

const historyFaultLimit = 3

type sessionHistoryFault struct {
	failure       *runtime.OperationError
	wrongIdentity bool
}

type sessionHistoryFaultAPI struct {
	transport.API
	fault atomic.Pointer[sessionHistoryFault]
}

func (api *sessionHistoryFaultAPI) ListHistoryEvents(ref resource.SessionRef, query massstore.HistoryQuery) (massstore.HistoryPage, error) {
	fault := api.fault.Load()
	if fault != nil && fault.failure != nil && query.Limit > historyFaultLimit {
		return massstore.HistoryPage{}, fault.failure
	}
	page, err := api.API.ListHistoryEvents(ref, query)
	if err == nil && fault != nil && fault.wrongIdentity && len(page.Events) > 0 {
		page.Events[0].SessionName += "-wrong"
	}
	return page, err
}
