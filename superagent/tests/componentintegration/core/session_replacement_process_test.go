package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestAutomaticSessionReplacementWithoutClose(t *testing.T) {
	for _, scenario := range []struct {
		name, role string
		codeMode   bool
	}{
		{name: "issue", role: "issue"},
		{name: "ticket", role: "ticket"},
		{name: "issue-code-mode", role: "issue", codeMode: true},
		{name: "ticket-code-mode", role: "ticket", codeMode: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			testAutomaticSessionReplacementWithoutClose(t, scenario.role, scenario.codeMode)
		})
	}
}

func testAutomaticSessionReplacementWithoutClose(t *testing.T, role string, codeMode bool) {
	t.Helper()
	peer := newNativeSubmitPeer(t)
	relay := corefixture.BuildCodexRelay(t)
	massEndpoint, mass, _ := corefixture.StartNativeMASSD(t, corefixture.BuildMASSD(t), resource.RuntimeSpec{
		Type: "codex", Config: runtime.Config{"launch": map[string]any{
			"executable": relay, "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.listener.Addr().String()}),
		}},
	})
	peer.mass = mass
	var failRecovery, dropCreate atomic.Bool
	var failed, createCalls, closeCalls, historyFailures atomic.Int32
	createResponse, releaseResponse := make(chan struct{}), make(chan struct{})
	isolating, releaseIsolation := make(chan struct{}), make(chan struct{})
	unblockIsolation := sync.OnceFunc(func() { close(releaseIsolation) })
	defer unblockIsolation()
	var isolationReads atomic.Int32
	release := sync.OnceFunc(func() { close(releaseResponse) })
	defer release()
	dropProxy := corefixture.DropRPCResponse(t, massEndpoint, func(method string) bool {
		if method == "session/close" {
			closeCalls.Add(1)
		}
		return method == "session/create" && dropCreate.Load() && createCalls.Add(1) == 1
	}, func() {
		close(createResponse)
		<-releaseResponse
	})
	proxy := corefixture.ControlRPC(t, dropProxy, func(method string) (string, string, bool) {
		if failRecovery.Load() {
			switch method {
			case "session/unarchive", "session/resume":
				failed.Add(1)
				return "conflict", runtime.ResumeReasonRuntimeUnavailable, true
			case "session/history":
				historyFailures.Add(1)
				return "unavailable", "fixture_native_history_unavailable", true
			}
		}
		return "", "", false
	}, func(method string) {
		if method == "runtime/get" && dropCreate.Load() && isolationReads.Add(1) == 2 {
			close(isolating)
			<-releaseIsolation
		}
	})
	fixture, operatorFile := corefixture.EventFixture(t, proxy)
	config, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	settings := strings.Replace(string(config), "idleReminderDelay: 20ms", "idleReminderDelay: 1m", 1)
	if codeMode {
		settings += "features:\n  codeModeCoreTools: true\n"
	}
	corefixture.WriteFile(t, fixture.Config, settings)
	operator, err := os.ReadFile(operatorFile)
	require.NoError(t, err)
	process := fixture.Start()
	db := issueRecoveryDB(t, fixture)
	companion := corefixture.WaitBinding(t, process, "router", "", "ready")
	router := startRoleMCP(t, fixture, companion)
	owner, message := nativeWorkIssue(t, fixture, process, peer, router, "replacement-"+role)
	original := owner
	oldID := corefixture.WaitDelivered(t, process, message.MessageID, "issue", owner.OwnerID)
	foreignEventID := message.EventID
	var ticket ticketpkg.Ticket
	var summaryEventID string
	if role == "ticket" {
		foreignEventID = oldID
		ownerToken := corefixture.RoleToken(t, fixture, owner)
		request := corefixture.TicketInput(fixture.Dir, "replacement-work")
		request.Content = corefixture.WorkContent("Continue the Ticket checks")
		work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, ownerToken, "create_ticket", request)
		require.NotNil(t, work.SessionBinding)
		original = corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
		start := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, original.SessionID), start.session)
		start.answer <- nativeSubmitAnswer{complete: true}
		oldID, ticket = work.NotificationEventID, work.Ticket
		waitInternalEvent(t, fixture, oldID, "sent")
	} else {
		updated := mcpWork[issuepkg.Issue](t, startRoleMCP(t, fixture, owner), "update_issue_summary", map[string]any{
			"operationId": "record-replacement-progress", "expectedRevision": 1,
			"summary": corefixture.MarkdownReply("Design reviewed"),
		})
		require.Greater(t, updated.Revision, 1)
		var recordOnly bool
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT event_id, delivery_status IS NULL FROM internal_events
 WHERE sender_kind='issue' AND sender_id=? AND kind='issue_summary_updated'`, owner.OwnerID).Scan(&summaryEventID, &recordOnly))
		require.True(t, recordOnly)
	}
	previousToken := corefixture.RoleToken(t, fixture, original)
	require.Eventually(t, func() bool {
		var observed rpcwire.SessionV7
		return rpcfixture.SaveResult(&observed)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: original.Namespace, Name: original.Name})) == nil && observed.Status.State == "idle"
	}, 5*time.Second, 50*time.Millisecond)
	process.Stop(t, false)
	if role == "issue" && !codeMode {
		_, err = db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_remove(body,'$.runtimeGeneration') WHERE id=?`, original.ID)
		require.NoError(t, err)
	}
	closeReleasedIssueSession(t, mass, original)
	if role == "ticket" {
		var archived rpcwire.SessionV7
		require.NoError(t, rpcfixture.SaveResult(&archived)(mass.ArchiveSessionV7(t.Context(), resource.SessionRef{Namespace: original.Namespace, Name: original.Name}, false)))
		require.True(t, archived.Spec.Archived)
	}
	var running resource.Runtime
	require.NoError(t, mass.GetRuntime(t.Context(), original.RuntimeRef, &running))
	require.Equal(t, "running", running.Status.State)
	require.Equal(t, original.RuntimeUID, running.Metadata.UID)
	const firstID, secondID, unknownID = "evt-new-first", "evt-new-second", "evt-unknown-side-effect"
	for _, id := range []string{unknownID, firstID, secondID} {
		result, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs,attempts)
 SELECT ?1,kind,sender_kind,sender_id,receiver_kind,receiver_id,?2,1,CASE WHEN ?1=?3 THEN 'dispatching' ELSE 'pending' END,content,refs,
 CASE WHEN ?1=?3 THEN json_array(json_object('id','lost','bindingId',?4,'sessionId',?5,'sessionUid',?6,'outcome','transport_unknown')) ELSE '[]' END
 FROM internal_events WHERE event_id=?7`, id, model.Now(), unknownID, original.ID, original.SessionID, original.Namespace+"/"+original.Name, oldID)
		require.NoError(t, err)
		changed, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, changed)
	}
	failRecovery.Store(true)
	process = fixture.Start()
	var startedAt string
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		if current.Recovery == nil || current.Recovery.ResumeStartedAt == "" || failed.Load() == 0 {
			return false
		}
		startedAt = current.Recovery.ResumeStartedAt
		return true
	}, 10*time.Second, 50*time.Millisecond)
	process.Stop(t, false)
	process = fixture.Start()
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return strings.HasPrefix(current.LastError, "session_writer_isolation_unconfirmed")
	}, 23*time.Second, 100*time.Millisecond, "owner release alone must not authorize replacement")
	current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
	require.Nil(t, current.Close)
	require.Empty(t, current.RetiredAt)
	require.Equal(t, startedAt, current.Recovery.ResumeStartedAt)
	waitInternalEvent(t, fixture, firstID, "pending")
	require.Zero(t, closeCalls.Load(), "no Close without a verified native owner")
	var sibling rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&sibling)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: companion.Namespace, Name: companion.Name})))
	require.Equal(t, companion.Namespace+"/"+companion.Name, sibling.Metadata.Namespace+"/"+sibling.Metadata.Name)
	require.Equal(t, "idle", string(sibling.Status.State), "Core must not stop a shared Runtime just to replace one Session")

	var stopped resource.Runtime
	require.NoError(t, mass.StopRuntime(t.Context(), original.RuntimeRef, &stopped))
	require.Equal(t, "stopped", stopped.Status.State)
	require.Equal(t, running.Metadata.UID, stopped.Metadata.UID)
	dropCreate.Store(true)
	select {
	case <-isolating:
	case <-time.After(25 * time.Second):
		t.Fatal("Core did not recheck runtime isolation")
	}
	status, reply := corefixture.Request(t, http.MethodPost, process.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/recoveries",
		strings.TrimSpace(string(operator)), map[string]any{
			"operationId": "concurrent-manual", "mode": "replace",
			"acceptPossibleDuplicate": true, "reconciliation": "reviewed while automatic recovery owns the binding",
		})
	errorCode(t, status, reply, http.StatusConflict, "conflict")
	require.Contains(t, string(reply), "in flight")
	unblockIsolation()
	select {
	case <-createResponse:
	case <-time.After(27 * time.Second):
		t.Fatal("Core did not create the replacement after observing confirmed release")
	}
	process.Stop(t, true)
	release()
	if role == "ticket" {
		result, err := db.ExecContext(t.Context(), `DELETE FROM internal_events WHERE kind='session_handoff' AND receiver_kind='ticket' AND receiver_id=?`, ticket.ID)
		require.NoError(t, err)
		deleted, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
	}
	process = fixture.Start()
	retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
	require.Equal(t, "revoked", retired.State)
	require.NotNil(t, retired.Close)
	require.Contains(t, retired.Close.Method, "runtime_stopped_uid:")
	require.NotNil(t, retired.Recovery)
	identity := original.OwnerID
	if role == "ticket" {
		identity = retired.Recovery.ReplacementSessionBindingID
	}
	ready := corefixture.WaitBinding(t, process, role, identity, "ready")
	require.Equal(t, retired.Recovery.ReplacementSessionBindingID, ready.ID)
	require.Equal(t, retired.Recovery.ReplacementName, ready.Name)
	require.NotEqual(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
	require.Equal(t, original.ID, ready.PreviousSessionBindingID)
	require.EqualValues(t, 1, createCalls.Load(), "lost Create must be looked up by the reserved name")
	var sessions rpcwire.SessionPageV7
	require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: ready.Namespace, Limit: 30}, &sessions))
	var replacements int
	for _, item := range sessions.Items {
		if item.Metadata.Name != ready.Name {
			continue
		}
		replacements++
		require.Equal(t, ready.Namespace+"/"+ready.Name, item.Metadata.Namespace+"/"+item.Metadata.Name)
		require.NotNil(t, item.Spec.MCPServers)
		var servers []string
		for _, server := range *item.Spec.MCPServers {
			servers = append(servers, server.Name)
		}
		if codeMode {
			require.NotContains(t, servers, "superagent-"+role)
		} else {
			require.Contains(t, servers, "superagent-"+role)
		}
	}
	require.Equal(t, 1, replacements)

	first := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ready.SessionID), first.session)
	decodeInternalBatch(t, first, firstID, secondID)
	require.NotContains(t, first.text, "## 接替说明")
	require.NotContains(t, first.text, unknownID)
	var summary string
	if codeMode {
		summary = checkReplacementCodeModeHistory(t, fixture, ready, original, oldID, foreignEventID)
	} else {
		summary = checkReplacementHistoryTools(t, fixture, process, ready, oldID)
	}
	for _, expected := range []string{
		"你正在接替前一个 Session 继续处理", "revision", "已确认接收", oldID, "待核实副作用", unknownID,
		"nextCursor", `{"cursor":"…"}`,
	} {
		require.Contains(t, summary, expected)
	}
	if codeMode {
		for _, expected := range []string{
			`mass-superagent.execute({"tool":"list_internal_events","arguments":{}})`,
			`mass-superagent.execute({"tool":"get_internal_event","arguments":{"event_id":"…"}})`,
		} {
			require.Contains(t, summary, expected)
		}
		require.NotContains(t, summary, "list_internal_events({})")
		require.NotContains(t, summary, `get_internal_event({"event_id":`)
	} else {
		require.Contains(t, summary, "list_internal_events({})")
		require.Contains(t, summary, `get_internal_event({"event_id":"…"})`)
		require.NotContains(t, summary, "mass-superagent.execute")
	}
	if role == "ticket" {
		require.Contains(t, summary, "Core 历史存在缺失或不可读记录")
	} else {
		require.Contains(t, summary, "issue_summary_updated（"+summaryEventID+"）")
		require.NotContains(t, summary, "### 记录缺口")
	}
	require.LessOrEqual(t, len(first.text), 64*1024)
	for _, private := range []string{"previousBindingId", "previousSessionBindingId", "currentBindingId", "currentSessionBindingId", "generation", original.ID, ready.ID} {
		require.NotContains(t, first.text, private)
		require.NotContains(t, summary, private)
	}
	first.answer <- nativeSubmitAnswer{complete: true}
	for _, id := range []string{firstID, secondID} {
		waitInternalEvent(t, fixture, id, "sent")
	}
	status, body := corefixture.Request(t, http.MethodGet, process.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/history", "", nil)
	require.NotEqual(t, http.StatusOK, status, string(body))
	require.Positive(t, historyFailures.Load())
	tool, args := "create_ticket", any(corefixture.TicketInput(fixture.Dir, "denied-old-writer"))
	if role == "ticket" {
		tool, args = "reply_issue", map[string]any{"operationId": "denied-old-writer", "ticketId": ticket.ID}
	}
	status, reply = corefixture.RequestMCPTool(t, process.Endpoint, tool, previousToken, args)
	errorCode(t, status, reply, http.StatusConflict, "stale_binding")

	const followup = "evt-after-first-handoff"
	_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs)
 SELECT ?,kind,sender_kind,sender_id,receiver_kind,receiver_id,?,1,'pending',content,refs
 FROM internal_events WHERE event_id=?`, followup, model.Now(), oldID)
	require.NoError(t, err)
	later := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ready.SessionID), later.session)
	decodeInternalBatch(t, later, followup)
	require.NotContains(t, later.text, "你正在接替前一个 Session")
	require.NotContains(t, later.text, unknownID)
	later.answer <- nativeSubmitAnswer{complete: true}
	waitInternalEvent(t, fixture, followup, "sent")
	process.Stop(t, false)
}

func checkReplacementHistoryTools(t *testing.T, fixture *corefixture.Fixture, process *corefixture.Process, binding sessionpkg.SessionBinding, oldID string) string {
	t.Helper()
	token := corefixture.RoleToken(t, fixture, binding)
	discovery, err := corefixture.NewMCPRequest(t.Context(), process.Endpoint, token, "tools/list", "schema", nil)
	require.NoError(t, err)
	status, body := corefixture.SendMCPRequest(t, discovery)
	require.Equal(t, http.StatusOK, status, string(body))
	response := corefixture.DecodeMCPResponse(t, body, `"schema"`)
	require.Nil(t, response.Error)
	var schema struct {
		Tools []struct {
			Name        string
			InputSchema struct{ Properties map[string]json.RawMessage }
		}
	}
	require.NoError(t, json.Unmarshal(response.Result, &schema))
	properties := map[string]map[string]json.RawMessage{}
	for _, tool := range schema.Tools {
		properties[tool.Name] = tool.InputSchema.Properties
	}
	require.Contains(t, properties["list_internal_events"], "limit")
	require.Contains(t, properties["list_internal_events"], "cursor")
	require.Contains(t, properties["get_internal_event"], "event_id")
	call := func(tool string, args map[string]any) corefixture.MCPTestToolResult {
		request, err := corefixture.NewMCPToolRequest(t.Context(), process.Endpoint, token, tool, args)
		require.NoError(t, err)
		status, body := corefixture.SendMCPRequest(t, request)
		require.Equal(t, http.StatusOK, status, string(body))
		response := corefixture.DecodeMCPResponse(t, body, "1")
		require.Nil(t, response.Error)
		var result corefixture.MCPTestToolResult
		require.NoError(t, json.Unmarshal(response.Result, &result))
		return result
	}
	checkReplacementEventReads(t, oldID, call)
	return readReplacementSummary(t, binding, call)
}

func checkReplacementCodeModeHistory(t *testing.T, fixture *corefixture.Fixture, binding, retired sessionpkg.SessionBinding, oldID, foreignID string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := corefixture.Command(ctx, corefixture.BuildCoreWithGates(t), "mcp", "--bridge-file", filepath.Join(fixture.Data, "mcp-bridge.json"))
	client := mcp.NewClient(&mcp.Implementation{Name: "replacement-history-test", Version: "1"}, nil)
	bridge, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, bridge.Close()) }()
	list, err := bridge.ListTools(ctx, nil)
	require.NoError(t, err)
	var tools []string
	for _, tool := range list.Tools {
		tools = append(tools, tool.Name)
	}
	require.ElementsMatch(t, []string{"execute", "describe", "search_tools"}, tools)
	execute := func(sessionID, tool string, args map[string]any) corefixture.MCPTestToolResult {
		result, err := bridge.CallTool(ctx, &mcp.CallToolParams{
			Meta: mcp.Meta{mcppkg.CodexThreadMetaKey: sessionID}, Name: "execute",
			Arguments: map[string]any{"tool": tool, "arguments": args},
		})
		require.NoError(t, err)
		raw, err := json.Marshal(result.StructuredContent)
		require.NoError(t, err)
		return corefixture.MCPTestToolResult{StructuredContent: raw, IsError: result.IsError}
	}
	call := func(tool string, args map[string]any) corefixture.MCPTestToolResult {
		return execute(binding.SessionID, tool, args)
	}
	missing := checkReplacementEventReads(t, oldID, call)
	foreign := call("get_internal_event", map[string]any{"event_id": foreignID})
	require.Equal(t, missing, corefixture.DecodeMCPToolError(t, foreign))
	selector := call("list_internal_events", map[string]any{"issueId": "unrelated-issue"})
	require.Equal(t, "invalid_argument", corefixture.DecodeMCPToolError(t, selector).Code)
	for _, sessionID := range []string{"", retired.SessionID} {
		stale := execute(sessionID, "list_internal_events", map[string]any{})
		require.Equal(t, "failed_precondition", corefixture.DecodeMCPToolError(t, stale).Code)
	}
	return readReplacementSummary(t, binding, call)
}

func readReplacementSummary(t *testing.T, binding sessionpkg.SessionBinding, call func(string, map[string]any) corefixture.MCPTestToolResult) string {
	t.Helper()
	id := model.CreationKey("evt", "session_handoff", binding.ID)
	reply := call("get_internal_event", map[string]any{"event_id": id})
	require.False(t, reply.IsError, "%s", reply.StructuredContent)
	require.NotContains(t, string(reply.StructuredContent), "internal_info")
	var result struct {
		ID      string `json:"event_id"`
		Content struct {
			Type string
			Data struct{ Text string }
		}
		SentAt *string `json:"sent_at"`
	}
	require.NoError(t, json.Unmarshal(reply.StructuredContent, &result))
	require.Equal(t, id, result.ID)
	require.Equal(t, "markdown", result.Content.Type)
	require.Nil(t, result.SentAt)
	return result.Content.Data.Text
}

func checkReplacementEventReads(t *testing.T, oldID string, call func(string, map[string]any) corefixture.MCPTestToolResult) model.Error {
	t.Helper()
	first := call("list_internal_events", map[string]any{})
	require.False(t, first.IsError, "%s", first.StructuredContent)
	require.Contains(t, string(first.StructuredContent), `"events"`)
	var ids []string
	args := map[string]any{"limit": 1}
	for range 15 {
		result := call("list_internal_events", args)
		require.False(t, result.IsError, "%s", result.StructuredContent)
		var page struct {
			Events     []corefixture.InternalEvent `json:"events"`
			NextCursor string                      `json:"nextCursor"`
		}
		require.NoError(t, json.Unmarshal(result.StructuredContent, &page))
		require.Len(t, page.Events, 1)
		ids = append(ids, page.Events[0].ID)
		if page.NextCursor == "" {
			break
		}
		require.Contains(t, string(result.StructuredContent), `"nextCursor"`)
		args["cursor"] = page.NextCursor
	}
	require.Greater(t, len(ids), 1)
	require.Contains(t, ids, oldID)
	detail := call("get_internal_event", map[string]any{"event_id": oldID})
	require.False(t, detail.IsError, "%s", detail.StructuredContent)
	require.Contains(t, string(detail.StructuredContent), `"event_id":"`+oldID+`"`)
	require.NotContains(t, string(detail.StructuredContent), "internal_info")
	missing := call("get_internal_event", map[string]any{"event_id": "missing-event"})
	failure := corefixture.DecodeMCPToolError(t, missing)
	require.Equal(t, "not_found", failure.Code)
	return failure
}
