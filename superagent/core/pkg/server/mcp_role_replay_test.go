package server

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type replayRoleSessionAPI struct {
	transport.API
	archived   map[string]bool
	mismatched string
}

func (api replayRoleSessionAPI) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.SessionID == "" {
		return resource.Session{}, transport.Invalid()
	}
	session := resource.Session{
		Metadata: resource.Metadata{UID: ref.SessionID},
		Status:   resource.SessionStatus{SessionID: ref.SessionID},
	}
	session.Spec.Archived = api.archived[ref.SessionID]
	if ref.SessionID == api.mismatched {
		session.Status.SessionID = "wrong-session"
	}
	return session, nil
}

func replayRoleEndpoint(t *testing.T, api transport.API) string {
	t.Helper()
	rpc, err := transport.New(api, transport.Options{WriteTimeout: 1e9, ServerVersion: "role-replay"})
	require.NoError(t, err)
	server := httptest.NewServer(rpc)
	t.Cleanup(func() {
		rpc.Shutdown()
		server.Close()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
}

func replayMCPPost(
	t *testing.T,
	handler http.Handler,
	role, token, method, tool, args, meta string,
	wantStatus int,
	failure string,
) roleReply {
	t.Helper()
	fields := ""
	if tool != "" {
		fields = `,"name":"` + tool + `","arguments":` + args
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + meta + fields + `}}`
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/apis/mcp/"+role, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set(mcppkg.MethodHeader, method)
	request.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
	if tool != "" {
		request.Header.Set(mcppkg.NameHeader, tool)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if wantStatus == http.StatusForbidden && response.Code == http.StatusOK {
		t.Fatal("foreign role entered MCP endpoint")
	}
	require.Equal(t, wantStatus, response.Code, failure)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"), failure)
	var reply roleReply
	if wantStatus != http.StatusOK {
		var failureBody coreHTTPError
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failureBody), failure)
		require.NotNil(t, failureBody.Error, failure)
		require.Equal(t, map[int]string{401: "unauthorized", 403: "forbidden"}[wantStatus], failureBody.Error.Code, failure)
		return reply
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply), failure)
	return reply
}

func replayToolNames(reply roleReply) []string {
	names := make([]string, 0, len(reply.Result.Tools))
	for _, tool := range reply.Result.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestMCPRoleEndpointReplay(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sessions := &replayRoleSessionAPI{archived: map[string]bool{}}
	api := (&Server{store: store, config: Config{Massd: &MassdConfig{Endpoint: replayRoleEndpoint(t, sessions)}}}).newHTTPAPI()

	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	routerBinding, err := readBinding(ctx, storage.EntClientForTx(tx).SessionBinding)
	require.NoError(t, err)
	issueAID, err := store.issue.Create(ctx, tx, "replay-a", "", issuepkg.CreateRequest{Title: "A", Workspace: t.TempDir()}, model.Now())
	require.NoError(t, err)
	issueBID, err := store.issue.Create(ctx, tx, "replay-b", "", issuepkg.CreateRequest{Title: "B", Workspace: t.TempDir()}, model.Now())
	require.NoError(t, err)
	issueA, err := readBindingByID(ctx, tx, func() string {
		issue, readErr := issuepkg.Read(ctx, tx, issueAID)
		require.NoError(t, readErr)
		return issue.SessionBindingID
	}())
	require.NoError(t, err)
	issueB, err := readBindingByID(ctx, tx, func() string {
		issue, readErr := issuepkg.Read(ctx, tx, issueBID)
		require.NoError(t, readErr)
		return issue.SessionBindingID
	}())
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	readyBinding := func(b *sessionpkg.SessionBinding) {
		t.Helper()
		b.State, b.SessionID, b.SessionUID = "ready", b.ID, b.ID
		b.Name, b.Namespace = "", ""
		tx, err := store.database().BeginTx(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, saveBinding(ctx, tx, *b))
		require.NoError(t, tx.Commit())
	}
	readyBinding(&routerBinding)
	readyBinding(&issueA)
	readyBinding(&issueB)
	createTicket := func(owner sessionpkg.SessionBinding, operation string) (ticketpkg.Ticket, sessionpkg.SessionBinding) {
		t.Helper()
		raw, err := json.Marshal(ticketpkg.CreateTicketRequest{
			OperationID: operation,
			Title:       operation,
			Content:     ticketpkg.Markdown("Start"),
			Template:    store.config.Sessions.Ticket.Templates[0].Name,
		})
		require.NoError(t, err)
		result, err := store.ticket.Command(ctx, ticketBindingFromCore(owner), "create_ticket", raw)
		require.NoError(t, err)
		var receipt ticketpkg.WorkReceipt
		require.NoError(t, json.Unmarshal(result, &receipt))
		require.NotNil(t, receipt.SessionBinding)
		binding := coreBindingFromTicket(*receipt.SessionBinding)
		readyBinding(&binding)
		return receipt.Ticket, binding
	}
	_, ownedBinding := createTicket(issueA, "owned-ticket")
	foreignTicket, foreignBinding := createTicket(issueB, "foreign-ticket")

	tokens := map[string]string{}
	for _, binding := range []sessionpkg.SessionBinding{routerBinding, issueA, issueB, ownedBinding, foreignBinding} {
		var token string
		require.NoError(t, store.database().QueryRowContext(ctx,
			"SELECT token FROM session_bindings WHERE id=?", binding.ID).Scan(&token))
		tokens[binding.ID] = token
	}

	for _, token := range []string{"", "not-a-role-credential"} {
		replayMCPPost(t, api.router, "router", token, "server/discover", "", "", mcpTestMeta, http.StatusUnauthorized, "invalid role credential admitted")
		replayMCPPost(t, api.router, "router", token, "tools/list", "", "", mcpTestMeta, http.StatusUnauthorized, "invalid role credential admitted")
	}

	catalogs := map[string]string{
		"router": `get_internal_event get_issue get_trigger_message ignore_trigger_messages list_internal_events
 list_issues list_trigger_messages reply_trigger_message route_trigger_messages`,
		"issue": `block_ticket cancel_issue cancel_ticket complete_issue complete_ticket create_scheduled_task
 create_ticket decline_trigger_message delete_scheduled_task get_internal_event get_issue get_scheduled_task
 get_ticket get_trigger_message list_internal_events list_tickets list_trigger_messages register_pull_requests
 reopen_issue reopen_ticket reply_trigger_message retitle_issue send_to_ticket supplement_ticket
 unsubscribe_thread update_issue_block update_issue_summary update_scheduled_task`,
		"ticket": `get_internal_event get_ticket get_trigger_message list_internal_events register_pull_requests reply_issue`,
	}
	roleBindings := map[string]sessionpkg.SessionBinding{
		"router": routerBinding,
		"issue":  issueA,
		"ticket": ownedBinding,
	}
	for role, names := range catalogs {
		binding := roleBindings[role]
		reply := replayMCPPost(t, api.router, role, tokens[binding.ID], "tools/list", "", "", mcpTestMeta, http.StatusOK, "role catalog request rejected")
		require.Zero(t, reply.Error.Code, "role catalog request rejected")
		if role == "ticket" && slices.Contains(replayToolNames(reply), "route_trigger_messages") {
			t.Fatal("ticket catalog exposed router tool")
		}
		require.ElementsMatch(t, strings.Fields(names), replayToolNames(reply), "cross-role tool catalog leaked on "+role)
	}
	replayMCPPost(t, api.router, "issue", tokens[ownedBinding.ID], "tools/list", "", "{}", mcpTestMeta, http.StatusForbidden, "cross-role role/path request accepted")
	replayMCPPost(t, api.router, "router", tokens[issueA.ID], "tools/call", "route_trigger_messages", "{}", mcpTestMeta, http.StatusForbidden, "cross-role role/path request accepted")
	crossCall := replayMCPPost(t, api.router, "issue", tokens[issueA.ID], "tools/call", "route_trigger_messages", "{}", mcpTestMeta, http.StatusOK, "cross-role tool call rejected")
	if crossCall.Error.Code == 0 && len(crossCall.Result.StructuredContent) > 0 {
		t.Fatal("issue router tool reached business handler")
	}
	require.Equal(t, -32000, crossCall.Error.Code)
	require.Equal(t, "forbidden", crossCall.Error.Data.Code, "cross-role tool call admitted")

	discover := func(thread string) map[string]string {
		t.Helper()
		meta := mcpTestMeta
		if thread != "" {
			meta = strings.TrimSuffix(meta, "}") + `,"threadId":"` + thread + `"}`
		}
		reply := replayMCPPost(t, api.router, "issue", tokens[issueA.ID], "server/discover", "", "", meta, http.StatusOK, "discover")
		require.Zero(t, reply.Error.Code)
		var identity map[string]string
		require.NoError(t, json.Unmarshal(reply.Result.Meta[mcppkg.BindingMeta], &identity))
		return identity
	}
	baseline := discover("")
	require.Equal(t, issueA.ID, baseline["id"], "discovery returned wrong binding ID")
	require.Equal(t, issueA.OwnerID, baseline["ownerId"], "discovery returned wrong work ID")
	require.Equal(t, map[string]string{"id": issueA.ID, "role": issueA.Role, "ownerId": issueA.OwnerID, "state": issueA.State}, baseline)
	first, second := rand.Text(), rand.Text()
	a, b := discover(first), discover(second)
	if a["threadId"] == first && b["threadId"] == second {
		t.Fatal("client thread values propagated into binding identity")
	}
	require.Equal(t, baseline, a)
	require.Equal(t, baseline, b)
	crossTicket := replayMCPPost(t, api.router, "issue", tokens[issueA.ID], "tools/call", "get_ticket",
		`{"ticketId":"`+foreignTicket.ID+`"}`, mcpTestMeta, http.StatusOK, "foreign ticket request rejected")
	if !crossTicket.Result.IsError {
		var exposed ticketpkg.Ticket
		require.NoError(t, json.Unmarshal(crossTicket.Result.StructuredContent, &exposed))
		require.NotEqual(t, foreignTicket.ID, exposed.ID, "foreign ticket returned to unrelated issue")
	}
	require.True(t, crossTicket.Result.IsError)
	var crossFailure struct {
		Error model.Error `json:"error"`
	}
	require.NoError(t, json.Unmarshal(crossTicket.Result.StructuredContent, &crossFailure))
	require.Equal(t, "not_found", crossFailure.Error.Code, "foreign ticket parameter escaped binding scope")

	sessions.mismatched = issueA.SessionID
	mismatch := replayMCPPost(t, api.router, "issue", tokens[issueA.ID], "tools/call", "get_issue", "{}", mcpTestMeta, http.StatusOK, "session mismatch")
	require.Zero(t, mismatch.Error.Code)
	if !mismatch.Result.IsError {
		var returned issuepkg.Issue
		require.NoError(t, json.Unmarshal(mismatch.Result.StructuredContent, &returned))
		require.NotEqual(t, issueA.OwnerID, returned.ID, "wrong session ID authorized issue read")
	}
	require.NoError(t, json.Unmarshal(mismatch.Result.StructuredContent, &crossFailure))
	require.Equal(t, "stale_binding", crossFailure.Error.Code)
	sessions.mismatched = ""
	sessions.archived[issueA.SessionID] = true
	closed := replayMCPPost(t, api.router, "issue", tokens[issueA.ID], "tools/call", "get_issue", "{}", mcpTestMeta, http.StatusOK, "closed Session call rejected")
	require.True(t, closed.Result.IsError, "closed Session credential admitted by MCP")
	require.NoError(t, json.Unmarshal(closed.Result.StructuredContent, &crossFailure))
	require.Equal(t, "stale_binding", crossFailure.Error.Code, "closed Session credential admitted by MCP")
	delete(sessions.archived, issueA.SessionID)

	setTicketState := func(binding sessionpkg.SessionBinding, state string) {
		t.Helper()
		tx, err := store.database().BeginTx(ctx, nil)
		require.NoError(t, err)
		current, err := readBindingByID(ctx, tx, binding.ID)
		require.NoError(t, err)
		if state == "revoked" {
			retireBinding(&current, model.Now())
		} else {
			current.State = state
		}
		require.NoError(t, saveBinding(ctx, tx, current))
		require.NoError(t, tx.Commit())
	}
	for _, state := range []string{"dormant", "recovering", "revoked"} {
		setTicketState(ownedBinding, state)
		late := replayMCPPost(t, api.router, "ticket", tokens[ownedBinding.ID], "server/discover", "", "", mcpTestMeta, http.StatusOK, "retired binding late discovery rejected")
		require.Equal(t, "stale_binding", late.Error.Data.Code, "retired binding late discovery accepted")
		lateTool := replayMCPPost(t, api.router, "ticket", tokens[ownedBinding.ID], "tools/call", "get_ticket", "{}", mcpTestMeta, http.StatusOK, "retired binding late tool call rejected")
		require.Equal(t, "stale_binding", lateTool.Error.Data.Code, "retired binding late tool call accepted")
	}
}
