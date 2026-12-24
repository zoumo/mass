package core_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func outboxClock(t *testing.T, f *corefixture.Fixture) (string, func(time.Duration) time.Time) {
	t.Helper()
	return processClock(t, f, "SUPERAGENT_TEST_OUTBOX_CLOCK")
}

func processClock(t *testing.T, f *corefixture.Fixture, env string) (string, func(time.Duration) time.Time) {
	t.Helper()
	path := filepath.Join(f.Dir, env)
	start := time.Now().UTC()
	advance := func(offset time.Duration) time.Time {
		t.Helper()
		at := start.Add(offset)
		corefixture.WriteFile(t, path+".next", at.Format(time.RFC3339Nano))
		require.NoError(t, os.Rename(path+".next", path))
		return at
	}
	advance(0)
	return env + "=" + path, advance
}

func TestOutboxRoleTargetAndScope(t *testing.T) {
	t.Parallel()
	boundary, f := corefixture.NewRouteBoundary(t), corefixture.New(t)
	other := delivery.Source{Source: "dws", AccountID: "account-2"}

	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)
	routerMCP := startRoleMCP(t, f, router)
	require.Contains(t, string(routerMCP.call("tools/list", map[string]any{})["result"]), "reply_trigger_message")

	addressless := corefixture.TriggerInput("addressless")
	addressless.ReplyTarget = nil
	addressless.Message.Meta = json.RawMessage(`{"sourceTime":"2098-01-02T08:00:00Z"}`)
	first := corefixture.SubmitTriggerInput(t, p, f, addressless)
	addressed := corefixture.TriggerInput("verified-instance")
	addressed.Message.Meta = json.RawMessage(`{"sourceTime":"2000-01-01T12:00:00Z","collectorDiagnostic":"collector-2"}`)
	second := corefixture.SubmitTriggerInput(t, p, f, addressed)
	var code int
	var raw []byte
	route := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("outbox-scope", f.Dir, second, first))
	issue := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
	issueToken := corefixture.RoleToken(t, f, issue)
	unrelatedInput := corefixture.TriggerInput("unrelated")
	corefixture.SetTriggerConversation(&unrelatedInput, "another-conversation")
	unrelated := corefixture.SubmitTriggerInput(t, p, f, unrelatedInput)
	otherDecision := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("other-issue", f.Dir, unrelated))
	otherIssue := corefixture.WaitBinding(t, p, "issue", otherDecision.Targets[0].IssueID, "ready")

	for _, tc := range []struct {
		token string
		req   delivery.ReplyRequest
		code  string
		http  int
	}{
		{routerToken, delivery.ReplyRequest{OperationID: "empty", Content: corefixture.MarkdownReply("no current range")}, "invalid_argument", 400},
		{routerToken, delivery.ReplyRequest{OperationID: "no-address-router", Content: corefixture.MarkdownReply("no fallback"), MessageID: first.MessageID}, "failed_precondition", 409},
		{routerToken, delivery.ReplyRequest{OperationID: "missing", Content: corefixture.MarkdownReply("require every supplied Message"), MessageID: "absent"}, "not_found", 404},
		{issueToken, delivery.ReplyRequest{OperationID: "no-address-issue", MessageID: first.MessageID, Content: corefixture.MarkdownReply("no fallback")}, "failed_precondition", 409},
		{issueToken, delivery.ReplyRequest{OperationID: "outside", Content: corefixture.MarkdownReply("out of Issue"), MessageID: unrelated.MessageID}, "forbidden", 403},
	} {
		code, raw = corefixture.RequestMCPTool(t, p.Endpoint, "reply_trigger_message", tc.token, tc.req)
		errorCode(t, code, raw, tc.http, tc.code)
	}
	issueMCP := startRoleMCP(t, f, issue)
	for _, role := range []*roleMCPClient{routerMCP, issueMCP} {
		getMessage := func(id string) map[string]json.RawMessage {
			return mcpWork[map[string]json.RawMessage](t, role, "get_trigger_message", map[string]string{"messageId": id})
		}
		require.NotContains(t, getMessage(first.MessageID), "replyRequired")
		item := getMessage(second.MessageID)
		require.JSONEq(t, `"dws"`, string(item["source"]))
		require.NotContains(t, item, "replyRequired")
		require.NotContains(t, item, "replyTarget")
	}
	args := delivery.ReplyRequest{OperationID: "explicit", Content: corefixture.MarkdownReply("From the owning Issue"), MessageID: second.MessageID}
	mcpReply := issueMCP.call("tools/call", map[string]any{"name": "reply_trigger_message", "arguments": args})
	var mcpResult struct {
		StructuredContent delivery.OutboxItem
	}
	require.NoError(t, json.Unmarshal(mcpReply["result"], &mcpResult))
	reply := corefixture.RoleWork[delivery.OutboxItem](t, p, issueToken, "reply_trigger_message", args)
	require.Equal(t, mcpResult.StructuredContent, reply)
	require.Equal(t, second.MessageID, reply.MessageID)
	require.Equal(t, "pending", reply.Status)
	require.Nil(t, reply.Receipt)
	for _, role := range []*roleMCPClient{routerMCP, issueMCP} {
		item := mcpWork[map[string]json.RawMessage](t, role, "get_trigger_message", map[string]string{"messageId": second.MessageID})
		require.NotContains(t, item, "replyRequired")
	}
	args.Content = corefixture.MarkdownReply("changed payload")
	code, raw = corefixture.RequestMCPTool(t, p.Endpoint, "reply_trigger_message", issueToken, args)
	errorCode(t, code, raw, 409, "conflict")

	issueReply := corefixture.RoleWork[delivery.OutboxItem](t, p, corefixture.RoleToken(t, f, otherIssue), "reply_trigger_message", delivery.ReplyRequest{OperationID: "own-message", MessageID: unrelated.MessageID, Content: corefixture.MarkdownReply("Own Message")})
	require.Equal(t, unrelated.MessageID, issueReply.MessageID)
	routerArgs := delivery.ReplyRequest{OperationID: "router-reply", Content: corefixture.MarkdownReply("Router reply"), MessageID: second.MessageID}
	routerReply := corefixture.RoleWork[delivery.OutboxItem](t, p, routerToken, "reply_trigger_message", routerArgs)
	require.Equal(t, second.MessageID, routerReply.MessageID)
	require.Equal(t, routerReply, corefixture.RoleWork[delivery.OutboxItem](t, p, routerToken, "reply_trigger_message", routerArgs))

	create := corefixture.TicketInput(f.Dir, "outbox-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketMCP := startRoleMCP(t, f, ticket)
	require.NotContains(t, string(ticketMCP.call("tools/list", map[string]any{})["result"]), "reply_trigger_message")
	code, raw = corefixture.RequestMCPTool(t, p.Endpoint, "reply_trigger_message", corefixture.RoleToken(t, f, ticket), args)
	errorCode(t, code, raw, 403, "forbidden")
	own := corefixture.RoleWork[struct{ Replies []delivery.OutboxItem }](t, p, issueToken, "get_trigger_message", map[string]any{
		"messageId": second.MessageID, "include": []string{"replies"},
	})
	require.Len(t, own.Replies, 1)
	require.Equal(t, reply.ID, own.Replies[0].ID)
	require.Len(t, corefixture.Page(t, p, "outbox-messages?messageId="+second.MessageID).Items, 2)
	require.Len(t, corefixture.Page(t, p, "outbox-messages?threadId="+url.QueryEscape(second.ThreadID)).Items, 2)

	firstPage := corefixture.ListOutbox(t, p.Endpoint, f.Token, "?limit=1")
	require.Len(t, firstPage.Items, 1)
	require.NotEmpty(t, firstPage.NextCursor)
	require.Len(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "?cursor="+firstPage.NextCursor).Items, 2)
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "", other).Items)
	code, raw = corefixture.Request(t, "GET", p.Endpoint, corefixture.ChannelOutboxPath+"?view=delivery&cursor="+firstPage.NextCursor, f.Token, nil, other)
	errorCode(t, code, raw, http.StatusBadRequest, "invalid_argument")
	var address struct {
		AccountID, Source string
		ReplyTarget       json.RawMessage
	}
	code, raw = corefixture.Request(t, "GET", p.Endpoint, corefixture.ChannelOutboxPath+"/"+reply.ID+"?view=delivery", f.Token, nil)
	require.Equal(t, 200, code, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &address))
	require.Equal(t, "account-1", address.AccountID)
	require.Equal(t, "dws", address.Source)
	require.JSONEq(t, string(addressed.ReplyTarget), string(address.ReplyTarget))

	result := corefixture.OutboxResult(reply, "sent", "")
	for _, tc := range []struct {
		source  delivery.Source
		code    int
		problem string
	}{
		{other, http.StatusNotFound, "not_found"},
		{delivery.Source{Source: "another", AccountID: corefixture.TriggerSource.AccountID}, http.StatusNotFound, "not_found"},
		{delivery.Source{Source: "dws"}, http.StatusBadRequest, "invalid_argument"},
	} {
		code, raw = corefixture.Request(t, "GET", p.Endpoint, corefixture.ChannelOutboxPath+"/"+reply.ID+"?view=delivery", f.Token, nil, tc.source)
		errorCode(t, code, raw, tc.code, tc.problem)
		code, raw = corefixture.PatchOutbox(t, p, f.Token, result, tc.source)
		errorCode(t, code, raw, tc.code, tc.problem)
	}
	code, raw = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, corefixture.TriggerInput("new-account"), other)
	require.Equal(t, http.StatusOK, code, "%s", raw)
	var accepted model.Receipt
	require.NoError(t, json.Unmarshal(raw, &accepted))
	newReply := corefixture.RoleWork[delivery.OutboxItem](t, p, routerToken, "reply_trigger_message",
		delivery.ReplyRequest{OperationID: "reply-on-account", Content: corefixture.MarkdownReply("Reply to a new account"), MessageID: accepted.MessageID})
	require.Len(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items, 3)
	require.Len(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "", other).Items, 1)
	require.Equal(t, "sent", corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(newReply, "sent", ""), other).Status)
	for _, token := range []string{"", "wrong-token"} {
		for _, path := range []string{corefixture.ChannelOutboxPath, corefixture.ChannelOutboxPath + "/" + reply.ID} {
			code, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, path+"?view=delivery", token, nil)
			errorCode(t, code, raw, http.StatusUnauthorized, "unauthorized")
		}
		code, raw = corefixture.PatchOutbox(t, p, token, result)
		errorCode(t, code, raw, http.StatusUnauthorized, "unauthorized")
	}
	code, _ = corefixture.Request(t, "POST", p.Endpoint, "/apis/core/v1/outbox-messages/"+reply.ID, "", struct{}{})
	require.Equal(t, 405, code)
	require.Equal(t, "pending", corefixture.ReadOutbox(t, p, reply.ID).Status)
	require.Nil(t, corefixture.ReadOutbox(t, p, reply.ID).Receipt)
	t.Log("Router/Issue MCP and role operations, authenticated Message provenance, explicit target/address errors, scoped history and read-only pulls verified")
}

func TestOutboxDurableResultAndRetry(t *testing.T) {
	t.Parallel()
	boundary, f := corefixture.NewRouteBoundary(t), corefixture.New(t)

	f.ConfigureExecution(boundary.URL)
	env, advance := outboxClock(t, f)
	receiver, spans := corefixture.OTLPReceiver(t, "")
	telemetryEnv := append(corefixture.TraceTestEnv(receiver.URL), env)
	p := f.Start(telemetryEnv...)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("durable-reply"))
	item := corefixture.RoleWork[delivery.OutboxItem](t, p, token, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "reply", MessageID: message.MessageID, Content: corefixture.MarkdownReply("Reply in progress"),
	})
	enqueued := observedTraces(t, p, "outbox-messages", item.ID)
	require.Len(t, enqueued, 1)
	require.Equal(t, "enqueue", enqueued[0].Phase)
	record := corefixture.OutboxResult(item, "pending", "")
	record.TaskID = "durable-task"
	saved := corefixture.ResultOutbox(t, p, f.Token, record)
	require.Equal(t, "pending", saved.Status)
	require.Equal(t, record.TaskID, saved.Receipt.TaskID)
	p.Stop(t, true)
	p = f.Start(telemetryEnv...)
	require.Equal(t, enqueued, observedTraces(t, p, "outbox-messages", item.ID))
	require.Equal(t, saved, corefixture.ReadOutbox(t, p, item.ID))
	require.Equal(t, saved, corefixture.ResultOutbox(t, p, f.Token, record))
	require.Len(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items, 1)

	wrongTask := corefixture.OutboxResult(saved, "sent", "")
	wrongTask.TaskID = "different-task"
	code, body := corefixture.PatchOutbox(t, p, f.Token, wrongTask)
	errorCode(t, code, body, 409, "conflict")
	retry := corefixture.OutboxResult(saved, "retryable_failure", "confirmed_failure")
	failed := corefixture.ResultOutbox(t, p, f.Token, retry)
	require.Equal(t, "failed", failed.Status)
	require.NotEmpty(t, failed.Receipt.RetryAt)
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	advance(59 * time.Second)
	require.Equal(t, failed, corefixture.ResultOutbox(t, p, f.Token, retry))
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	advance(61 * time.Second)
	require.Len(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items, 1)
	settle := corefixture.OutboxResult(failed, "sent", "")
	sent := corefixture.ResultOutbox(t, p, f.Token, settle)
	require.Equal(t, "sent", sent.Status)
	require.Nil(t, sent.Receipt)
	require.Equal(t, sent, corefixture.ResultOutbox(t, p, f.Token, settle))
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	code, body = corefixture.PatchOutbox(t, p, f.Token, retry)
	errorCode(t, code, body, 409, "conflict")
	require.Equal(t, sent, corefixture.ReadOutbox(t, p, sent.ID))

	p.Stop(t, false)

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	var columns string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT group_concat(name) FROM pragma_table_info('outbox')").Scan(&columns))
	require.Equal(t, "id,message_id,content,status,receipt,author_kind,author_id", columns)
	for _, invalid := range []any{nil, "plain text", "[]", "null"} {
		_, err = db.ExecContext(t.Context(), "UPDATE outbox SET content=? WHERE id=?", invalid, sent.ID)
		require.ErrorContains(t, err, "constraint failed")
	}
	var oldTables int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_schema WHERE name IN ('outbox_attempts','outbox_claims','message_echo','message_echo_candidates','outbound_message_ids')").Scan(&oldTables))
	require.Zero(t, oldTables)
	var brokenKeys int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_foreign_key_check").Scan(&brokenKeys))
	require.Zero(t, brokenKeys)
	var settlements int
	for _, span := range spans() {
		if span.GetName() == "superagent.outbox.settle" {
			require.True(t, spanLinksTrace(span, enqueued[0].TraceID))
			settlements++
		}
	}
	require.GreaterOrEqual(t, settlements, 3)
}

func TestOutboxStructuredContentDiscoveryAndValidation(t *testing.T) {
	t.Parallel()
	boundary, f := corefixture.NewRouteBoundary(t), corefixture.New(t)

	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	client := startRoleMCP(t, f, router)
	tools := client.call("tools/list", map[string]any{})
	require.Contains(t, string(tools["result"]), `"name":"reply_trigger_message"`)
	require.NotContains(t, string(tools["result"]), `"name":"send_reply"`)
	var result struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(tools["result"], &result))
	var contentSchema json.RawMessage
	for _, tool := range result.Tools {
		if tool.Name == "reply_trigger_message" {
			contentSchema = tool.InputSchema.Properties["content"]
			break
		}
	}
	require.NotEmpty(t, contentSchema)
	require.Contains(t, string(contentSchema), `"const":"markdown"`)
	require.Contains(t, string(contentSchema), `"const":"options"`)
	require.Contains(t, string(contentSchema), `"required":["prompt","options"]`)
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("structured-reply"))
	call := func(content any) map[string]any {
		return map[string]any{"operationId": "structured", "messageId": message.MessageID, "content": content}
	}
	for _, invalid := range []string{
		`[]`, `{"type":"unsupported","data":{}}`, `{"type":"markdown","data":{}}`,
		`{"type":"options","data":{"prompt":"Prompt"}}`,
		`{"type":"options","data":{"prompt":"Prompt","options":[{"id":"same","label":"A"},{"id":"same","label":"B"}]}}`,
	} {
		mcpWorkError(t, client, "reply_trigger_message", "invalid_argument", call(json.RawMessage(invalid)))
	}
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	content := model.StructuredContent{Type: "options", Data: json.RawMessage(`{"options":[{"label":"Continue","id":"yes"},{"label":"Pause","id":"no"}],"prompt":"**First line**\n\nSecond line"}`)}
	item := mcpWork[delivery.OutboxItem](t, client, "reply_trigger_message", call(content))
	reordered := model.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**First line**\n\nSecond line","options":[{"id":"yes","label":"Continue"},{"id":"no","label":"Pause"}]}`)}
	require.Equal(t, item, mcpWork[delivery.OutboxItem](t, client, "reply_trigger_message", call(reordered)))
	changed := model.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"**First line**\n\nSecond line","options":[{"id":"no","label":"Pause"},{"id":"yes","label":"Continue"}]}`)}
	mcpWorkError(t, client, "reply_trigger_message", "conflict", call(changed))
	require.JSONEq(t, string(content.Data), string(item.Content.Data))
	markdown := corefixture.MarkdownReply("**First line**\n\nSecond line")
	markdownItem := mcpWork[delivery.OutboxItem](t, client, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "markdown", MessageID: message.MessageID, Content: markdown,
	})
	require.Equal(t, markdown, markdownItem.Content)
	p.Stop(t, true)
	p = f.Start()
	require.Equal(t, item, corefixture.ReadOutbox(t, p, item.ID))
	require.Equal(t, markdownItem, corefixture.ReadOutbox(t, p, markdownItem.ID))
	rows := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
	require.Len(t, rows, 2)
	var channelItems []delivery.OutboxItem
	for _, row := range rows {
		var channelItem delivery.OutboxItem
		require.NoError(t, json.Unmarshal(row, &channelItem))
		channelItems = append(channelItems, channelItem)
	}
	require.ElementsMatch(t, []delivery.OutboxItem{item, markdownItem}, channelItems)
	code, raw := corefixture.Request(t, "GET", p.Endpoint, corefixture.ChannelOutboxPath+"/"+item.ID+"?view=delivery", f.Token, nil)
	require.Equal(t, http.StatusOK, code)
	var channelItem delivery.OutboxItem
	require.NoError(t, json.Unmarshal(raw, &channelItem))
	require.Equal(t, item, channelItem)
}

func TestOutboxPermanentFailureEvent(t *testing.T) {
	t.Parallel()
	boundary, f := corefixture.NewRouteBoundary(t), corefixture.New(t)

	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	target := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("failed-reply"))
	item := corefixture.RoleWork[delivery.OutboxItem](t, p, token, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "reply", MessageID: target.MessageID, Content: corefixture.MarkdownReply("Cannot reach this peer"),
	})
	cmd := corefixture.OutboxResult(item, "permanent_failure", "permission_denied")
	failed := corefixture.ResultOutbox(t, p, f.Token, cmd)
	require.Equal(t, "failed", failed.Status)
	require.Empty(t, failed.Receipt.RetryAt)
	p.Stop(t, true)
	p = f.Start()
	require.Equal(t, failed, corefixture.ResultOutbox(t, p, f.Token, cmd))
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	items := corefixture.WorkEvents(t, p, "outbox_failed")
	require.Len(t, items, 1)
	require.Equal(t, "router", items[0].Recipient.Kind)
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, items[0].ID, "sent").SentAt)
}

func TestOutboxPermanentFailureAfterIssueStatusChange(t *testing.T) {
	for _, status := range []string{"completed", "canceled", "blocked"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			peer.autoCompleteInputs.Store(true)
			endpoint, _ := startEventTestMassd(t, peer)
			f, operator := corefixture.EventFixture(t, endpoint)
			p := f.Start()
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("final-answer"))
			decodeInternalBatch(t, peer.next(t, "turn/start"), source.EventID)
			corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
			route := corefixture.NewRoute("final-answer", f.Dir, source)
			decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), route)
			binding := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
			deliveredID := corefixture.WaitDelivered(t, p, source.MessageID, "issue", binding.OwnerID)
			decodeInternalBatch(t, peer.next(t, "turn/start"), deliveredID)
			issue := startRoleMCP(t, f, binding)
			var decisionState issuepkg.Issue
			if status == "blocked" {
				decisionState = mcpWork[issuepkg.Issue](t, issue, "update_issue_block", issueBlockArgs("wait", 1, corefixture.MarkdownReply("Confirm implementation")))
			}
			reply := mcpWork[delivery.OutboxItem](t, issue, "reply_trigger_message", delivery.ReplyRequest{
				OperationID: "answer", MessageID: source.MessageID, Content: corefixture.MarkdownReply("Final answer"),
			})

			switch status {
			case "completed":
				decisionState = mcpWork[issuepkg.Issue](t, issue, "complete_issue", corefixture.CompleteIssue("done", 1, source.MessageID))
			case "canceled":
				decisionState = mcpWork[issuepkg.Issue](t, issue, "cancel_issue", corefixture.CancelIssue("cancel", 1))
			}
			require.Equal(t, status, decisionState.Status)

			cmd := corefixture.OutboxResult(reply, "permanent_failure", "permission_denied")
			failed := corefixture.ResultOutbox(t, p, f.Token, cmd)
			require.Equal(t, "failed", failed.Status)
			require.Equal(t, failed, corefixture.ResultOutbox(t, p, f.Token, cmd))
			notices := corefixture.WorkEvents(t, p, "outbox_failed")
			require.Len(t, notices, 1)
			notice := notices[0]
			require.Equal(t, binding.OwnerID, notice.Recipient.IssueID)
			if status == "canceled" {
				corefixture.WaitObservedStop(t, p, "session-bindings", binding.ID)
				recovery := corefixture.RecoveryFor("restore-issue", "settle", binding.ID)
				recovery.StopRuntime = true
				operatorToken, err := os.ReadFile(operator)
				require.NoError(t, err)
				path := "/apis/core/v1/session-bindings/" + binding.ID + "/recoveries"
				var code int
				var body []byte
				require.Eventually(t, func() bool {
					code, body = corefixture.Request(t, http.MethodPost, p.Endpoint, path, strings.TrimSpace(string(operatorToken)), map[string]any{
						"operationId": recovery.OperationID, "mode": recovery.Mode, "reconciliation": recovery.Reconciliation,
						"acceptPossibleDuplicate": recovery.AcceptPossibleDuplicate, "stopRuntime": recovery.StopRuntime,
					})
					return code != http.StatusConflict || !strings.Contains(string(body), "Core has Session operations in flight")
				}, 8*time.Second, 25*time.Millisecond, "Runtime operation did not settle")
				require.Equal(t, http.StatusOK, code, "%s", body)
				var restored sessionpkg.Recovery
				require.NoError(t, json.Unmarshal(body, &restored))
				require.Equal(t, "completed", restored.Status)
				require.Equal(t, binding.ID, restored.SessionBindingID)
				require.Empty(t, restored.ReplacementSessionBindingID)
				ready := corefixture.WaitBinding(t, p, "issue", decisionState.ID, "ready")
				require.Equal(t, binding.ID, ready.ID)
				require.Equal(t, binding.SessionUID, ready.SessionUID)
				issue = startRoleMCP(t, f, binding)
			}
			corefixture.WaitWorkEvent(t, p, notice.ID, "sent")
			call := peer.next(t, "turn/start")
			require.Equal(t, binding.SessionID, call.session)
			events := decodeInternalBatch(t, call)
			require.NotEmpty(t, events)
			event := events[0]
			require.Equal(t, notice.ID, event.ID)
			require.Equal(t, "outbox_failed", event.Kind)
			require.Len(t, event.Refs, 2)
			require.JSONEq(t, `{"kind":"outbox","id":"`+reply.ID+`"}`, string(event.Refs[0]))
			require.JSONEq(t, `{"kind":"trigger_message","id":"`+source.MessageID+`"}`, string(event.Refs[1]))
			current := mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{})
			require.Equal(t, decisionState.Status, current.Status)
			require.Equal(t, decisionState.StatusContent, current.StatusContent)
			require.Equal(t, decisionState.Revision, current.Revision)
		})
	}
}
