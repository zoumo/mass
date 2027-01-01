package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type roleReply struct {
	Error struct {
		Code int
		Data model.Error
	}
	Result struct {
		Meta       map[string]json.RawMessage `json:"_meta"`
		CacheScope string
		TTL        *int `json:"ttlMs"`
		Tools      []struct {
			Name        string
			InputSchema json.RawMessage
		}
		IsError           bool
		StructuredContent json.RawMessage
	}
}

func TestMCPRoleEndpoints(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sessions := roleSessionAPI{sessions: make(map[string]resource.Session)}
	api := (&Server{store: store, config: Config{Massd: &MassdConfig{Endpoint: roleSessionEndpoint(t, sessions)}}}).newHTTPAPI()
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	router, err := readBinding(ctx, storage.EntClientForTx(tx).SessionBinding)
	require.NoError(t, err)
	id, err := store.issue.Create(ctx, tx, "issue", issuepkg.CreateRequest{Title: "Issue", Workspace: t.TempDir()}, model.Now())
	require.NoError(t, err)
	issue, err := issuepkg.Read(ctx, tx, id)
	require.NoError(t, err)
	owner, err := readBindingByID(ctx, tx, issue.SessionBindingID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	ready := func(b *sessionpkg.SessionBinding) {
		t.Helper()
		b.State, b.SessionID, b.SessionUID = "ready", b.ID, b.Namespace+"/"+b.Name
		sessions.register(*b)
		tx, err := store.database().BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		require.NoError(t, saveBinding(ctx, tx, *b))
		require.NoError(t, tx.Commit())
	}
	ready(&router)
	ready(&owner)
	create := func(op string) sessionpkg.SessionBinding {
		t.Helper()
		raw, err := json.Marshal(ticketpkg.CreateTicketRequest{OperationID: op, Title: op, Content: ticketpkg.Markdown("Start"), Template: store.config.Sessions.Ticket.Templates[0].Name})
		require.NoError(t, err)
		result, err := store.ticket.Command(ctx, ticketBindingFromCore(owner), "create_ticket", raw)
		require.NoError(t, err)
		var receipt ticketpkg.WorkReceipt
		require.NoError(t, json.Unmarshal(result, &receipt))
		require.NotNil(t, receipt.SessionBinding)
		binding := coreBindingFromTicket(*receipt.SessionBinding)
		ready(&binding)
		return binding
	}
	first, second := create("first"), create("second")
	tokens := map[string]string{"invalid": "invalid"}
	for _, b := range []sessionpkg.SessionBinding{router, owner, first, second} {
		var token string
		require.NoError(t, store.database().QueryRowContext(ctx, "SELECT token FROM session_bindings WHERE id=?", b.ID).Scan(&token))
		tokens[b.ID] = token
	}

	post := func(t *testing.T, role, bindingID, method, tool, args string, status int) roleReply {
		t.Helper()
		fields := ""
		if tool != "" {
			fields = `,"name":"` + tool + `","arguments":` + args
		}
		body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + mcpTestMeta + fields + `}}`
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/apis/mcp/"+role, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(mcppkg.MethodHeader, method)
		req.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
		if tool != "" {
			req.Header.Set(mcppkg.NameHeader, tool)
		}
		if bindingID != "" {
			req.Header.Set("Authorization", "Bearer "+tokens[bindingID])
		}
		rec := httptest.NewRecorder()
		api.router.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var reply roleReply
		if status != http.StatusOK {
			var failure coreHTTPError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &failure))
			require.NotNil(t, failure.Error)
			require.Equal(t, map[int]string{401: "unauthorized", 403: "forbidden"}[status], failure.Error.Code)
			return reply
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
		if reply.Error.Code == 0 {
			require.JSONEq(t, `{"name":"superagent-`+role+`","version":"v1"}`, string(reply.Result.Meta[mcp.MetaKeyServerInfo]))
			if method != "tools/call" {
				require.Equal(t, "private", reply.Result.CacheScope)
				require.NotNil(t, reply.Result.TTL)
				require.Zero(t, *reply.Result.TTL)
			}
		}
		return reply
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
	for role, names := range catalogs {
		require.NotNil(t, api.huma.OpenAPI().Paths["/apis/mcp/"+role])
		operation := api.huma.OpenAPI().Paths["/apis/mcp/"+role].Post
		require.NotNil(t, operation)
		require.Equal(t, map[string]string{"router": "callRouterMcp", "issue": "callIssueMcp", "ticket": "callTicketMcp"}[role], operation.OperationID)
		require.Equal(t, bearerSecurity(roleBearer), operation.Security)
		for _, b := range []sessionpkg.SessionBinding{router, owner, first, second} {
			for _, method := range []string{"server/discover", "tools/list", "tools/call"} {
				t.Run(role+"/"+b.Role+"-"+b.OwnerID+"/"+method, func(t *testing.T) {
					tool := ""
					if method == "tools/call" {
						tool = map[string]string{"router": "list_issues", "issue": "get_issue", "ticket": "get_ticket"}[b.Role]
					}
					if role != b.Role {
						post(t, role, b.ID, method, tool, "{}", 403)
						return
					}
					reply := post(t, role, b.ID, method, tool, "{}", 200)
					require.Zero(t, reply.Error.Code)
					switch method {
					case "server/discover":
						identity := map[string]any{"id": b.ID, "role": b.Role, "ownerId": b.OwnerID, "state": b.State}
						if role == "ticket" {
							identity["issueId"] = id
							identity["ticketId"] = b.OwnerID
						}
						want, err := json.Marshal(identity)
						require.NoError(t, err)
						require.JSONEq(t, string(want), string(reply.Result.Meta["mass.dev/session-binding"]))
					case "tools/list":
						checkRoleCatalog(t, role, names, reply)
					case "tools/call":
						require.False(t, reply.Result.IsError, string(reply.Result.StructuredContent))
						if role == "ticket" {
							var receipt ticketpkg.WorkReceipt
							require.NoError(t, json.Unmarshal(reply.Result.StructuredContent, &receipt))
							require.Equal(t, b.OwnerID, receipt.Ticket.ID)
						}
					}
				})
			}
		}
		for _, bad := range []string{"", "invalid"} {
			post(t, role, bad, "server/discover", "", "", 401)
			post(t, role, bad, "tools/list", "", "", 401)
			post(t, role, bad, "tools/call", "get_issue", "{}", 401)
		}
	}

	_, ok := roleMCPFor("unknown")
	require.False(t, ok)
	err = store.entClient().SessionBinding.Create().
		SetBusinessID("unknown").SetRole("unknown").SetOwnerID("unknown").
		SetGeneration(1).SetCreatedAt(model.Now()).SetToken("unknown-role-token").
		SetBody([]byte(`{"role":"unknown","id":"unknown"}`)).SetState("pending").Exec(ctx)
	require.ErrorContains(t, err, "CHECK constraint failed")

	for _, b := range []sessionpkg.SessionBinding{router, owner, first} {
		forbidden := map[string]string{"router": "create_ticket", "issue": "reply_issue", "ticket": "create_ticket"}[b.Role]
		denied := post(t, b.Role, b.ID, "tools/call", forbidden, "{}", 200)
		require.Equal(t, -32000, denied.Error.Code)
		require.Equal(t, "forbidden", denied.Error.Data.Code)
		failed := post(t, b.Role, b.ID, "tools/call", "get_internal_event", "{}", 200)
		require.Zero(t, failed.Error.Code)
		require.True(t, failed.Result.IsError)
		require.Contains(t, string(failed.Result.StructuredContent), `"code":"invalid_argument"`)
	}
	ticket := post(t, "issue", owner.ID, "tools/call", "get_ticket", `{"ticketId":"`+second.OwnerID+`"}`, 200)
	var selected ticketpkg.Ticket
	require.NoError(t, json.Unmarshal(ticket.Result.StructuredContent, &selected))
	require.Equal(t, second.OwnerID, selected.ID)

	const cancel = `{"operationId":"stop","expectedRevision":1,"content":{"type":"markdown","data":{"text":"Stop"}}}`
	for _, role := range []string{"router", "ticket"} {
		post(t, role, owner.ID, "tools/call", "cancel_issue", cancel, 403)
		post(t, role, owner.ID, "tools/call", "cancel_issue", "{", 403)
	}
	var count int
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT count(*) FROM internal_events WHERE event_id=?", model.CreationKey("evt", owner.ID, "stop")).Scan(&count))
	require.Zero(t, count)
	canceled := post(t, "issue", owner.ID, "tools/call", "cancel_issue", cancel, 200)
	require.Zero(t, canceled.Error.Code)
	require.False(t, canceled.Result.IsError, string(canceled.Result.StructuredContent))
	post(t, "router", owner.ID, "tools/call", "cancel_issue", cancel, 403)
	for _, method := range []string{"server/discover", "tools/list"} {
		revoked := post(t, "issue", owner.ID, method, "", "", 200)
		require.Equal(t, -32000, revoked.Error.Code)
		require.Equal(t, "stale_binding", revoked.Error.Data.Code)
	}
	for _, input := range []string{cancel, strings.Replace(cancel, "stop", "another", 1)} {
		stale := post(t, "issue", owner.ID, "tools/call", "cancel_issue", input, 200)
		require.Equal(t, -32000, stale.Error.Code)
		require.Equal(t, "stale_binding", stale.Error.Data.Code)
	}
}

func checkRoleCatalog(t *testing.T, role, names string, reply roleReply) {
	t.Helper()
	var got []string
	for _, entry := range reply.Result.Tools {
		got = append(got, entry.Name)
		if entry.Name == "get_ticket" {
			expectedSchema := `{"type":"object","properties":{},"additionalProperties":false,"required":[]}`
			if role == "issue" {
				expectedSchema = `{"type":"object","properties":{"ticketId":{"type":"string","minLength":1}},"additionalProperties":false,"required":["ticketId"]}`
			}
			require.JSONEq(t, expectedSchema, string(entry.InputSchema))
		}
	}
	require.ElementsMatch(t, strings.Fields(names), got)
}
