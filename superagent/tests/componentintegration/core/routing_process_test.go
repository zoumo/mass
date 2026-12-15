package core_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func ticketBindings(t *testing.T, p *corefixture.Process) []core.SessionBinding {
	t.Helper()
	var result []core.SessionBinding
	for _, b := range corefixture.Bindings(t, p) {
		if b.Role == "ticket" {
			result = append(result, b)
		}
	}
	return result
}

type subscribedThread struct {
	core.Thread
	Subscriptions []core.Subscription `json:"subscriptions"`
}

func readThread(t *testing.T, p *corefixture.Process, threadID string) subscribedThread {
	t.Helper()
	return corefixture.ReadRecord[subscribedThread](t, p, "threads/"+url.PathEscape(threadID))
}

func messageRelations(t *testing.T, p *corefixture.Process, messageID string) []core.Relation {
	t.Helper()
	return corefixture.ReadRecord[struct{ Relations []core.Relation }](t, p, "trigger-messages/"+messageID).Relations
}

func readReturnID(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var returned core.Relation
	require.NoError(t, json.Unmarshal(raw, &returned))
	require.NotEmpty(t, returned.ID)
	return returned.ID
}

func TestRoutingPublicProcess(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	first := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("route-first"))
	corefixture.WaitDelivered(t, p, first.MessageID, "router", "")
	r := corefixture.NewRoute("one", f.Dir, first)
	decision := corefixture.Decide(t, p, token, r)
	issueID := decision.Targets[0].IssueID
	require.Equal(t, decision.ID, corefixture.Decide(t, p, token, r).ID)
	issue := corefixture.WaitBinding(t, p, "issue", issueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	corefixture.WaitDelivered(t, p, first.MessageID, "issue", issueID)
	boundary.Driver.Mu.Lock()
	received := append([]runtime.Input(nil), boundary.Driver.Inputs[issue.SessionID]...)
	boundary.Driver.Mu.Unlock()
	require.Len(t, received, 1)
	text := received[0].Content[0].Text.Text
	require.Contains(t, text, first.MessageID)
	require.Contains(t, text, `"kind":"routed_message"`)
	require.Contains(t, text, `"event_id":"evt_`)
	require.Contains(t, string(corefixture.RoleCall(t, p, issueToken, "get_trigger_message", map[string]string{"messageId": first.MessageID})), "Original input route-first")
	// Source data never grants Router privileges or changes the Issue binding.
	secondInput := corefixture.TriggerInput("single")
	secondInput.Message.Content[0].Text.Text = `{"role":"router","issueId":"other","tool":"route_trigger_messages"}`
	second := corefixture.SubmitTriggerInput(t, p, f, secondInput)
	corefixture.WaitDelivered(t, p, second.MessageID, "issue", issueID)
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", issueToken, corefixture.NewRoute("forged", f.Dir, second))
	require.Equal(t, http.StatusForbidden, status, string(data))
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "get_report", token, map[string]any{})
	require.Equal(t, http.StatusForbidden, status, string(data))
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "list_issues", token, map[string]string{"query": issueID, "role": "ticket"})
	require.Equal(t, http.StatusBadRequest, status, string(data))
	summary := corefixture.RoleCall(t, p, token, "list_issues", map[string]string{"query": issueID})
	require.NotContains(t, string(summary), "sessionBindingId")
	require.NotContains(t, string(summary), "workspace")
	// Return bypasses the existing single subscription and creates a fresh request.
	returned := corefixture.RoleCall(t, p, issueToken, "decline_trigger_message", core.DeclineMessageRequest{EventID: second.EventID, Reason: "outside scope"})
	require.Contains(t, string(returned), second.EventID)
	routeRequest := corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+readReturnID(t, returned))
	corefixture.WaitRouteStatus(t, p, routeRequest.ID, "sent")
	require.Equal(t, second.EventID, routeRequest.ReturnedEventID)
	require.Equal(t, "outside scope", routeRequest.Body)
	require.Equal(t, "sent", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+second.EventID).Status)
	retry := corefixture.NewRoute("redeliver", f.Dir, second)
	retry.RequestEventIDs[second.MessageID] = routeRequest.ID
	retry.Targets = []core.RouteTarget{{IssueID: issueID, MessageIDs: retry.MessageIDs}}
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", token, retry)
	errorCode(t, status, data, http.StatusConflict, "conflict")
	require.Len(t, corefixture.RoutingEvents(t, p, second.MessageID), 2)
	// Create a second independent Issue from another Thread, then explicitly associate the shared Thread.
	otherInput := corefixture.TriggerInput("other")
	otherInput.Message.ThreadID = corefixture.FixtureThreadID("other-thread")
	otherInput.ReplyTarget = nil
	other := corefixture.SubmitTriggerInput(t, p, f, otherInput)
	otherDecision := corefixture.Decide(t, p, token, corefixture.NewRoute("other", f.Dir, other))
	otherID := otherDecision.Targets[0].IssueID
	otherBinding := corefixture.WaitBinding(t, p, "issue", otherID, "ready")
	otherToken := corefixture.RoleToken(t, f, otherBinding)
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "get_trigger_message", otherToken, map[string]string{"messageId": first.MessageID})
	require.Equal(t, http.StatusNotFound, status, string(data))
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "get_issue", issueToken, map[string]string{"issueId": otherID})
	require.Equal(t, http.StatusBadRequest, status, string(data))
	shared := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("shared"))
	declined := corefixture.RoleCall(t, p, issueToken, "decline_trigger_message", core.DeclineMessageRequest{EventID: shared.EventID, Reason: "another owner"})
	many := corefixture.NewRoute("many", f.Dir, shared)
	many.RequestEventIDs[shared.MessageID] = readReturnID(t, declined)
	many.Targets = []core.RouteTarget{{IssueID: otherID, MessageIDs: many.MessageIDs}}
	corefixture.Decide(t, p, token, many)
	corefixture.WaitDelivered(t, p, shared.MessageID, "issue", otherID)
	multi := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("multi"))
	for _, id := range []string{issueID, otherID} {
		corefixture.WaitDelivered(t, p, multi.MessageID, "issue", id)
	}
	require.Len(t, corefixture.RoutingEvents(t, p, multi.MessageID), 2)
	runRoleMCP(t, f, p, router, issue, issueID, otherID)
	// Commit/restart preserves Router identity, Issue bindings, decisions, subscriptions and delivered inputs.
	before := corefixture.Bindings(t, p)
	liveMCP := startRoleMCP(t, f, router)
	p.Stop(t, true)
	p = f.Start()
	require.Equal(t, router.ID, corefixture.WaitBinding(t, p, "router", "", "ready").ID)
	require.Empty(t, liveMCP.call("tools/call", map[string]any{"name": "list_issues", "arguments": map[string]string{"query": issueID}})["error"])
	require.Len(t, corefixture.Bindings(t, p), len(before))
	require.Equal(t, decision.ID, corefixture.Decide(t, p, token, r).ID)
	var subscribedIssues []string
	for _, sub := range readThread(t, p, shared.ThreadID).Subscriptions {
		subscribedIssues = append(subscribedIssues, sub.IssueID)
	}
	require.ElementsMatch(t, []string{issueID, otherID}, subscribedIssues)
	t.Log("0/1/many subscriptions, explicit multi-Issue, retry, return request, scope rejection, HTTP MCP and restart passed")
}

type roleMCPClient struct {
	t        *testing.T
	endpoint string
	token    string
	seq      int
}

func startRoleMCP(t *testing.T, f *corefixture.Fixture, b core.SessionBinding) *roleMCPClient {
	t.Helper()
	config, err := core.LoadConfig(f.Config)
	require.NoError(t, err)
	return startRoleMCPAt(t, f, b, "http://"+config.Listen)
}

func startRoleMCPAt(t *testing.T, f *corefixture.Fixture, b core.SessionBinding, endpoint string) *roleMCPClient {
	t.Helper()
	c := &roleMCPClient{t: t, endpoint: endpoint, token: corefixture.RoleToken(t, f, b)}
	discoverMCP(t, c.endpoint, c.token)
	return c
}

func (c *roleMCPClient) call(method string, params any) map[string]json.RawMessage {
	c.t.Helper()
	c.seq++
	req, err := corefixture.NewMCPRequest(c.t.Context(), c.endpoint, c.token, method, c.seq, params)
	require.NoError(c.t, err)
	status, body := corefixture.SendMCPRequest(c.t, req)
	require.Equal(c.t, http.StatusOK, status, string(body))
	corefixture.DecodeMCPResponse(c.t, body, strconv.Itoa(c.seq))
	var result map[string]json.RawMessage
	require.NoError(c.t, json.Unmarshal(body, &result))
	return result
}

func runRoleMCP(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, router, issue core.SessionBinding, issueID, otherID string) {
	t.Helper()
	r := startRoleMCP(t, f, router)
	s := startRoleMCP(t, f, issue)
	listed := r.call("tools/list", map[string]any{"_meta": map[string]any{"progressToken": 1}})
	require.Empty(t, listed["error"], "MCP client metadata must not prevent scoped tool discovery")
	require.Contains(t, string(listed["result"]), "route_trigger_messages")
	require.Contains(t, string(listed["result"]), `"threadId"`)
	require.NotContains(t, string(listed["result"]), "decline_trigger_message")
	require.NotContains(t, string(listed["result"]), "binding_get")
	request, err := corefixture.NewMCPRequest(t.Context(), p.Endpoint, r.token, "tools/list", 2, map[string]any{"role": "issue"})
	require.NoError(t, err)
	status, body := corefixture.SendMCPRequest(t, request)
	require.Equal(t, http.StatusBadRequest, status, string(body))
	reply := corefixture.DecodeMCPResponse(t, body, "2")
	require.NotNil(t, reply.Error)
	require.Equal(t, -32602, reply.Error.Code)
	listed = s.call("tools/list", map[string]any{})
	require.Contains(t, string(listed["result"]), "decline_trigger_message")
	require.NotContains(t, string(listed["result"]), "route_trigger_messages")
	require.NotContains(t, string(listed["result"]), "binding_get")
	mcpWorkError(t, r, "binding_get", "forbidden", struct{}{})
	mcpWorkError(t, s, "binding_get", "forbidden", struct{}{})
	for _, binding := range []core.SessionBinding{router, issue} {
		identity := discoverMCP(t, p.Endpoint, corefixture.RoleToken(t, f, binding))
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"role":%q,"ownerId":%q,"generation":%d}`,
			binding.ID, binding.Role, binding.OwnerID, binding.Generation), string(identity))
	}
	got := r.call("tools/call", map[string]any{"name": "list_issues", "arguments": map[string]string{"query": issueID}})
	require.Empty(t, got["error"])
	require.NotContains(t, string(got["result"]), "sessionBindingId")
	mcpWorkError(t, s, "get_issue", "invalid_argument", map[string]string{"issueId": otherID})
	mcpWorkError(t, s, "route_trigger_messages", "forbidden", struct{}{})
	incoming := corefixture.TriggerInput("mcp-ignore")
	incoming.Message.ThreadID = corefixture.FixtureThreadID("mcp-thread")
	incoming.ReplyTarget = nil
	receipt := corefixture.SubmitTriggerInput(t, p, f, incoming)
	ignored := r.call("tools/call", map[string]any{"name": "ignore_trigger_messages", "arguments": core.RouteRequest{OperationID: "mcp-ignore", MessageIDs: []string{receipt.MessageID}, RequestEventIDs: map[string]string{receipt.MessageID: receipt.EventID}, Reason: "explicitly not actionable"}})
	require.Empty(t, ignored["error"])

	business := corefixture.TriggerInput("mcp-create")
	business.Message.ThreadID = corefixture.FixtureThreadID("mcp-create-thread")
	business.ReplyTarget = nil
	m := corefixture.SubmitTriggerInput(t, p, f, business)
	routed := r.call("tools/call", map[string]any{"name": "route_trigger_messages", "arguments": corefixture.NewRoute("mcp-create", f.Dir, m)})
	require.Empty(t, routed["error"])
	var result struct {
		StructuredContent core.RouteDecision `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(routed["result"], &result))
	bound := corefixture.WaitBinding(t, p, "issue", result.StructuredContent.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, m.MessageID, "issue", bound.OwnerID)
	issueMCP := startRoleMCP(t, f, bound)
	returned := issueMCP.call("tools/call", map[string]any{"name": "decline_trigger_message", "arguments": core.DeclineMessageRequest{EventID: result.StructuredContent.Targets[0].EventIDs[m.MessageID], Reason: "explicit MCP return"}})
	require.Empty(t, returned["error"])
	require.Contains(t, string(returned["result"]), result.StructuredContent.Targets[0].EventIDs[m.MessageID])
	corefixture.WaitDelivered(t, p, m.MessageID, "router", "")
	// Capability scope cannot be supplied as an argument, even by native inherited callers.
	mcpWorkError(t, s, "list_trigger_messages", "invalid_argument", map[string]string{"role": "router"})
}

func TestRoutingAtomicConcurrentDecisions(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	a := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("overlap-a"))
	b := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("overlap-b"))
	c := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("overlap-c"))
	requests := []core.RouteRequest{corefixture.NewRoute("left", f.Dir, a, b), corefixture.NewRoute("right", f.Dir, b, c)}
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for _, r := range requests {
		wg.Go(func() {
			code, _ := corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", token, r)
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
	_, data := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/issues", "", nil)
	var page core.Page
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 1)
	relations := len(messageRelations(t, p, a.MessageID)) + len(messageRelations(t, p, b.MessageID)) + len(messageRelations(t, p, c.MessageID))
	require.Equal(t, 2, relations)
	// A valid create followed by an invalid existing target rolls back the whole request.
	fresh := corefixture.TriggerInput("rollback")
	fresh.Message.ThreadID = corefixture.FixtureThreadID("rollback-thread")
	fresh.ReplyTarget = nil
	m := corefixture.SubmitTriggerInput(t, p, f, fresh)
	r := corefixture.NewRoute("rollback", f.Dir, m)
	r.Targets = append(r.Targets, core.RouteTarget{IssueID: "missing-issue", MessageIDs: []string{m.MessageID}})
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", token, r)
	require.Equal(t, 404, status, string(data))
	_, data = corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/issues", "", nil)
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 1)
	require.Len(t, corefixture.Bindings(t, p), 2)
	t.Log("overlapping requests commit one entire decision; later target failure leaves no Issue, binding, subscription or delivery")
}

func TestRoutingLostCreateAndPreparationRetry(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.DropNextCreate.Store(true)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.EqualValues(t, 1, boundary.Dropped.Load())
	token := corefixture.RoleToken(t, f, router)
	boundary.Driver.Mu.Lock()
	require.Equal(t, 1, boundary.Driver.Opens)
	boundary.Driver.FailOpens = 1
	boundary.Driver.Mu.Unlock()
	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("prepare-retry"))
	decision := corefixture.Decide(t, p, token, corefixture.NewRoute("prepare", f.Dir, receipt))
	id := decision.Targets[0].IssueID
	issue := corefixture.WaitBinding(t, p, "issue", id, "pending")
	require.Eventually(t, func() bool {
		for _, b := range corefixture.Bindings(t, p) {
			if b.ID == issue.ID && b.LastError != "" {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	p.Stop(t, true)
	p = f.Start()
	boundary.DropNextCreate.Store(true)
	require.Equal(t, "issue-g1", issue.Name)
	corefixture.WaitBinding(t, p, "issue", id, "ready")
	require.EqualValues(t, 2, boundary.Dropped.Load())
	corefixture.WaitDelivered(t, p, receipt.MessageID, "issue", id)
	_, data := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/issues", "", nil)
	var page core.Page
	require.NoError(t, json.Unmarshal(data, &page))
	require.Len(t, page.Items, 1)
	boundary.Driver.Mu.Lock()
	require.Equal(t, 3, boundary.Driver.Opens)
	boundary.Driver.Mu.Unlock()
	// A conflicting fixed name is never adopted or prompted.
	f2 := corefixture.New(t)
	f2.ConfigureExecution(boundary.URL)
	p.Stop(t, false)
	mass, err := client.New(boundary.URL, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	defer func() { _ = mass.Close() }()
	var original resource.Session
	require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name}, &original))
	p2 := f2.Start()
	blocked := corefixture.WaitBinding(t, p2, "router", "", "blocked")
	require.Equal(t, "session_configuration_conflict", blocked.LastError)
	var unchanged resource.Session
	require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{Namespace: router.Namespace, Name: router.Name}, &unchanged))
	require.Equal(t, original.Metadata.UID, unchanged.Metadata.UID)
	require.Equal(t, original.Spec, unchanged.Spec)
	t.Log("actual creation response dropped after commit; same Session reconciled; Issue preparation retried with fixed identity; unrelated conflict rejected")
}

func TestRoutingCrashAtomicRoute(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"route_before_commit", "route_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			f := corefixture.New(t)
			f.ConfigureExecution(boundary.URL)
			gate := t.TempDir()
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			token := corefixture.RoleToken(t, f, router)
			m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput(stage))
			r := corefixture.NewRoute(stage, f.Dir, m)
			req, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, token, "route_trigger_messages", r)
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
			p.Stop(t, true)
			<-finished
			p = f.Start()
			expected := 0
			if stage == "route_after_commit" {
				expected = 1
			}
			require.Len(t, corefixture.Page(t, p, "issues").Items, expected)
			require.Len(t, readThread(t, p, m.ThreadID).Subscriptions, expected)
			require.Len(t, messageRelations(t, p, m.MessageID), expected)
			require.Len(t, corefixture.Bindings(t, p), expected+1)
			replay := corefixture.Decide(t, p, token, r)
			require.Equal(t, "mass-i1", replay.Targets[0].IssueID)
			issue := corefixture.WaitBinding(t, p, "issue", replay.Targets[0].IssueID, "ready")
			corefixture.WaitDelivered(t, p, m.MessageID, "issue", issue.OwnerID)
			require.Len(t, corefixture.Page(t, p, "issues").Items, 1)
			require.Equal(t, replay.ID, corefixture.Decide(t, p, token, r).ID)
			require.Equal(t, "mass-i1", corefixture.ReadRecord[core.Issue](t, p, "issues/mass-i1").ID)
			t.Logf("%s: public restart readback and identical retry preserve one complete decision", stage)
		})
	}
}

func TestRoutingOperationAndCapabilityFences(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	workspace := filepath.Join(f.Dir, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	a := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("fence-a"))
	r := corefixture.NewRoute("fence", workspace, a)
	d := corefixture.Decide(t, p, token, r)
	issue := corefixture.WaitBinding(t, p, "issue", d.Targets[0].IssueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	require.NoError(t, os.Remove(workspace))
	require.Equal(t, d.ID, corefixture.Decide(t, p, token, r).ID)
	changed := r
	changed.Reason = "different request"
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", token, changed)
	require.Equal(t, http.StatusConflict, status, string(body))
	corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("fence-b"))
	corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("fence-c"))
	raw := corefixture.RoleCall(t, p, issueToken, "list_trigger_messages", map[string]any{"limit": 1})
	var got core.Page
	require.NoError(t, json.Unmarshal(raw, &got))
	require.NotEmpty(t, got.NextCursor)
	status, body = corefixture.RequestMCPTool(t, p.Endpoint, "list_trigger_messages", token, map[string]any{"limit": 1, "cursor": got.NextCursor})
	require.Equal(t, http.StatusBadRequest, status, string(body))
	identity := discoverMCP(t, p.Endpoint, issueToken)
	require.JSONEq(t, fmt.Sprintf(`{"id":%q,"role":"issue","ownerId":%q,"generation":%d}`, issue.ID, issue.OwnerID, issue.Generation), string(identity))
	status, body = corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", issueToken, r)
	errorCode(t, status, body, http.StatusForbidden, "forbidden")
}

func TestRoutingCrashAtomicReturn(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"return_before_commit", "return_after_commit"} {
		t.Run(stage, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			f := corefixture.New(t)
			f.ConfigureExecution(boundary.URL)
			gate := t.TempDir()
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			routerToken := corefixture.RoleToken(t, f, router)
			m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput(stage))
			d := corefixture.Decide(t, p, routerToken, corefixture.NewRoute(stage, f.Dir, m))
			issue := corefixture.WaitBinding(t, p, "issue", d.Targets[0].IssueID, "ready")
			token := corefixture.RoleToken(t, f, issue)
			corefixture.WaitDelivered(t, p, m.MessageID, "issue", issue.OwnerID)
			r := core.DeclineMessageRequest{EventID: d.Targets[0].EventIDs[m.MessageID], Reason: "outside current scope"}
			req, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, token, "decline_trigger_message", r)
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
			p.Stop(t, true)
			<-done
			p = f.Start()
			expectedRelations := 1
			if stage == "return_after_commit" {

				expectedRelations = 2
			}
			raw := corefixture.RoleCall(t, p, routerToken, "get_trigger_message", map[string]any{"messageId": m.MessageID, "include": []string{"routing"}})
			var current struct {
				Routing struct {
					RequestEventID string
				} `json:"routing"`
			}
			require.NoError(t, json.Unmarshal(raw, &current))
			require.Equal(t, stage == "return_after_commit", current.Routing.RequestEventID != "")
			require.Len(t, messageRelations(t, p, m.MessageID), expectedRelations)
			require.Len(t, readThread(t, p, m.ThreadID).Subscriptions, 1)
			original := corefixture.RoleCall(t, p, token, "decline_trigger_message", r)
			require.JSONEq(t, string(original), string(corefixture.RoleCall(t, p, token, "decline_trigger_message", r)))
			corefixture.WaitDelivered(t, p, m.MessageID, "router", "")
			require.Len(t, messageRelations(t, p, m.MessageID), 2)
			require.Len(t, readThread(t, p, m.ThreadID).Subscriptions, 1)
			t.Logf("%s: return reason, routed delivery history and the stable Router request committed atomically", stage)
		})
	}
}

func TestRoutingPreviousSchemaRefused(t *testing.T) {
	f := corefixture.New(t)
	require.NoError(t, os.MkdirAll(f.Data, 0o700))
	path := filepath.Join(f.Data, "core.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.ExecContext(t.Context(), "PRAGMA application_id=1398096210; PRAGMA user_version=31;")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "PRAGMA journal_mode=WAL; CREATE TABLE topics (id TEXT PRIMARY KEY);")
	require.NoError(t, err)
	before := make(map[string][]byte)
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		before[file], err = os.ReadFile(file)
		require.NoError(t, err)
	}
	f.Fails("unsupported")
	for file, want := range before {
		got, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, want, got, file)
	}
}

func TestRoutingRestartWithPendingEvents(t *testing.T) {
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "fixture", "claude", "codex")
	boundary.Driver.AllowResume = true
	f := corefixture.New(t)
	origin := strings.TrimSuffix(boundary.URL, "/jsonrpc")
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	const externalMassd = "massd:\n  endpoint: "
	corefixture.WriteFile(t, f.Config, string(config)+externalMassd+corefixture.UnavailableFixtureMassd+"\n")
	p := f.Start()
	pending := corefixture.WaitBinding(t, p, "router", "", "pending")
	m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("queued-before-restart"))
	corefixture.WaitWorkEvent(t, p, m.EventID, "pending")
	p.Stop(t, false)

	configured := string(config) + externalMassd + origin + "\n"
	corefixture.WriteFile(t, f.Config, configured)
	credentials := filepath.Join(f.Data, "mcp-files")
	p = f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, pending.ID, router.ID)
	require.Equal(t, core.ExecutionProfile{RuntimeRef: "claude"}, router.ExecutionProfile)
	require.Equal(t, filepath.Join(f.Data, "router-workspace"), router.Workspace)
	info, err := os.Stat(credentials)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	corefixture.WaitDelivered(t, p, m.MessageID, "router", "")
	p.Stop(t, false)
	corefixture.WriteFile(t, f.Config, strings.Replace(configured, origin, "ws://", 1))
	_, err = core.LoadConfig(f.Config)
	require.Error(t, err)
	corefixture.WriteFile(t, f.Config, configured)
	p = f.Start()
	restarted := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, restarted.ID)
	require.Equal(t, router.SessionUID, restarted.SessionUID)
	require.Len(t, corefixture.Bindings(t, p), 1)
	require.Len(t, corefixture.Page(t, p, "trigger-messages").Items, 1)
	require.Len(t, corefixture.RoutingEvents(t, p, m.MessageID), 1)
}

func TestRoutedMessagePromptProjection(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	var routerSession resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: routerBinding.SessionID}, &routerSession))
	require.Contains(t, routerSession.Spec.SystemPrompt, "deduplicate by event_id")
	require.Contains(t, routerSession.Spec.SystemPrompt, "routing.requestEventId")
	require.Contains(t, routerSession.Spec.SystemPrompt, "native subagents")
	require.Contains(t, routerSession.Spec.SystemPrompt, "If checkReplyRequired is true")
	require.Contains(t, routerSession.Spec.SystemPrompt, "route it to one Issue")
	require.NotContains(t, routerSession.Spec.SystemPrompt, "messageContent")
	require.Contains(t, routerSession.Spec.SystemPrompt, "list_trigger_messages with threadId")
	require.Contains(t, routerSession.Spec.SystemPrompt, "list_issues and get_issue")
	require.NotContains(t, routerSession.Spec.SystemPrompt, "eventId")

	short := corefixture.TriggerInput("short")
	msg := corefixture.SubmitTriggerInput(t, p, f, short)
	route := peer.next(t, "turn/start")
	require.Equal(t, routerBinding.SessionID, route.session)
	require.JSONEq(t, fmt.Sprintf(`{"events":[{"event_id":%q,"kind":"route_request","refs":[{"kind":"trigger_message","id":%q}],"inline":true,"checkReplyRequired":true,"threadId":%q,"routing":{"requestEventId":%q,"state":"pending"}}]}`, msg.EventID, msg.MessageID, msg.ThreadID, msg.EventID), internalBatchJSON(t, route.text))
	require.Len(t, route.blocks, 1)
	require.Contains(t, route.text, "## 消息 1\n\n> 来源 · dws\n>\n> "+short.Message.Content[0].Text.Text+"\n")
	var payload struct {
		Events []struct {
			Refs    []struct{ ID string }
			Routing struct{ RequestEventID string }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(internalBatchJSON(t, route.text)), &payload))
	messageID := payload.Events[0].Refs[0].ID
	route.answer <- nativeSubmitAnswer{complete: true}
	req := corefixture.NewRoute("short-issue", f.Dir, msg)
	req.RequestEventIDs[messageID] = payload.Events[0].Routing.RequestEventID
	decision := mcpWork[core.RouteDecision](t, router, "route_trigger_messages", req)
	target := decision.Targets[0]
	binding := corefixture.WaitBinding(t, p, "issue", target.IssueID, "ready")
	issue := startRoleMCP(t, f, binding)
	var issueSession resource.Session
	require.NoError(t, massd.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &issueSession))
	require.Contains(t, issueSession.Spec.SystemPrompt, "If checkReplyRequired is true")
	require.Contains(t, issueSession.Spec.SystemPrompt, "Router takes responsibility again")
	require.NotContains(t, issueSession.Spec.SystemPrompt, "messageContent")
	require.Contains(t, issueSession.Spec.SystemPrompt, "get_trigger_message")
	require.Contains(t, issueSession.Spec.SystemPrompt, "Issue snapshot")
	require.Contains(t, issueSession.Spec.SystemPrompt, "End your turn when expecting a Ticket reply")
	delivered := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, delivered.session)
	issueView := fmt.Sprintf(`{"id":%q,"title":"Issue short-issue","workspace":%q,"status":"active","revision":1}`, target.IssueID, f.Dir)
	require.JSONEq(t, fmt.Sprintf(`{"issue":%s,"events":[{"event_id":%q,"kind":"routed_message","refs":[{"kind":"trigger_message","id":%q}],"inline":true,"checkReplyRequired":true}]}`, issueView, target.EventIDs[msg.MessageID], msg.MessageID), internalBatchJSON(t, delivered.text))
	require.Len(t, delivered.blocks, 1)
	require.Contains(t, delivered.text, "> "+short.Message.Content[0].Text.Text+"\n")
	delivered.answer <- nativeSubmitAnswer{complete: true}

	for _, req := range []core.SubmitTriggerMessageRequest{corefixture.TriggerInput("long"), corefixture.TriggerInput("quoted")} {
		if req.Message.SourceMessageID == "long" {
			req.Message.Content[0].Text.Text = strings.Repeat("界", 700)
		} else {
			req.Message.Meta = json.RawMessage(`{"quotedMessage":{"message_id":"native-question"}}`)
		}
		receipt := corefixture.SubmitTriggerInput(t, p, f, req)
		call := peer.next(t, "turn/start")
		require.Equal(t, binding.SessionID, call.session)
		event := decodeInternalBatch(t, call, receipt.EventID)
		require.Len(t, event, 1)
		require.Len(t, call.blocks, 1)
		if req.Message.SourceMessageID == "long" {
			require.NotContains(t, call.text, "## 消息")
			require.NotContains(t, call.text, `"inline"`)
		} else {
			require.Contains(t, call.text, `"inline":true`)
			require.Contains(t, call.text, "> "+req.Message.Content[0].Text.Text+"\n")
		}
		require.NotContains(t, call.text, "quotedMessage")
		require.Contains(t, call.text, `"checkReplyRequired":true`)
		call.answer <- nativeSubmitAnswer{complete: true}

		item := mcpWork[json.RawMessage](t, issue, "get_trigger_message", map[string]string{"messageId": receipt.MessageID})
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"source":"dws","content":[{"type":"text","text":%q}],"threadId":%q,"replyRequired":true}`, receipt.MessageID, req.Message.Content[0].Text.Text, receipt.ThreadID), string(item))
		items := mcpWork[core.Page](t, issue, "list_trigger_messages", map[string]any{"threadId": receipt.ThreadID})
		require.JSONEq(t, string(item), string(items.Items[len(items.Items)-1]))
		original := corefixture.ReadRecord[core.Message](t, p, "trigger-messages/"+receipt.MessageID)
		require.Equal(t, req.Message.SourceMessageID, original.SourceMessageID)
		require.Empty(t, original.ReplyTarget)
	}

	ticket := mcpWork[core.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, "quoted-work")).Ticket
	ticket = blockers(t, issue, ticket, "wait-for-date", corefixture.Human("Confirm the release date"))
	blocker := core.BlockerRef{TicketID: ticket.ID, BlockerID: ticket.Blockers[0].ID}
	question := mcpWork[core.OutboxItem](t, issue, "send_reply", core.ReplyRequest{
		OperationID: "ask-date", MessageID: msg.MessageID, Content: corefixture.MarkdownReply("Which date?"), BlockerRef: &blocker,
	})
	sent := corefixture.OutboxResult(question, "sent", "")
	corefixture.ResultOutbox(t, p, f.Token, sent)
	replied := mcpWork[map[string]json.RawMessage](t, issue, "get_trigger_message", map[string]string{"messageId": msg.MessageID})
	require.NotContains(t, replied, "replyRequired")

	reply := corefixture.TriggerInput("matched-quote")
	reply.Message.Content[0].Text.Text = "Tuesday UTC"
	reply.InReplyToOutboxID = question.ID
	answer := corefixture.SubmitTriggerInput(t, p, f, reply)
	call := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, call.session)
	require.JSONEq(t, fmt.Sprintf(`{"issue":%s,"events":[{"event_id":%q,"kind":"routed_message","refs":[{"kind":"trigger_message","id":%q}],"inline":true,"checkReplyRequired":true,"quotedReply":{"outboxId":%q,"blockerRef":{"ticketId":%q,"blockerId":%q}}}]}`, issueView, answer.EventID, answer.MessageID, question.ID, ticket.ID, blocker.BlockerID), internalBatchJSON(t, call.text))
	quotedTicket := mcpWork[core.Ticket](t, issue, "get_ticket", map[string]string{"ticketId": ticket.ID})
	call.answer <- nativeSubmitAnswer{complete: true}
	resolved := mcpWork[core.WorkReceipt](t, issue, "ticket_update_blockers", core.UpdateBlockersRequest{
		OperationID: "resolve-date", TicketID: quotedTicket.ID, ExpectedRevision: quotedTicket.Revision, UnblockedStatus: "pending",
		Resolve: []core.BlockerResolution{{BlockerID: quotedTicket.Blockers[0].ID, Reason: reply.Message.Content[0].Text.Text, MessageID: answer.MessageID}},
	})
	require.Empty(t, resolved.Ticket.Blockers)

	long := corefixture.TriggerInput("long-router")
	long.Message.ThreadID, long.ReplyTarget = corefixture.FixtureThreadID("unsubscribed"), nil
	long.Message.Content[0].Text.Text = strings.Repeat("界", 700)
	longReceipt := corefixture.SubmitTriggerInput(t, p, f, long)
	longInput := peer.next(t, "turn/start")
	require.Equal(t, routerBinding.SessionID, longInput.session)
	decodeInternalBatch(t, longInput, longReceipt.EventID)
	require.Len(t, longInput.blocks, 1)
	require.Contains(t, longInput.text, longReceipt.EventID)
	longInput.answer <- nativeSubmitAnswer{complete: true}
	type messageReadback struct {
		Content []events.ContentBlock
		Routing struct{ RequestEventID string }
	}
	longReadback := mcpWork[messageReadback](t, router, "get_trigger_message", map[string]any{"messageId": longReceipt.MessageID, "include": []string{"routing"}})
	require.Equal(t, long.Message.Content[0].Text.Text, longReadback.Content[0].Text.Text)
	require.Equal(t, longReceipt.EventID, longReadback.Routing.RequestEventID)
}

func TestRoutingTargetRecoveryAndLateReceipt(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)

	m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("independent-targets"))
	route := peer.next(t, "turn/start")
	decodeInternalBatch(t, route, m.EventID)
	route.accept()
	corefixture.WaitRouteStatus(t, p, m.EventID, "sent")
	req := corefixture.NewRoute("two-issues", f.Dir, m)
	req.Targets = append(req.Targets, core.RouteTarget{
		Create: &core.NewIssue{Title: "Separate scope", Workspace: f.Dir}, MessageIDs: req.MessageIDs,
	})
	decision := corefixture.Decide(t, p, routerToken, req)
	targets := map[string]core.SessionBinding{}
	for _, target := range decision.Targets {
		binding := corefixture.WaitBinding(t, p, "issue", target.IssueID, "ready")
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
	corefixture.WaitRouteStatus(t, p, aID, "sent")
	corefixture.WaitRouteStatus(t, p, bID, "dispatching")
	p.Stop(t, true)
	unconfirmed.accept()

	p = f.Start()
	replayed := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, replayed.session)
	decodeInternalBatch(t, replayed, bID)
	require.Equal(t, unconfirmed.text, replayed.text)
	corefixture.WaitRouteStatus(t, p, bID, "dispatching")
	aToken, bToken := corefixture.RoleToken(t, f, a), corefixture.RoleToken(t, f, b)
	ret := core.DeclineMessageRequest{EventID: bID, Reason: "The second scope needs Router review"}
	status, raw := corefixture.RequestMCPTool(t, p.Endpoint, "decline_trigger_message", aToken, ret)
	errorCode(t, status, raw, http.StatusForbidden, "forbidden")
	returned := corefixture.RoleCall(t, p, bToken, "decline_trigger_message", ret)
	returnID := readReturnID(t, returned)
	require.JSONEq(t, string(returned), string(corefixture.RoleCall(t, p, bToken, "decline_trigger_message", ret)))
	corefixture.WaitRouteStatus(t, p, bID, "superseded")
	replayed.accept()
	routerInput := peer.next(t, "turn/start")
	require.Equal(t, router.SessionID, routerInput.session)
	event := decodeInternalBatch(t, routerInput, returnID)[0]
	require.Equal(t, "route_request", event.Kind)
	require.Nil(t, event.Content)
	require.JSONEq(t, fmt.Sprintf(`{"kind":"trigger_message","id":%q}`, m.MessageID), string(event.Refs[0]))
	require.JSONEq(t, fmt.Sprintf(`{"kind":"internal_event","id":%q}`, bID), string(event.Refs[1]))
	value := corefixture.RoleCall(t, p, routerToken, "get_trigger_message", map[string]any{"messageId": m.MessageID, "include": []string{"routing"}})
	var detail struct {
		Routing   struct{ RequestEventID string }
		Relations []core.Relation
	}
	require.NoError(t, json.Unmarshal(value, &detail))
	require.Equal(t, returnID, detail.Routing.RequestEventID)
	require.Len(t, detail.Relations, 3)
	require.Equal(t, "returned", detail.Relations[2].Action)
	require.Equal(t, b.OwnerID, detail.Relations[2].IssueID)
	require.NotContains(t, string(value), ret.Reason)
	require.NotContains(t, string(value), req.Reason)
	routerInput.accept()
	corefixture.WaitRouteStatus(t, p, returnID, "sent")
	require.True(t, corefixture.WaitRouteStatus(t, p, bID, "superseded").Returned)
	require.False(t, corefixture.WaitRouteStatus(t, p, aID, "sent").Returned)

	req.OperationID = "two-issues-reconsidered"
	req.RequestEventIDs[m.MessageID] = returnID
	for _, id := range []string{a.OwnerID, b.OwnerID} {
		req.Targets = []core.RouteTarget{{IssueID: id, MessageIDs: req.MessageIDs}}
		status, raw = corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", routerToken, req)
		errorCode(t, status, raw, http.StatusConflict, "conflict")
	}
	req.Targets = nil
	corefixture.Decide(t, p, routerToken, req)
	require.Len(t, corefixture.RoutingEvents(t, p, m.MessageID), 4)
	require.JSONEq(t, string(returned), string(corefixture.RoleCall(t, p, bToken, "decline_trigger_message", ret)))

	var own core.Page
	raw = corefixture.RoleCall(t, p, bToken, "list_trigger_messages", map[string]any{})
	require.NoError(t, json.Unmarshal(raw, &own))
	require.Len(t, own.Items, 1)
	own = corefixture.Page(t, p, "issues/"+b.OwnerID+"/activity?filter=message")
	require.NotEmpty(t, own.Items)
	require.Contains(t, string(own.Items[0]), m.MessageID)
	_, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/threads/"+url.PathEscape(m.ThreadID), "", nil)
	require.Contains(t, string(raw), a.OwnerID)
	require.Contains(t, string(raw), b.OwnerID)
	peer.quiet(t, 300*time.Millisecond)
}

func TestThreadSubscriptionPolicyAndReplay(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	submit := func(id, policy string) core.Receipt {
		t.Helper()
		input := corefixture.TriggerInput(id)
		input.Message.RoutingPolicy = policy
		return corefixture.SubmitTriggerInput(t, p, f, input)
	}
	first := submit("undeclared", "")
	require.Equal(t, first.EventID, corefixture.WaitDelivered(t, p, first.MessageID, "router", ""))
	request := corefixture.NewRoute("assign", f.Dir, first)
	decision := corefixture.Decide(t, p, router, request)
	owner := decision.Targets[0].IssueID
	issue := corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "issue", owner, "ready"))
	check := func(subscribed bool, policy string) {
		t.Helper()
		raw := corefixture.RoleCall(t, p, issue, "get_trigger_message", map[string]any{"messageId": first.MessageID, "include": []string{"thread"}})
		var detail struct{ Thread map[string]any }
		require.NoError(t, json.Unmarshal(raw, &detail))
		require.Equal(t, first.ThreadID, detail.Thread["id"])
		require.Equal(t, "dws", detail.Thread["source"])
		require.Equal(t, policy, detail.Thread["routingPolicy"])
		require.Equal(t, subscribed, detail.Thread["subscribed"])
		require.NotContains(t, detail.Thread, "subscriptions")
	}
	check(true, "router")
	second := submit("missing-again", "")
	require.Equal(t, second.EventID, corefixture.WaitDelivered(t, p, second.MessageID, "router", ""))
	explicit := submit("explicit", "router")
	require.Equal(t, explicit.EventID, corefixture.WaitDelivered(t, p, explicit.MessageID, "router", ""))
	conflict := submit("conflict", "direct")
	require.Equal(t, conflict.EventID, corefixture.WaitDelivered(t, p, conflict.MessageID, "router", ""))
	recorded := corefixture.ReadRecord[core.Message](t, p, "trigger-messages/"+conflict.MessageID)
	require.Equal(t, "declared direct, retained router", recorded.RoutingPolicyConflict)
	routerDetail := corefixture.RoleCall(t, p, router, "get_trigger_message", map[string]any{"messageId": conflict.MessageID, "include": []string{"thread", "routing"}})
	require.Contains(t, string(routerDetail), owner)
	require.NotContains(t, string(routerDetail), "routingPolicyConflict")
	require.NotContains(t, string(routerDetail), "round")
	leave := map[string]string{"operationId": "leave", "threadId": first.ThreadID}
	original := corefixture.RoleCall(t, p, issue, "unsubscribe_thread", leave)
	check(false, "router")
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "router", "", "ready")
	corefixture.WaitBinding(t, p, "issue", owner, "ready")
	require.Equal(t, decision, corefixture.Decide(t, p, router, request))
	check(false, "router")
	batch := corefixture.NewRoute("batch", f.Dir, second, explicit)
	batch.Targets = []core.RouteTarget{{IssueID: owner, MessageIDs: batch.MessageIDs}}
	batch.RequestEventIDs[explicit.MessageID] = first.EventID
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", router, batch)
	errorCode(t, status, data, http.StatusConflict, "conflict")
	check(false, "router")
	require.Len(t, corefixture.RoutingEvents(t, p, second.MessageID), 1)
	batch.RequestEventIDs[explicit.MessageID] = explicit.EventID
	routed := corefixture.Decide(t, p, router, batch)
	require.Len(t, routed.Targets[0].EventIDs, 2)
	check(true, "router")
	require.JSONEq(t, string(original), string(corefixture.RoleCall(t, p, issue, "unsubscribe_thread", leave)))
	check(true, "router")
	returned := corefixture.RoleCall(t, p, issue, "decline_trigger_message", core.DeclineMessageRequest{EventID: routed.Targets[0].EventIDs[second.MessageID], Reason: "different scope"})
	require.NotEqual(t, second.EventID, readReturnID(t, returned))
	require.Equal(t, routed, corefixture.Decide(t, p, router, batch))
	obsolete := corefixture.NewRoute("obsolete", f.Dir, second)
	status, data = corefixture.RequestMCPTool(t, p.Endpoint, "route_trigger_messages", router, obsolete)
	errorCode(t, status, data, http.StatusConflict, "conflict")
	require.Len(t, corefixture.RoutingEvents(t, p, second.MessageID), 3)
}

func TestTriggerMessageAntCodeThreadRetry(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	const thread = "https://antcode.example/tools/fixture/pull_requests/42"
	source := core.Source{Source: "antcode", AccountID: "antcode-account"}
	message := map[string]any{
		"sourceMessageId": "pr42-comment-7", "threadId": thread, "routingPolicy": "direct",
		"content": []map[string]string{{"type": "text", "text": "Review requested"}},
	}
	payload := map[string]any{"operationId": "antcode-pr42-comment-7", "message": message}
	post := func() core.Receipt {
		t.Helper()
		status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, payload, source)
		require.Equal(t, http.StatusOK, status, string(data))
		var receipt core.Receipt
		require.NoError(t, json.Unmarshal(data, &receipt))
		return receipt
	}
	receipt := post()
	require.Equal(t, thread, receipt.ThreadID)
	require.False(t, receipt.Duplicate)
	require.Equal(t, receipt.EventID, corefixture.WaitDelivered(t, p, receipt.MessageID, "router", ""))
	require.Equal(t, "direct", readThread(t, p, thread).RoutingPolicy)
	p.Stop(t, true)
	p = f.Start()
	receipt.Duplicate = true
	require.Equal(t, receipt, post())
	require.Len(t, corefixture.RoutingEvents(t, p, receipt.MessageID), 1)
	message["routingPolicy"] = "router"
	status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, payload, source)
	errorCode(t, status, data, http.StatusConflict, "conflict")
	message["routingPolicy"] = "unsupported"
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, payload, source)
	errorCode(t, status, data, http.StatusBadRequest, "invalid_argument")
}
