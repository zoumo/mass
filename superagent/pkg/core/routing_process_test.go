package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/pkg/core"
)

// This is the controlled execution boundary. Core, SQLite, MASS client,
// WebSocket transport and Service remain real; no model or external account runs.
type routeDriver struct {
	pipe          *events.EventPipe
	mu            sync.Mutex
	opens         int
	failOpens     int
	allowResume   bool
	inputs        map[string][]runtime.Input
	injects       map[string]int
	sources       map[string]events.Source
	rejectPrompt  func(string) error
	injectErr     error
	injectReceipt runtime.InjectReceipt
	answer        func(string, any) (runtime.Acceptance, error)
}

func (d *routeDriver) Events() (events.Stream, error) { return d.pipe, nil }
func (*routeDriver) Start(context.Context) (runtime.Capabilities, error) {
	return runtime.Capabilities{"textInput": true}, nil
}

func (d *routeDriver) OpenSession(_ context.Context, a runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opens++
	if d.failOpens > 0 {
		d.failOpens--
		return runtime.DriverSession{}, errors.Join(runtime.Unavailable("fixture_prepare_failure"), runtime.ErrResourcesReleased)
	}
	id, source := a.Namespace+"/"+a.SessionName, events.NewSource()
	d.sources[id] = source
	return runtime.DriverSession{SessionID: id, Source: source, Capabilities: runtime.Capabilities{"textInput": true}}, nil
}

func (d *routeDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.allowResume {
		return runtime.DriverSession{}, errors.New("unexpected resume")
	}
	source := events.NewSource()
	d.sources[id] = source
	return runtime.DriverSession{SessionID: id, Source: source, Capabilities: runtime.Capabilities{"textInput": true}}, nil
}

func (*routeDriver) LoadSession(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return errors.New("unexpected load")
}

func (*routeDriver) CancelHistoryLoad(context.Context, string, string) error {
	return errors.New("unexpected load cancel")
}

func (d *routeDriver) SendPrompt(_ context.Context, id string, input runtime.Input) (runtime.InputReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rejectPrompt != nil {
		if err := d.rejectPrompt(id); err != nil {
			return runtime.InputReceipt{Result: "not_applied", Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
		}
	}
	d.inputs[id] = append(d.inputs[id], input)
	return runtime.InputReceipt{Submission: "start", Result: "applied_new_work", Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}, nil
}

func (d *routeDriver) Inject(_ context.Context, id string, input runtime.Input) (runtime.InjectReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inputs[id] = append(d.inputs[id], input)
	d.injects[id]++
	return d.injectReceipt, d.injectErr
}

func (*routeDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *routeDriver) AnswerInteraction(_ context.Context, _, ref string, answer any) (runtime.Acceptance, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.answer != nil {
		return d.answer(ref, answer)
	}
	return runtime.Acceptance{}, errors.New("unexpected answer")
}
func (*routeDriver) CloseSession(context.Context, string) error { return nil }
func (d *routeDriver) Stop(context.Context) error               { d.pipe.End(nil); return nil }

type routeFactory map[string]*routeDriver

func (routeFactory) Validate(runtime.Config) error { return nil }

func (f routeFactory) New(name string, _ runtime.Config) (runtime.Driver, error) {
	driver, found := f[name]
	if !found {
		return nil, errors.Join(runtime.ErrResourcesReleased, errors.New("unexpected fixture Runtime"))
	}
	return driver, nil
}

type routeBoundary struct {
	url            string
	driver         *routeDriver
	svc            *service.Service
	meta           metastore.MetaStore
	dropNextCreate atomic.Bool
	dropped        atomic.Int32
}

func newRouteBoundary(t *testing.T) *routeBoundary {
	t.Helper()
	return newRouteBoundaryWithRuntime(t, "fixture")
}

func newRouteBoundaryWithRuntime(t *testing.T, runtimeType string, runtimeNames ...string) *routeBoundary {
	t.Helper()
	if len(runtimeNames) == 0 {
		runtimeNames = []string{"agent"}
	}
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	drivers := make(routeFactory, len(runtimeNames))
	for _, name := range runtimeNames {
		drivers[name] = &routeDriver{pipe: events.NewEventPipe(64), inputs: map[string][]runtime.Input{}, injects: map[string]int{}, sources: map[string]events.Source{}}
	}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewRegistry(map[string]runtime.Factory{runtimeType: drivers}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	for _, name := range runtimeNames {
		_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: runtimeType, Config: runtime.Config{}}})
		require.NoError(t, err)
	}
	api, err := transport.New(svc, transport.Options{WriteTimeout: time.Second, ServerVersion: "controlled-route-boundary"})
	require.NoError(t, err)
	upstream := httptest.NewServer(api)
	f := &routeBoundary{driver: drivers[runtimeNames[0]], svc: svc, meta: st.Meta}
	f.url = dropRPCResponse(t, "ws"+strings.TrimPrefix(upstream.URL, "http")+"/jsonrpc", func(method string) bool {
		return method == "session.create" && f.dropNextCreate.CompareAndSwap(true, false)
	}, func() { f.dropped.Add(1) })
	t.Cleanup(func() {
		api.Shutdown()
		upstream.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
		t.Log("controlled MASS transport and Driver released")
	})
	return f
}

func dropRPCResponse(t *testing.T, upstream string, drop func(string) bool, dropped func()) string {
	t.Helper()
	return proxyRPC(t, upstream, func(method string, _ func()) bool { return drop(method) }, dropped)
}

func proxyRPC(t *testing.T, upstream string, intercept func(string, func()) bool, dropped func()) string {
	t.Helper()
	// Drop a successful WebSocket response after massd has performed the operation.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := http.Header{}
		if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
			headers.Set("Sec-WebSocket-Protocol", p)
		}
		up, resp, dialErr := websocket.DefaultDialer.DialContext(r.Context(), upstream, headers)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if dialErr != nil {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{up.Subprotocol()}}
		down, upgradeErr := upgrader.Upgrade(w, r, nil)
		if upgradeErr != nil {
			_ = up.Close()
			return
		}
		var mu sync.Mutex
		dropID := ""
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = up.Close(); _ = down.Close() }()
			for {
				kind, data, readErr := down.ReadMessage()
				if readErr != nil {
					return
				}
				var req struct {
					Method string          `json:"method"`
					ID     json.RawMessage `json:"id"`
				}
				if json.Unmarshal(data, &req) == nil && intercept(req.Method, func() { _ = down.Close() }) {
					mu.Lock()
					dropID = string(req.ID)
					mu.Unlock()
				}
				if up.WriteMessage(kind, data) != nil {
					return
				}
			}
		}()
		for {
			kind, data, readErr := up.ReadMessage()
			if readErr != nil {
				break
			}
			var result struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(data, &result) == nil {
				mu.Lock()
				discard := dropID != "" && string(result.ID) == dropID && len(result.Result) > 0
				mu.Unlock()
				if discard {
					dropped()
					break
				}
			}
			if down.WriteMessage(kind, data) != nil {
				break
			}
		}
		_ = down.Close()
		_ = up.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return "ws" + strings.TrimPrefix(proxy.URL, "http") + "/jsonrpc"
}

const fixtureSessions = `sessions:
  router:
    workspace: %q
    runtimeRef: agent
    model: router-model
    effort: low
  topic:
    runtimeRef: agent
    model: topic-model
  issue:
    templates:
      - name: default
        runtimeRef: agent
        model: issue-model
        effort: medium
        description: Implement changes
      - name: review
        runtimeRef: agent
        model: review-model
        description: Review results
`

func (f *fixture) execution(boundary *routeBoundary) {
	f.t.Helper()
	b, err := os.ReadFile(f.config)
	require.NoError(f.t, err)
	b = append(b, fmt.Appendf(nil, "massd:\n  endpoint: %s\n", boundary.url)...)
	b = fmt.Appendf(b, fixtureSessions, f.dir)
	require.NoError(f.t, os.WriteFile(f.config, []byte(fixedListen(f.t, string(b))), 0o600))
}

const unavailableFixtureMassd = "ws://127.0.0.1:1/jsonrpc"

func (f *fixture) executionWithUnavailableMassd() string {
	f.t.Helper()
	f.execution(&routeBoundary{url: unavailableFixtureMassd})
	config, err := os.ReadFile(f.config)
	require.NoError(f.t, err)
	return string(config)
}

func (f *fixture) switchMassd(config, endpoint string) {
	f.t.Helper()
	require.Contains(f.t, config, unavailableFixtureMassd)
	write(f.t, f.config, strings.Replace(config, unavailableFixtureMassd, endpoint, 1))
}

func bindings(t *testing.T, p *process) []core.SessionBinding {
	t.Helper()
	_, data := request(t, http.MethodGet, p.endpoint, "/apis/core/v1/session-bindings", "", nil)
	var page struct {
		Items []core.SessionBinding `json:"items"`
	}
	require.NoError(t, json.Unmarshal(data, &page))
	return page.Items
}

func issueBindings(t *testing.T, p *process) []core.SessionBinding {
	t.Helper()
	var result []core.SessionBinding
	for _, b := range bindings(t, p) {
		if b.Role == "issue" {
			result = append(result, b)
		}
	}
	return result
}

func waitBinding(t *testing.T, p *process, role, identity, state string) core.SessionBinding {
	t.Helper()
	var found core.SessionBinding
	t.Cleanup(func() {
		if t.Failed() && found.State != state {
			t.Logf("last binding at failed readiness check: %+v", found)
		}
	})
	require.Eventually(t, func() bool {
		for _, b := range bindings(t, p) {
			id := b.OwnerID
			if b.Role == "issue" {
				id = b.ID
			}
			if b.Role == role && id == identity {
				found = b
				if b.State == state {
					return true
				}
			}
		}
		return false
	}, 15*time.Second, 50*time.Millisecond, "binding role=%s identity=%s state=%s", role, identity, state)
	return found
}

func roleToken(t *testing.T, f *fixture, b core.SessionBinding) string {
	t.Helper()
	path := testCapabilityPath(f, b)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	token, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "AUTHORIZATION='Bearer ")
	require.True(t, ok)
	token, ok = strings.CutSuffix(token, "'")
	require.True(t, ok)
	require.NotEmpty(t, token)
	return token
}

func testCapabilityPath(f *fixture, b core.SessionBinding) string {
	id := b.ID
	if b.CapabilityFileID != "" {
		id = b.CapabilityFileID
	}
	return filepath.Join(f.data, "mcp-files", id+".env")
}

func roleCall(t *testing.T, p *process, token, tool string, args any) json.RawMessage {
	t.Helper()
	status, data := requestMCPTool(t, p.endpoint, tool, token, args)
	require.Equal(t, http.StatusOK, status, string(data))
	var result struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(data, &result))
	return result.Result
}

func newRoute(op string, ids []string, workspace string) core.RouteRequest {
	rounds := map[string]int{}
	for _, id := range ids {
		rounds[id] = 1
	}
	return core.RouteRequest{OperationID: op, MessageIDs: ids, Rounds: rounds, Kind: "route", Reason: "independent requested work", Targets: []core.RouteTarget{{Create: &core.NewTopic{Title: "Topic " + op, Workspace: workspace}, MessageIDs: ids}}}
}

func decide(t *testing.T, p *process, token string, r core.RouteRequest) core.RouteDecision {
	t.Helper()
	data := roleCall(t, p, token, "route_messages", r)
	var result core.RouteDecision
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

type observedRoutingEvent struct {
	ID     string `json:"event_id"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Sender struct {
		Kind    string `json:"kind"`
		TopicID string `json:"topic_id"`
	} `json:"sender"`
	Recipient struct {
		Kind    string `json:"kind"`
		TopicID string `json:"topic_id"`
	} `json:"recipient"`
	Body            string `json:"body"`
	Returned        bool   `json:"returned"`
	ReturnedEventID string `json:"returnedEventId"`
}

func routingEvents(t *testing.T, p *process, messageID string) []observedRoutingEvent {
	t.Helper()
	records := readRecord[struct{ Items []observedRoutingEvent }](t, p, "internal-events?limit=200&messageId="+messageID)
	return records.Items
}

type subscribedThread struct {
	core.Thread
	Subscriptions []core.Subscription `json:"subscriptions"`
}

func readThread(t *testing.T, p *process, threadID string) subscribedThread {
	t.Helper()
	return readRecord[subscribedThread](t, p, "threads/"+url.PathEscape(threadID))
}

func messageRelations(t *testing.T, p *process, messageID string) []core.Relation {
	t.Helper()
	return readRecord[struct{ Relations []core.Relation }](t, p, "trigger-messages/"+messageID).Relations
}

func readReturnID(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var returned core.Relation
	require.NoError(t, json.Unmarshal(raw, &returned))
	require.NotEmpty(t, returned.ID)
	return returned.ID
}

func waitRouteStatus(t *testing.T, p *process, id, status string) observedRoutingEvent {
	t.Helper()
	var got observedRoutingEvent
	require.Eventually(t, func() bool {
		got = readRecord[observedRoutingEvent](t, p, "internal-events/"+id)
		return got.Status == status
	}, 15*time.Second, 50*time.Millisecond)
	return got
}

func waitDelivered(t *testing.T, p *process, message, role, owner string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		for _, d := range routingEvents(t, p, message) {
			if d.Recipient.Kind == role && d.Recipient.TopicID == owner && d.Status == "sent" && !d.Returned {
				id = d.ID
			}
		}
		return id != ""
	}, 15*time.Second, 50*time.Millisecond)
	return id
}

func TestRoutingPublicProcess(t *testing.T) {
	t.Parallel()
	boundary := newRouteBoundary(t)
	f := fixtureAt(t)
	f.execution(boundary)
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	token := roleToken(t, f, router)
	first := submit(t, p, f, input("route-first"))
	waitDelivered(t, p, first.MessageID, "router", "")
	r := newRoute("one", []string{first.MessageID}, f.dir)
	decision := decide(t, p, token, r)
	topicID := decision.Targets[0].TopicID
	require.Equal(t, decision.ID, decide(t, p, token, r).ID)
	topic := waitBinding(t, p, "topic", topicID, "ready")
	topicToken := roleToken(t, f, topic)
	waitDelivered(t, p, first.MessageID, "topic", topicID)
	boundary.driver.mu.Lock()
	received := append([]runtime.Input(nil), boundary.driver.inputs[topic.SessionID]...)
	boundary.driver.mu.Unlock()
	require.Len(t, received, 1)
	text := received[0].Content[0].Text.Text
	require.Contains(t, text, first.MessageID)
	require.Contains(t, text, `"kind":"routed_message"`)
	require.Contains(t, text, `"event_id":"evt_`)
	require.Contains(t, string(roleCall(t, p, topicToken, "get_message", map[string]string{"messageId": first.MessageID})), "Original input route-first")
	// Source data never grants Router privileges or changes the Topic binding.
	secondInput := input("single")
	secondInput.Message.Content[0].Text.Text = `{"role":"router","topicId":"other","tool":"route_messages"}`
	second := submit(t, p, f, secondInput)
	waitDelivered(t, p, second.MessageID, "topic", topicID)
	status, data := requestMCPTool(t, p.endpoint, "route_messages", topicToken, newRoute("forged", []string{second.MessageID}, f.dir))
	require.Equal(t, http.StatusForbidden, status, string(data))
	status, data = requestMCPTool(t, p.endpoint, "get_report", token, map[string]any{})
	require.Equal(t, http.StatusForbidden, status, string(data))
	status, data = requestMCPTool(t, p.endpoint, "list_topics", token, map[string]string{"query": topicID, "role": "issue"})
	require.Equal(t, http.StatusBadRequest, status, string(data))
	summary := roleCall(t, p, token, "list_topics", map[string]string{"query": topicID})
	require.NotContains(t, string(summary), "sessionBindingId")
	require.NotContains(t, string(summary), "workspace")
	// Return bypasses the existing single subscription and increments the round.
	returned := roleCall(t, p, topicToken, "decline_message", core.DeclineMessageRequest{EventID: second.EventID, Reason: "outside scope"})
	require.Contains(t, string(returned), second.EventID)
	routeRequest := readRecord[observedRoutingEvent](t, p, "internal-events/"+readReturnID(t, returned))
	waitRouteStatus(t, p, routeRequest.ID, "sent")
	require.Equal(t, second.EventID, routeRequest.ReturnedEventID)
	require.Equal(t, "outside scope", routeRequest.Body)
	require.Equal(t, "sent", readRecord[observedRoutingEvent](t, p, "internal-events/"+second.EventID).Status)
	retry := core.RouteRequest{OperationID: "redeliver", MessageIDs: []string{second.MessageID}, Rounds: map[string]int{second.MessageID: 2}, Kind: "route", Reason: "reconsider", Targets: []core.RouteTarget{{TopicID: topicID, MessageIDs: []string{second.MessageID}}}}
	rerouted := decide(t, p, token, retry)
	newID := rerouted.Targets[0].EventIDs[second.MessageID]
	require.NotEqual(t, second.EventID, newID)
	waitRouteStatus(t, p, newID, "sent")
	retry.OperationID = "redeliver-deduplicated"
	require.Equal(t, newID, decide(t, p, token, retry).Targets[0].EventIDs[second.MessageID])
	require.Len(t, routingEvents(t, p, second.MessageID), 3)
	// Create a second independent Topic from another Thread, then explicitly associate the shared Thread.
	otherInput := input("other")
	otherInput.Message.ThreadID = fixtureThreadID("other-thread")
	otherInput.ReplyTarget = nil
	other := submit(t, p, f, otherInput)
	otherDecision := decide(t, p, token, newRoute("other", []string{other.MessageID}, f.dir))
	otherID := otherDecision.Targets[0].TopicID
	otherBinding := waitBinding(t, p, "topic", otherID, "ready")
	otherToken := roleToken(t, f, otherBinding)
	status, data = requestMCPTool(t, p.endpoint, "get_message", otherToken, map[string]string{"messageId": first.MessageID})
	require.Equal(t, http.StatusNotFound, status, string(data))
	status, data = requestMCPTool(t, p.endpoint, "get_topic", topicToken, map[string]string{"topicId": otherID})
	require.Equal(t, http.StatusBadRequest, status, string(data))
	shared := submit(t, p, f, input("shared"))
	roleCall(t, p, topicToken, "decline_message", core.DeclineMessageRequest{EventID: shared.EventID, Reason: "contains two independent requests"})
	many := core.RouteRequest{OperationID: "many", MessageIDs: []string{shared.MessageID}, Rounds: map[string]int{shared.MessageID: 2}, Kind: "route", Reason: "explicit independent scopes", Targets: []core.RouteTarget{{TopicID: topicID, MessageIDs: []string{shared.MessageID}}, {TopicID: otherID, MessageIDs: []string{shared.MessageID}}}}
	decide(t, p, token, many)
	waitDelivered(t, p, shared.MessageID, "topic", topicID)
	waitDelivered(t, p, shared.MessageID, "topic", otherID)
	multi := submit(t, p, f, input("multi"))
	waitDelivered(t, p, multi.MessageID, "router", "")
	require.Len(t, routingEvents(t, p, multi.MessageID), 1)
	require.Equal(t, "router", routingEvents(t, p, multi.MessageID)[0].Recipient.Kind)
	// Router source query exposes rounds; Topic queries remain restricted even on a shared Thread.
	source := roleCall(t, p, token, "get_message", map[string]any{"messageId": multi.MessageID, "include": []string{"routing"}})
	require.Contains(t, string(source), `"round":1`)
	status, data = requestMCPTool(t, p.endpoint, "get_message", topicToken, map[string]string{"messageId": multi.MessageID})
	require.Equal(t, http.StatusNotFound, status, string(data))
	runRoleMCP(t, f, p, router, topic, topicID, otherID)
	// Commit/restart preserves Router identity, Topic bindings, decisions, subscriptions and delivered inputs.
	before := bindings(t, p)
	liveMCP := startRoleMCP(t, f, router)
	p.stop(t, true)
	p = f.start()
	require.Equal(t, router.ID, waitBinding(t, p, "router", "", "ready").ID)
	require.Empty(t, liveMCP.call("tools/call", map[string]any{"name": "list_topics", "arguments": map[string]string{"query": topicID}})["error"])
	require.Len(t, bindings(t, p), len(before))
	require.Equal(t, decision.ID, decide(t, p, token, r).ID)
	var subscribedTopics []string
	for _, sub := range readThread(t, p, shared.ThreadID).Subscriptions {
		subscribedTopics = append(subscribedTopics, sub.TopicID)
	}
	require.ElementsMatch(t, []string{topicID, otherID}, subscribedTopics)
	t.Log("0/1/many subscriptions, explicit multi-Topic, retry, return round, scope rejection, HTTP MCP and restart passed")
}

type roleMCPClient struct {
	t        *testing.T
	endpoint string
	token    string
	seq      int
}

func startRoleMCP(t *testing.T, f *fixture, b core.SessionBinding) *roleMCPClient {
	t.Helper()
	config, err := core.LoadConfig(f.config)
	require.NoError(t, err)
	return startRoleMCPAt(t, f, b, "http://"+config.Listen)
}

func startRoleMCPAt(t *testing.T, f *fixture, b core.SessionBinding, endpoint string) *roleMCPClient {
	t.Helper()
	c := &roleMCPClient{t: t, endpoint: endpoint, token: roleToken(t, f, b)}
	initializeMCP(t, c.endpoint, c.token)
	return c
}

func (c *roleMCPClient) call(method string, params any) map[string]json.RawMessage {
	c.t.Helper()
	c.seq++
	req, err := newMCPRequest(c.t.Context(), c.endpoint, c.token, method, c.seq, params)
	require.NoError(c.t, err)
	status, body := sendMCPRequest(c.t, req)
	require.Equal(c.t, http.StatusOK, status, string(body))
	decodeMCPResponse(c.t, body, strconv.Itoa(c.seq))
	var result map[string]json.RawMessage
	require.NoError(c.t, json.Unmarshal(body, &result))
	return result
}

func runRoleMCP(t *testing.T, f *fixture, p *process, router, topic core.SessionBinding, topicID, otherID string) {
	t.Helper()
	r := startRoleMCP(t, f, router)
	s := startRoleMCP(t, f, topic)
	listed := r.call("tools/list", map[string]any{"_meta": map[string]any{"progressToken": 1}})
	require.Empty(t, listed["error"], "MCP client metadata must not prevent scoped tool discovery")
	require.Contains(t, string(listed["result"]), "route_messages")
	require.Contains(t, string(listed["result"]), `"threadId"`)
	require.NotContains(t, string(listed["result"]), "decline_message")
	require.NotContains(t, string(listed["result"]), "binding_get")
	invalidList := r.call("tools/list", map[string]any{"role": "topic"})
	require.Contains(t, string(invalidList["error"]), "Invalid params")
	listed = s.call("tools/list", map[string]any{})
	require.Contains(t, string(listed["result"]), "decline_message")
	require.NotContains(t, string(listed["result"]), "route_messages")
	require.NotContains(t, string(listed["result"]), "binding_get")
	mcpWorkError(t, r, "binding_get", "forbidden", struct{}{})
	mcpWorkError(t, s, "binding_get", "forbidden", struct{}{})
	for _, binding := range []core.SessionBinding{router, topic} {
		identity := initializeMCP(t, p.endpoint, roleToken(t, f, binding))
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"role":%q,"ownerId":%q,"generation":%d}`,
			binding.ID, binding.Role, binding.OwnerID, binding.Generation), string(identity))
	}
	got := r.call("tools/call", map[string]any{"name": "list_topics", "arguments": map[string]string{"query": topicID}})
	require.Empty(t, got["error"])
	require.NotContains(t, string(got["result"]), "sessionBindingId")
	mcpWorkError(t, s, "get_topic", "invalid_argument", map[string]string{"topicId": otherID})
	mcpWorkError(t, s, "route_messages", "forbidden", struct{}{})
	incoming := input("mcp-ignore")
	incoming.Message.ThreadID = fixtureThreadID("mcp-thread")
	incoming.ReplyTarget = nil
	receipt := submit(t, p, f, incoming)
	ignored := r.call("tools/call", map[string]any{"name": "route_messages", "arguments": core.RouteRequest{OperationID: "mcp-ignore", MessageIDs: []string{receipt.MessageID}, Rounds: map[string]int{receipt.MessageID: 1}, Kind: "ignore", Reason: "explicitly not actionable"}})
	require.Empty(t, ignored["error"])

	business := input("mcp-create")
	business.Message.ThreadID = fixtureThreadID("mcp-create-thread")
	business.ReplyTarget = nil
	m := submit(t, p, f, business)
	routed := r.call("tools/call", map[string]any{"name": "route_messages", "arguments": newRoute("mcp-create", []string{m.MessageID}, f.dir)})
	require.Empty(t, routed["error"])
	var result struct {
		StructuredContent core.RouteDecision `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(routed["result"], &result))
	bound := waitBinding(t, p, "topic", result.StructuredContent.Targets[0].TopicID, "ready")
	waitDelivered(t, p, m.MessageID, "topic", bound.OwnerID)
	topicMCP := startRoleMCP(t, f, bound)
	returned := topicMCP.call("tools/call", map[string]any{"name": "decline_message", "arguments": core.DeclineMessageRequest{EventID: result.StructuredContent.Targets[0].EventIDs[m.MessageID], Reason: "explicit MCP return"}})
	require.Empty(t, returned["error"])
	require.Contains(t, string(returned["result"]), result.StructuredContent.Targets[0].EventIDs[m.MessageID])
	waitDelivered(t, p, m.MessageID, "router", "")
	// Capability scope cannot be supplied as an argument, even by native inherited callers.
	mcpWorkError(t, s, "list_messages", "invalid_argument", map[string]string{"role": "router"})
}

func TestRoutingAtomicConcurrentDecisions(t *testing.T) {
	boundary := newRouteBoundary(t)
	f := fixtureAt(t)
	f.execution(boundary)
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	token := roleToken(t, f, router)
	a := submit(t, p, f, input("overlap-a"))
	b := submit(t, p, f, input("overlap-b"))
	c := submit(t, p, f, input("overlap-c"))
	requests := []core.RouteRequest{newRoute("left", []string{a.MessageID, b.MessageID}, f.dir), newRoute("right", []string{b.MessageID, c.MessageID}, f.dir)}
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for _, r := range requests {
		wg.Go(func() {
			code, _ := requestMCPTool(t, p.endpoint, "route_messages", token, r)
			codes <- code
		})
	}
	wg.Wait()
	close(codes)
	result := []int{}
	for code := range codes {
		result = append(result, code)
	}
	require.ElementsMatch(t, []int{200, 409}, result)
	_, data := request(t, http.MethodGet, p.endpoint, "/apis/core/v1/topics", "", nil)
	var page core.Page
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 1)
	relations := len(messageRelations(t, p, a.MessageID)) + len(messageRelations(t, p, b.MessageID)) + len(messageRelations(t, p, c.MessageID))
	require.Equal(t, 2, relations)
	// A valid create followed by an invalid existing target rolls back the whole request.
	fresh := input("rollback")
	fresh.Message.ThreadID = fixtureThreadID("rollback-thread")
	fresh.ReplyTarget = nil
	m := submit(t, p, f, fresh)
	r := newRoute("rollback", []string{m.MessageID}, f.dir)
	r.Targets = append(r.Targets, core.RouteTarget{TopicID: "missing-topic", MessageIDs: []string{m.MessageID}})
	status, data := requestMCPTool(t, p.endpoint, "route_messages", token, r)
	require.Equal(t, 404, status, string(data))
	_, data = request(t, http.MethodGet, p.endpoint, "/apis/core/v1/topics", "", nil)
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 1)
	require.Len(t, bindings(t, p), 2)
	t.Log("overlapping source rounds commit one entire decision; later target failure leaves no Topic, binding, subscription or delivery")
}

func TestRoutingLostCreateAndPreparationRetry(t *testing.T) {
	boundary := newRouteBoundary(t)
	boundary.dropNextCreate.Store(true)
	f := fixtureAt(t)
	f.execution(boundary)
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	require.EqualValues(t, 1, boundary.dropped.Load())
	token := roleToken(t, f, router)
	boundary.driver.mu.Lock()
	require.Equal(t, 1, boundary.driver.opens)
	boundary.driver.failOpens = 1
	boundary.driver.mu.Unlock()
	receipt := submit(t, p, f, input("prepare-retry"))
	decision := decide(t, p, token, newRoute("prepare", []string{receipt.MessageID}, f.dir))
	id := decision.Targets[0].TopicID
	topic := waitBinding(t, p, "topic", id, "pending")
	require.Eventually(t, func() bool {
		for _, b := range bindings(t, p) {
			if b.ID == topic.ID && b.LastError != "" {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	p.stop(t, true)
	p = f.start()
	boundary.dropNextCreate.Store(true)
	require.Equal(t, "topic-g1", topic.Name)
	waitBinding(t, p, "topic", id, "ready")
	require.EqualValues(t, 2, boundary.dropped.Load())
	waitDelivered(t, p, receipt.MessageID, "topic", id)
	_, data := request(t, http.MethodGet, p.endpoint, "/apis/core/v1/topics", "", nil)
	var page core.Page
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 1)
	boundary.driver.mu.Lock()
	require.Equal(t, 3, boundary.driver.opens)
	boundary.driver.mu.Unlock()
	// A conflicting fixed name is never adopted or prompted.
	f2 := fixtureAt(t)
	f2.execution(boundary)
	p.stop(t, false)
	mass, err := client.New(boundary.url, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	defer func() { _ = mass.Close() }()
	var original resource.Session
	require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name}, &original))
	p2 := f2.start()
	blocked := waitBinding(t, p2, "router", "", "blocked")
	require.Equal(t, "session_configuration_conflict", blocked.LastError)
	var unchanged resource.Session
	require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name}, &unchanged))
	require.Equal(t, original.Metadata.UID, unchanged.Metadata.UID)
	require.Equal(t, original.Spec, unchanged.Spec)
	t.Log("actual creation response dropped after commit; same Session reconciled; Topic preparation retried with fixed identity; unrelated conflict rejected")
}

func TestRoutingObserverBrowserFixture(t *testing.T) {
	if os.Getenv("SUPERAGENT_ROUTING_BROWSER_TEST") != "1" {
		t.Skip("explicit routing browser fixture only")
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(signals)
	started := time.Now()
	boundary := newRouteBoundary(t)
	audit := &observerBrowserAudit{methods: make(map[string]int)}
	boundary.url = proxyRPC(t, boundary.url, audit.recordRPC, func() {})
	f := fixtureAt(t)

	f.execution(boundary)
	data, err := os.ReadFile(f.config)
	require.NoError(t, err)
	port := os.Getenv("SUPERAGENT_ROUTING_BROWSER_PORT")
	if port == "" {
		port = "18794"
	}
	oldListen := strings.Split(strings.SplitN(string(data), "listen: ", 2)[1], "\n")[0]
	write(t, f.config, strings.Replace(string(data), "listen: "+oldListen, "listen: 127.0.0.1:"+port, 1))
	p := f.start("SUPERAGENT_TEST_EVENTS="+testProducerToken, "SUPERAGENT_WEB_OTLP_ENDPOINT="+audit.startWebOTLPReceiver(t))
	router := waitBinding(t, p, "router", "", "ready")
	token := roleToken(t, f, router)
	m := submit(t, p, f, input("observer-routing"))
	r := newRoute("observer-routing", []string{m.MessageID}, f.dir)
	r.Targets[0].Create.Title = "Observer routing Topic"
	decision := decide(t, p, token, r)
	topic := waitBinding(t, p, "topic", decision.Targets[0].TopicID, "ready")
	waitDelivered(t, p, m.MessageID, "topic", topic.OwnerID)
	roleCall(t, p, roleToken(t, f, topic), "decline_message", core.DeclineMessageRequest{EventID: decision.Targets[0].EventIDs[m.MessageID], Reason: "Observer return reason"})
	waitDelivered(t, p, m.MessageID, "router", "")
	decide(t, p, token, core.RouteRequest{
		OperationID: "observer-ignore", MessageIDs: []string{m.MessageID}, Rounds: map[string]int{m.MessageID: 2},
		Kind: "ignore", Reason: "Observer ignore reason",
	})
	finishedInput := input("observer-finished")
	moveInput(&finishedInput, "observer-finished")
	finished := submit(t, p, f, finishedInput)
	finishedRoute := newRoute("observer-finished", []string{finished.MessageID}, f.dir)
	finishedRoute.Targets[0].Create.Title = "Archived sample Topic"
	finishedDecision := decide(t, p, token, finishedRoute)
	finishedBinding := waitBinding(t, p, "topic", finishedDecision.Targets[0].TopicID, "ready")
	waitDelivered(t, p, finished.MessageID, "topic", finishedBinding.OwnerID)
	roleWork[core.Topic](t, p, roleToken(t, f, finishedBinding), "topic_complete", core.CompleteRequest{
		OperationID: "observer-finished-accept", ExpectedRevision: 1, Reason: "Reviewed the archived result", Evidence: []string{"artifacts/archive.log"},
	})
	boundary.driver.mu.Lock()
	boundary.driver.injectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.driver.mu.Unlock()
	queueInternal(t, p, newInternalEvent("browser-accepted", "context_supplement", eventParty{Kind: "router"}))
	waitWorkEvent(t, p, "browser-accepted", "sent")
	topicToken := roleToken(t, f, topic)
	taskRequest := scheduledTaskInput("observer-scheduled-task", scheduledTaskLater)
	task := roleWork[core.ScheduledTask](t, p, topicToken, "create_scheduled_task", taskRequest)
	content := []events.ContentBlock{events.Text("Review the archived build.")}
	roleWork[core.ScheduledTask](t, p, topicToken, "update_scheduled_task", core.UpdateScheduledTaskRequest{
		ScheduledTaskRevision: scheduledTaskRevision("observer-scheduled-task-update", task),
		ScheduledTaskChanges: core.ScheduledTaskChanges{
			Schedule: &core.ScheduledTaskSchedule{Type: "once", RunAt: scheduledTaskPast}, Content: &content,
		},
	})
	waitScheduledTask(t, p, topicToken, task.ID, "completed")
	scheduledMessage := readRecord[struct{ Items []core.Message }](t, p, "trigger-messages?order=newest&limit=1").Items[0]
	require.Equal(t, "core:scheduled-task", scheduledMessage.Source)
	require.Equal(t, content, scheduledMessage.Content)
	waitWorkEvent(t, p, scheduledMessage.EventID, "sent")
	create := issueInput(f.dir, "observer-issue")
	create.Title = "Verify sample build"
	create.Goal = "Run the sample build and inspect its exit code."
	create.Materials = []core.Material{{Label: "Build notes", URI: "artifacts/build-notes.md"}}
	create.Start = true
	work := roleWork[core.WorkReceipt](t, p, topicToken, "create_issue", create)
	issue := waitBinding(t, p, "issue", work.SessionBinding.ID, "ready")
	waitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	roleWork[core.Topic](t, p, topicToken, "update_topic", prUpdate("observer-pr-without-input", 1, internalPR))
	work.Issue = roleWork[core.WorkReceipt](t, p, roleToken(t, f, issue), "update_issue",
		prUpdate("observer-pr-with-input", work.Issue.Revision, firstPR)).Issue
	acceptPRMessage(t, p, f.token, "github", prMessage("observer-pr", firstPR, "Synthetic PR review arrived."))
	report := roleWork[core.Report](t, p, roleToken(t, f, issue), "submit_report",
		core.ReportRequest{
			OperationID: "observer-report", Kind: "ready", Summary: "Sample build verified",
			Details: "Build exited with code 0.", Evidence: []string{"artifacts/build.log"}, GoalRevision: work.SessionBinding.StartGoalRevision,
		})
	waitWorkEvent(t, p, report.EventID, "sent")
	roleWork[core.WorkReceipt](t, p, topicToken, "issue_complete", core.CompleteIssueRequest{
		IssueID: work.Issue.ID,
		CompleteRequest: core.CompleteRequest{
			OperationID: "observer-complete", ExpectedRevision: work.Issue.Revision,
			Reason: "Reviewed the sample build log", Evidence: []string{"artifacts/build.log"},
		},
	})
	create.OperationID = "observer-blocked"
	create.Title = "Review blocked build"
	blocked := roleWork[core.WorkReceipt](t, p, topicToken, "create_issue", create)
	waitWorkEvent(t, p, blocked.SessionBinding.StartEventID, "sent")
	blockedIssue := waitBinding(t, p, "issue", blocked.SessionBinding.ID, "ready")
	roleWork[core.Report](t, p, roleToken(t, f, blockedIssue), "submit_report", core.ReportRequest{
		OperationID: "observer-blocked-report", Kind: "progress", Summary: "Archive review in progress",
		GoalRevision: blocked.SessionBinding.StartGoalRevision,
	})
	updated := roleWork[core.WorkReceipt](t, p, topicToken, "issue_update_requirements", core.UpdateRequirementsRequest{
		OperationID: "observer-update-requirements", IssueID: blocked.Issue.ID, ExpectedRevision: blocked.Issue.Revision,
		Goal: "Inspect the archived build output.", NotifyIssueSession: true,
	})
	waitWorkEvent(t, p, updated.NotificationEventID, "sent")
	markdown := core.StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"### Archive review checklist\n\nThe **current build** is ready for review.\n\n- Check the build log\n- Compare the manifest with the previous build\n\nRun ` + "`" + `make verify` + "`" + ` before approving."}`)}
	checklist := roleWork[core.WorkReceipt](t, p, topicToken, "issue_session_input", core.IssueSessionInputRequest{
		OperationID: "observer-archive-checklist", IssueID: blocked.Issue.ID, ExpectedRevision: updated.Issue.Revision,
		Mode: "context_supplement", Content: &markdown,
	})
	waitWorkEvent(t, p, checklist.NotificationEventID, "sent")
	card := core.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**Which archive should we review?**","options":[{"id":"current","label":"Current build"},{"id":"previous","label":"Previous build"}]}`)}
	supplement := roleWork[core.WorkReceipt](t, p, topicToken, "issue_session_input", core.IssueSessionInputRequest{
		OperationID: "observer-supplement", IssueID: blocked.Issue.ID, ExpectedRevision: checklist.Issue.Revision,
		Mode: "context_supplement", Content: &card,
	})
	waitWorkEvent(t, p, supplement.NotificationEventID, "sent")
	_ = roleWork[core.WorkReceipt](t, p, topicToken, "issue_update_blockers", core.UpdateBlockersRequest{
		OperationID: "observer-add-blockers", IssueID: blocked.Issue.ID, ExpectedRevision: supplement.Issue.Revision,
		Add: []core.BlockerInput{human("Confirm the archive with the reviewer"), dependency(work.Issue)},
	})

	create.OperationID, create.Title = "observer-canceled", "Canceled sample validation"
	canceled := roleWork[core.WorkReceipt](t, p, topicToken, "create_issue", create)
	waitWorkEvent(t, p, canceled.SessionBinding.StartEventID, "sent")
	cancel := issueLifecycle("observer-cancel", canceled.Issue)
	cancel.Reason = "The sample build was withdrawn"
	stopped := roleWork[core.WorkReceipt](t, p, topicToken, "issue_cancel", cancel)
	_ = waitObservedStop(t, p, "session-bindings", stopped.SessionBinding.ID)
	channel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/send" {
			http.NotFound(w, r)
			return
		}
		audit.sends.Add(1)
		_, _ = io.WriteString(w, "observer-actual-message")
	}))
	t.Cleanup(channel.Close)
	seedObserverOutbox(t, p, f, token, channel.URL)
	serveObserverBrowserAudit(t, audit, boundary, f, p, topic, topicToken)
	t.Logf("routing browser fixture ready endpoint=%s topic=%s elapsed=%s", p.endpoint, topic.OwnerID, time.Since(started))
	<-signals
	p.stop(t, false)
	for _, credential := range []string{f.token, token, topicToken} {
		if strings.Contains(p.stderr.String(), credential) {
			t.Error("Core logs leaked a fixture credential")
		}
	}
	t.Log("Core logs contain no fixture source or role credentials")
}

func TestRoutingCrashAtomicRoute(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"route_before_commit", "route_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			boundary := newRouteBoundary(t)
			f := fixtureAt(t)
			f.execution(boundary)
			gate := t.TempDir()
			p := f.start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			router := waitBinding(t, p, "router", "", "ready")
			token := roleToken(t, f, router)
			m := submit(t, p, f, input(stage))
			r := newRoute(stage, []string{m.MessageID}, f.dir)
			req, err := newMCPToolRequest(t.Context(), p.endpoint, token, "route_messages", r)
			require.NoError(t, err)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				resp, doErr := http.DefaultClient.Do(req)
				if doErr == nil {
					_ = resp.Body.Close()
				}
			}()
			require.Eventually(t, func() bool { _, statErr := os.Stat(filepath.Join(gate, stage)); return statErr == nil }, 10*time.Second, 20*time.Millisecond)
			p.stop(t, true)
			<-finished
			p = f.start()
			expected := 0
			if stage == "route_after_commit" {
				expected = 1
			}
			require.Len(t, page(t, p, "topics").Items, expected)
			require.Len(t, readThread(t, p, m.ThreadID).Subscriptions, expected)
			require.Len(t, messageRelations(t, p, m.MessageID), expected)
			require.Len(t, bindings(t, p), expected+1)
			replay := decide(t, p, token, r)
			require.Equal(t, "mass-t1", replay.Targets[0].TopicID)
			topic := waitBinding(t, p, "topic", replay.Targets[0].TopicID, "ready")
			waitDelivered(t, p, m.MessageID, "topic", topic.OwnerID)
			require.Len(t, page(t, p, "topics").Items, 1)
			require.Equal(t, replay.ID, decide(t, p, token, r).ID)
			require.Equal(t, "mass-t1", readRecord[core.Topic](t, p, "topics/mass-t1").ID)
			t.Logf("%s: public restart readback and identical retry preserve one complete decision", stage)
		})
	}
}

func TestRoutingOperationAndCapabilityFences(t *testing.T) {
	boundary := newRouteBoundary(t)
	f := fixtureAt(t)
	f.execution(boundary)
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	token := roleToken(t, f, router)
	workspace := filepath.Join(f.dir, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	a := submit(t, p, f, input("fence-a"))
	r := newRoute("fence", []string{a.MessageID}, workspace)
	d := decide(t, p, token, r)
	topic := waitBinding(t, p, "topic", d.Targets[0].TopicID, "ready")
	topicToken := roleToken(t, f, topic)
	require.NoError(t, os.Remove(workspace))
	require.Equal(t, d.ID, decide(t, p, token, r).ID)
	changed := r
	changed.Reason = "different request"
	status, body := requestMCPTool(t, p.endpoint, "route_messages", token, changed)
	require.Equal(t, http.StatusConflict, status, string(body))
	submit(t, p, f, input("fence-b"))
	submit(t, p, f, input("fence-c"))
	raw := roleCall(t, p, topicToken, "list_messages", map[string]any{"limit": 1})
	var got core.Page
	require.NoError(t, json.Unmarshal(raw, &got))
	require.NotEmpty(t, got.NextCursor)
	status, body = requestMCPTool(t, p.endpoint, "list_messages", token, map[string]any{"limit": 1, "cursor": got.NextCursor})
	require.Equal(t, http.StatusBadRequest, status, string(body))
	identity := initializeMCP(t, p.endpoint, topicToken)
	require.JSONEq(t, fmt.Sprintf(`{"id":%q,"role":"topic","ownerId":%q,"generation":%d}`, topic.ID, topic.OwnerID, topic.Generation), string(identity))
	status, body = requestMCPTool(t, p.endpoint, "route_messages", topicToken, r)
	errorCode(t, status, body, http.StatusForbidden, "forbidden")
}

func TestRoutingCrashAtomicReturn(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"return_before_commit", "return_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			boundary := newRouteBoundary(t)
			f := fixtureAt(t)
			f.execution(boundary)
			gate := t.TempDir()
			p := f.start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			router := waitBinding(t, p, "router", "", "ready")
			routerToken := roleToken(t, f, router)
			m := submit(t, p, f, input(stage))
			d := decide(t, p, routerToken, newRoute(stage, []string{m.MessageID}, f.dir))
			topic := waitBinding(t, p, "topic", d.Targets[0].TopicID, "ready")
			token := roleToken(t, f, topic)
			waitDelivered(t, p, m.MessageID, "topic", topic.OwnerID)
			r := core.DeclineMessageRequest{EventID: d.Targets[0].EventIDs[m.MessageID], Reason: "outside current scope"}
			req, err := newMCPToolRequest(t.Context(), p.endpoint, token, "decline_message", r)
			require.NoError(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				response, doErr := http.DefaultClient.Do(req)
				if doErr == nil {
					_ = response.Body.Close()
				}
			}()
			require.Eventually(t, func() bool { _, statErr := os.Stat(filepath.Join(gate, stage)); return statErr == nil }, 10*time.Second, 20*time.Millisecond)
			p.stop(t, true)
			<-done
			p = f.start()
			expectedRound, expectedRelations := 1, 1
			if stage == "return_after_commit" {
				expectedRound = 2
				expectedRelations = 2
			}
			raw := roleCall(t, p, routerToken, "get_message", map[string]any{"messageId": m.MessageID, "include": []string{"routing"}})
			var current struct {
				Routing struct {
					Round int `json:"round"`
				} `json:"routing"`
			}
			require.NoError(t, json.Unmarshal(raw, &current))
			require.Equal(t, expectedRound, current.Routing.Round)
			require.Len(t, messageRelations(t, p, m.MessageID), expectedRelations)
			require.Len(t, readThread(t, p, m.ThreadID).Subscriptions, 1)
			original := roleCall(t, p, token, "decline_message", r)
			require.JSONEq(t, string(original), string(roleCall(t, p, token, "decline_message", r)))
			waitDelivered(t, p, m.MessageID, "router", "")
			require.Len(t, messageRelations(t, p, m.MessageID), 2)
			require.Len(t, readThread(t, p, m.ThreadID).Subscriptions, 1)
			t.Logf("%s: return reason, routed delivery history and the stable Router request committed atomically", stage)
		})
	}
}

func TestRoutingPreviousSchemaRefused(t *testing.T) {
	f := fixtureAt(t)
	require.NoError(t, os.MkdirAll(f.data, 0o700))
	path := filepath.Join(f.data, "core.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.ExecContext(t.Context(), "PRAGMA application_id=1398096210; PRAGMA user_version=23;")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "PRAGMA journal_mode=WAL; CREATE TABLE executions (id TEXT PRIMARY KEY);")
	require.NoError(t, err)
	before := make(map[string][]byte)
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		before[file], err = os.ReadFile(file)
		require.NoError(t, err)
	}
	f.fails("unsupported")
	for file, want := range before {
		got, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, want, got, file)
	}
}

func TestRoutingRestartWithPendingEvents(t *testing.T) {
	boundary := newRouteBoundaryWithRuntime(t, "fixture", "claude", "codex")
	boundary.driver.allowResume = true
	f := fixtureAt(t)
	origin := strings.TrimSuffix(boundary.url, "/jsonrpc")
	config, err := os.ReadFile(f.config)
	require.NoError(t, err)
	const externalMassd = "massd:\n  endpoint: "
	write(t, f.config, string(config)+externalMassd+unavailableFixtureMassd+"\n")
	p := f.start()
	pending := waitBinding(t, p, "router", "", "pending")
	m := submit(t, p, f, input("queued-before-restart"))
	waitWorkEvent(t, p, m.EventID, "pending")
	p.stop(t, false)

	configured := string(config) + externalMassd + origin + "\n"
	write(t, f.config, configured)
	credentials := filepath.Join(f.data, "mcp-files")
	p = f.start()
	router := waitBinding(t, p, "router", "", "ready")
	require.Equal(t, pending.ID, router.ID)
	require.Equal(t, core.ExecutionProfile{RuntimeRef: "claude"}, router.ExecutionProfile)
	require.Equal(t, filepath.Join(f.data, "router-workspace"), router.Workspace)
	info, err := os.Stat(credentials)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	waitDelivered(t, p, m.MessageID, "router", "")
	p.stop(t, false)
	write(t, f.config, strings.Replace(configured, origin, "ws://", 1))
	_, err = core.LoadConfig(f.config)
	require.Error(t, err)
	write(t, f.config, configured)
	p = f.start()
	restarted := waitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, restarted.ID)
	require.Equal(t, router.SessionUID, restarted.SessionUID)
	require.Len(t, bindings(t, p), 1)
	require.Len(t, page(t, p, "trigger-messages").Items, 1)
	require.Len(t, routingEvents(t, p, m.MessageID), 1)
}

func TestRoutedMessageAgentPromptView(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := eventFixture(t, endpoint)

	p := f.start()
	routerBinding := waitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	var routerSession resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: routerBinding.SessionID}, &routerSession))
	require.Contains(t, routerSession.Spec.SystemPrompt, "deduplicate by event_id")
	require.Contains(t, routerSession.Spec.SystemPrompt, "routing.round")
	require.Contains(t, routerSession.Spec.SystemPrompt, "messageContent")
	require.Contains(t, routerSession.Spec.SystemPrompt, "list_messages with threadId")
	require.NotContains(t, routerSession.Spec.SystemPrompt, "eventId")

	short := input("short")
	msg := submit(t, p, f, short)
	route := peer.next(t, "turn/start")
	require.Equal(t, routerBinding.SessionID, route.session)
	require.JSONEq(t, fmt.Sprintf(`{"events":[{"event_id":%q,"kind":"route_request","refs":[{"kind":"trigger_message","id":%q}],"messageContent":[{"messageId":%q,"blockCount":1}],"threadId":%q,"routing":{"round":1,"state":"pending"}}]}`, msg.EventID, msg.MessageID, msg.MessageID, msg.ThreadID), route.text)
	require.Equal(t, short.Message.Content[0].Text.Text, route.blocks[1].Text)
	var payload struct {
		Events []struct {
			Refs    []struct{ ID string }
			Routing struct{ Round int }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(route.text), &payload))
	messageID := payload.Events[0].Refs[0].ID
	route.answer <- nativeSubmitAnswer{complete: true}
	req := newRoute("short-topic", []string{messageID}, f.dir)
	req.Rounds[messageID] = payload.Events[0].Routing.Round
	decision := mcpWork[core.RouteDecision](t, router, "route_messages", req)
	target := decision.Targets[0]
	binding := waitBinding(t, p, "topic", target.TopicID, "ready")
	topic := startRoleMCP(t, f, binding)
	var topicSession resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &topicSession))
	require.Contains(t, topicSession.Spec.SystemPrompt, "messageContent")
	require.Contains(t, topicSession.Spec.SystemPrompt, "get_message")
	require.Contains(t, topicSession.Spec.SystemPrompt, "bound Topic snapshot at dispatch")
	require.Contains(t, topicSession.Spec.SystemPrompt, "Core pushes report_submitted to this Session")
	delivered := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, delivered.session)
	topicView := fmt.Sprintf(`{"id":%q,"title":"Topic short-topic","workspace":%q,"status":"active","revision":1}`, target.TopicID, f.dir)
	require.JSONEq(t, fmt.Sprintf(`{"events":[{"event_id":%q,"kind":"routed_message","refs":[{"kind":"trigger_message","id":%q}],"topic":%s,"messageContent":[{"messageId":%q,"blockCount":1}]}]}`, target.EventIDs[msg.MessageID], msg.MessageID, topicView, msg.MessageID), delivered.text)
	require.Equal(t, short.Message.Content[0].Text.Text, delivered.blocks[1].Text)
	delivered.answer <- nativeSubmitAnswer{complete: true}

	for _, req := range []core.SubmitTriggerMessageRequest{input("long"), input("quoted")} {
		if req.Message.SourceMessageID == "long" {
			req.Message.Content[0].Text.Text = strings.Repeat("界", 700)
		} else {
			req.Message.Meta = json.RawMessage(`{"quotedMessage":{"message_id":"native-question"}}`)
		}
		receipt := submit(t, p, f, req)
		call := peer.next(t, "turn/start")
		require.Equal(t, binding.SessionID, call.session)
		event := decodeInternalBatch(t, call, receipt.EventID)
		require.Len(t, event, 1)
		if req.Message.SourceMessageID == "long" {
			require.Len(t, call.blocks, 1)
		} else {
			require.Contains(t, call.text, `"messageContent"`)
			require.Equal(t, req.Message.Content[0].Text.Text, call.blocks[1].Text)
		}
		require.NotContains(t, call.text, "quotedMessage")
		call.answer <- nativeSubmitAnswer{complete: true}

		item := mcpWork[json.RawMessage](t, topic, "get_message", map[string]string{"messageId": receipt.MessageID})
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"source":"dws","content":[{"type":"text","text":%q}],"threadId":%q}`, receipt.MessageID, req.Message.Content[0].Text.Text, receipt.ThreadID), string(item))
		items := mcpWork[core.Page](t, topic, "list_messages", map[string]any{"threadId": receipt.ThreadID})
		require.JSONEq(t, string(item), string(items.Items[len(items.Items)-1]))
		original := readRecord[core.Message](t, p, "trigger-messages/"+receipt.MessageID)
		require.Equal(t, req.Message.SourceMessageID, original.SourceMessageID)
		require.Empty(t, original.ReplyTarget)
	}

	issue := mcpWork[core.WorkReceipt](t, topic, "create_issue", issueInput(f.dir, "quoted-work")).Issue
	issue = blockers(t, topic, issue, "wait-for-date", human("Confirm the release date"))
	blocker := core.BlockerRef{IssueID: issue.ID, BlockerID: issue.Blockers[0].ID}
	question := mcpWork[core.OutboxItem](t, topic, "send_reply", core.ReplyRequest{
		OperationID: "ask-date", MessageID: msg.MessageID, Content: markdownReply("Which date?"), BlockerRef: &blocker,
	})
	sent := outboxResult(question, "sent", "")
	resultOutbox(t, p, f.token, sent)

	reply := input("matched-quote")
	reply.Message.Content[0].Text.Text = "Tuesday UTC"
	reply.InReplyToOutboxID = question.ID
	answer := submit(t, p, f, reply)
	call := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, call.session)
	require.JSONEq(t, fmt.Sprintf(`{"events":[{"event_id":%q,"kind":"routed_message","refs":[{"kind":"trigger_message","id":%q}],"topic":%s,"messageContent":[{"messageId":%q,"blockCount":1}],"quotedReply":{"outboxId":%q,"blockerRef":{"issueId":%q,"blockerId":%q}},"issue":{"id":%q,"revision":%d,"status":"blocked","blockers":[{"id":%q,"kind":"human","reason":"Confirm the release date"}]}}]}`, answer.EventID, answer.MessageID, topicView, answer.MessageID, question.ID, issue.ID, blocker.BlockerID, issue.ID, issue.Revision, blocker.BlockerID), call.text)
	view := decodeInternalBatch(t, call, answer.EventID)[0]
	var quotedIssue core.Issue
	require.NoError(t, json.Unmarshal(view.Issue, &quotedIssue))
	call.answer <- nativeSubmitAnswer{complete: true}
	resolved := mcpWork[core.WorkReceipt](t, topic, "issue_update_blockers", core.UpdateBlockersRequest{
		OperationID: "resolve-date", IssueID: quotedIssue.ID, ExpectedRevision: quotedIssue.Revision, UnblockedStatus: "pending",
		Resolve: []core.BlockerResolution{{BlockerID: quotedIssue.Blockers[0].ID, Reason: reply.Message.Content[0].Text.Text, MessageID: answer.MessageID}},
	})
	require.Empty(t, resolved.Issue.Blockers)

	long := input("long-router")
	long.Message.ThreadID, long.ReplyTarget = fixtureThreadID("unsubscribed"), nil
	long.Message.Content[0].Text.Text = strings.Repeat("界", 700)
	longReceipt := submit(t, p, f, long)
	longInput := peer.next(t, "turn/start")
	require.Equal(t, routerBinding.SessionID, longInput.session)
	decodeInternalBatch(t, longInput, longReceipt.EventID)
	require.Len(t, longInput.blocks, 1)
	require.Contains(t, longInput.text, `"round":1`)
	longInput.answer <- nativeSubmitAnswer{complete: true}
	type messageReadback struct {
		Content []events.ContentBlock
		Routing struct{ Round int }
	}
	longReadback := mcpWork[messageReadback](t, router, "get_message", map[string]any{"messageId": longReceipt.MessageID, "include": []string{"routing"}})
	require.Equal(t, long.Message.Content[0].Text.Text, longReadback.Content[0].Text.Text)
	require.Equal(t, 1, longReadback.Routing.Round)
}

func TestRoutingTargetRecoveryAndLateReceipt(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := eventFixture(t, endpoint)
	p := f.start()
	router := waitBinding(t, p, "router", "", "ready")
	routerToken := roleToken(t, f, router)

	m := submit(t, p, f, input("independent-targets"))
	route := peer.next(t, "turn/start")
	decodeInternalBatch(t, route, m.EventID)
	route.accept()
	waitRouteStatus(t, p, m.EventID, "sent")
	req := newRoute("two-topics", []string{m.MessageID}, f.dir)
	req.Targets = append(req.Targets, core.RouteTarget{
		Create: &core.NewTopic{Title: "Separate scope", Workspace: f.dir}, MessageIDs: req.MessageIDs,
	})
	decision := decide(t, p, routerToken, req)
	targets := map[string]core.SessionBinding{}
	for _, target := range decision.Targets {
		binding := waitBinding(t, p, "topic", target.TopicID, "ready")
		targets[binding.SessionID] = binding
	}
	confirmed := peer.next(t, "turn/start")
	unconfirmed := peer.next(t, "turn/start")
	a, b := targets[confirmed.session], targets[unconfirmed.session]
	require.NotEmpty(t, a.OwnerID)
	require.NotEmpty(t, b.OwnerID)
	require.NotEqual(t, a.OwnerID, b.OwnerID)
	aID := decodeInternalBatch(t, confirmed)[0].ID
	bID := decodeInternalBatch(t, unconfirmed)[0].ID
	confirmed.accept()
	waitRouteStatus(t, p, aID, "sent")
	waitRouteStatus(t, p, bID, "dispatching")
	p.stop(t, true)
	unconfirmed.accept()

	p = f.start()
	replayed := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, replayed.session)
	decodeInternalBatch(t, replayed, bID)
	require.JSONEq(t, unconfirmed.text, replayed.text)
	waitRouteStatus(t, p, bID, "dispatching")
	aToken, bToken := roleToken(t, f, a), roleToken(t, f, b)
	ret := core.DeclineMessageRequest{EventID: bID, Reason: "The second scope needs Router review"}
	status, raw := requestMCPTool(t, p.endpoint, "decline_message", aToken, ret)
	errorCode(t, status, raw, http.StatusForbidden, "forbidden")
	returned := roleCall(t, p, bToken, "decline_message", ret)
	returnID := readReturnID(t, returned)
	require.JSONEq(t, string(returned), string(roleCall(t, p, bToken, "decline_message", ret)))
	waitRouteStatus(t, p, bID, "superseded")
	replayed.accept()
	routerInput := peer.next(t, "turn/start")
	require.Equal(t, router.SessionID, routerInput.session)
	event := decodeInternalBatch(t, routerInput, returnID)[0]
	require.Equal(t, "route_request", event.Kind)
	require.Nil(t, event.Content)
	require.JSONEq(t, fmt.Sprintf(`{"kind":"trigger_message","id":%q}`, m.MessageID), string(event.Refs[0]))
	require.JSONEq(t, fmt.Sprintf(`{"kind":"internal_event","id":%q}`, bID), string(event.Refs[1]))
	value := roleCall(t, p, routerToken, "get_message", map[string]any{"messageId": m.MessageID, "include": []string{"routing"}})
	var detail struct {
		Routing   struct{ Round int }
		Relations []struct{ Reason string }
	}
	require.NoError(t, json.Unmarshal(value, &detail))
	require.Equal(t, 2, detail.Routing.Round)
	require.Condition(t, func() bool {
		for _, relation := range detail.Relations {
			if relation.Reason == ret.Reason {
				return true
			}
		}
		return false
	})
	routerInput.accept()
	waitRouteStatus(t, p, returnID, "sent")
	require.True(t, waitRouteStatus(t, p, bID, "superseded").Returned)
	require.False(t, waitRouteStatus(t, p, aID, "sent").Returned)

	req.OperationID = "two-topics-reconsidered"
	req.Rounds[m.MessageID] = 2
	req.Targets = []core.RouteTarget{
		{TopicID: a.OwnerID, MessageIDs: req.MessageIDs},
		{TopicID: b.OwnerID, MessageIDs: req.MessageIDs},
	}
	rerouted := decide(t, p, routerToken, req)
	require.Equal(t, aID, rerouted.Targets[0].EventIDs[m.MessageID])
	newID := rerouted.Targets[1].EventIDs[m.MessageID]
	require.NotEqual(t, bID, newID)
	replacement := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, replacement.session)
	decodeInternalBatch(t, replacement, newID)
	replacement.accept()
	waitRouteStatus(t, p, newID, "sent")
	require.JSONEq(t, string(returned), string(roleCall(t, p, bToken, "decline_message", ret)))

	var own core.Page
	raw = roleCall(t, p, bToken, "list_messages", map[string]any{})
	require.NoError(t, json.Unmarshal(raw, &own))
	require.Len(t, own.Items, 1)
	own = page(t, p, "topics/"+b.OwnerID+"/activity?filter=message")
	require.NotEmpty(t, own.Items)
	require.Contains(t, string(own.Items[0]), m.MessageID)
	_, raw = request(t, http.MethodGet, p.endpoint, "/apis/core/v1/threads/"+url.PathEscape(m.ThreadID), "", nil)
	require.Contains(t, string(raw), a.OwnerID)
	require.Contains(t, string(raw), b.OwnerID)
	peer.quiet(t, 300*time.Millisecond)
}
