package core_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestStructuredTriggerOutboxProcess(t *testing.T) {
	t.Parallel()
	boundary, f := corefixture.NewRouteBoundary(t), corefixture.New(t)
	consumer := core.Source{Source: "synthetic", AccountID: "account-test"}
	other := core.Source{Source: "another", AccountID: "account-other"}

	f.ConfigureExecution(boundary.URL)
	clock, advance := outboxClock(t, f)
	p := f.Start(clock)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)
	const thread = "opaque/Ticket-42"
	newInput := func(id, text string) core.SubmitTriggerMessageRequest {
		return core.SubmitTriggerMessageRequest{OperationID: id, Message: core.TriggerMessage{
			SourceMessageID: id, ThreadID: thread, Content: []events.ContentBlock{events.Text(text)},
		}}
	}
	const ingress = "/apis/core/v1/trigger-messages"
	submit := func(input core.SubmitTriggerMessageRequest) core.Receipt {
		t.Helper()
		status, raw := corefixture.Request(t, http.MethodPost, p.Endpoint, ingress, f.Token, input, consumer)
		require.Equal(t, http.StatusOK, status, string(raw))
		var receipt core.Receipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		return receipt
	}
	rejectSubmit := func(source core.Source, input core.SubmitTriggerMessageRequest, status int, code string) {
		t.Helper()
		got, raw := corefixture.Request(t, http.MethodPost, p.Endpoint, ingress, f.Token, input, source)
		errorCode(t, got, raw, status, code)
	}
	target := json.RawMessage(`{"route":{"path":["queue",42,null],"pointer":null},"offset":18446744073709551615}`)
	origin := newInput("question-origin", "Please check the rollout.")
	origin.ReplyTarget = target
	message := submit(origin)
	receiptPath := ingress + "?sourceMessageId=question-origin"
	status, raw := corefixture.Request(t, http.MethodGet, p.Endpoint, receiptPath, f.Token, nil, consumer)
	require.Equal(t, http.StatusOK, status, string(raw))
	var receipt core.Receipt
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.Equal(t, message, receipt)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, receiptPath, f.Token, nil, other)
	errorCode(t, status, raw, http.StatusNotFound, "not_found")

	changed := origin
	changed.ReplyTarget = json.RawMessage(`{"offset":18446744073709551615,"route":{"pointer":null,"path":["queue",42,null]}}`)
	replay := submit(changed)
	require.True(t, replay.Duplicate)
	replay.Duplicate = false
	require.Equal(t, message, replay)
	changed.ReplyTarget = json.RawMessage(`{"offset":18446744073709551614,"route":{"pointer":null,"path":["queue",42,null]}}`)
	rejectSubmit(consumer, changed, http.StatusConflict, "conflict")
	for _, raw := range []string{`null`, `[]`, `"route"`, `{"route":"` + strings.Repeat("x", 16<<10) + `"}`} {
		invalid := newInput("bad-target", "Invalid target")
		invalid.ReplyTarget = json.RawMessage(raw)
		rejectSubmit(consumer, invalid, http.StatusBadRequest, "invalid_argument")
	}

	noTarget := submit(newInput("no-target", "Informational only"))
	status, raw = corefixture.RequestMCPTool(t, p.Endpoint, "send_reply", routerToken, core.ReplyRequest{
		OperationID: "unreplyable", MessageID: noTarget.MessageID, Content: corefixture.MarkdownReply("Missing target"),
	})
	errorCode(t, status, raw, http.StatusConflict, "failed_precondition")
	decision := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("structured-outbox", []string{message.MessageID}, f.Dir))
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	role := corefixture.RoleToken(t, f, issue)
	ticket := corefixture.RoleWork[core.WorkReceipt](t, p, role, "create_ticket", corefixture.TicketInput(f.Dir, "quoted-outbox")).Ticket
	addBlocker := func(ticket core.Ticket, id string) core.Ticket {
		t.Helper()
		return corefixture.RoleWork[core.WorkReceipt](t, p, role, "ticket_update_blockers", core.UpdateBlockersRequest{
			OperationID: id, TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Add: []core.BlockerInput{corefixture.Human("Confirm the target")},
		}).Ticket
	}
	ticket = addBlocker(ticket, "wait-for-target")
	ref := &core.BlockerRef{TicketID: ticket.ID, BlockerID: ticket.Blockers[0].ID}
	reply := core.ReplyRequest{
		OperationID: "ask-target", MessageID: message.MessageID, Content: corefixture.MarkdownReply("Which target?"), BlockerRef: ref,
	}
	item := corefixture.RoleWork[core.OutboxItem](t, p, role, "send_reply", reply)
	require.Equal(t, item, corefixture.RoleWork[core.OutboxItem](t, p, role, "send_reply", reply))
	require.Equal(t, ref, item.BlockerRef)
	visible := corefixture.ListOutbox(t, p.Endpoint, f.Token, "", consumer).Items
	require.Len(t, visible, 1)
	require.NotContains(t, string(visible[0]), `"channel"`)
	var pulled struct {
		core.OutboxItem
		Source      string
		AccountID   string
		ReplyTarget json.RawMessage
	}
	require.NoError(t, json.Unmarshal(visible[0], &pulled))
	require.Equal(t, item, pulled.OutboxItem)
	require.Equal(t, "synthetic", pulled.Source)
	require.Equal(t, "account-test", pulled.AccountID)
	require.JSONEq(t, string(target), string(pulled.ReplyTarget))
	require.Contains(t, string(pulled.ReplyTarget), "18446744073709551615")
	record := corefixture.OutboxResult(item, "pending", "")
	record.TaskID = "adapter:opaque:send:01"
	detail := corefixture.ChannelOutboxPath + "/" + item.ID + "?view=delivery"
	for _, test := range []struct {
		source core.Source
		status int
		code   string
	}{{other, http.StatusNotFound, "not_found"}} {
		gotStatus, response := corefixture.Request(t, http.MethodGet, p.Endpoint, detail, f.Token, nil, test.source)
		errorCode(t, gotStatus, response, test.status, test.code)
		gotStatus, response = corefixture.PatchOutbox(t, p, f.Token, record, test.source)
		errorCode(t, gotStatus, response, test.status, test.code)
	}
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "", other).Items)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, ingress+"/"+message.MessageID, "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NotContains(t, string(raw), `"replyTarget"`)
	require.NotContains(t, string(raw), `"inReplyToOutboxId"`)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, corefixture.ChannelOutboxPath+"/"+item.ID, "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NotContains(t, string(raw), `"replyTarget"`)
	require.NotContains(t, string(raw), `"accountId"`)
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, detail+"&view=", "", nil)
	errorCode(t, status, raw, http.StatusBadRequest, "invalid_argument")
	agent := corefixture.RoleWork[core.Message](t, p, role, "get_message", map[string]string{"messageId": message.MessageID})
	require.Empty(t, agent.ReplyTarget)

	answer := newInput("answer", "Use the east region.")
	answer.InReplyToOutboxID = item.ID
	rejectSubmit(consumer, answer, http.StatusConflict, "failed_precondition")
	task := corefixture.ResultOutbox(t, p, f.Token, record, consumer)
	require.Equal(t, record.TaskID, task.Receipt.TaskID)
	require.Equal(t, task, corefixture.ResultOutbox(t, p, f.Token, record, consumer))
	native := map[string]any{"outboxId": "body-override", "expected": task.OutboxState, "outcome": "sent", "taskId": task.Receipt.TaskID}
	status, raw = corefixture.Request(t, http.MethodPatch, p.Endpoint, corefixture.ChannelOutboxPath+"/"+task.ID, f.Token, native, consumer)
	errorCode(t, status, raw, http.StatusBadRequest, "invalid_argument")
	uncertain := corefixture.OutboxResult(task, "unknown", "result_missing")
	failed := corefixture.ResultOutbox(t, p, f.Token, uncertain, consumer)
	require.True(t, failed.Receipt.Uncertain)
	require.NotEmpty(t, failed.Receipt.RetryAt)
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "", consumer).Items)
	rejectSubmit(consumer, answer, http.StatusConflict, "failed_precondition")
	advance(61 * time.Second)
	require.Equal(t, failed, corefixture.ResultOutbox(t, p, f.Token, uncertain, consumer))
	require.Len(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "", consumer).Items, 1)
	command := corefixture.OutboxResult(failed, "sent", "")
	sent := corefixture.ResultOutbox(t, p, f.Token, command, consumer)
	require.Equal(t, "sent", sent.Status)
	require.True(t, sent.Receipt.Uncertain)
	require.Equal(t, sent, corefixture.ResultOutbox(t, p, f.Token, command, consumer))
	status, raw = corefixture.PatchOutbox(t, p, f.Token, uncertain, consumer)
	errorCode(t, status, raw, http.StatusConflict, "conflict")
	require.Equal(t, sent, corefixture.ReadOutbox(t, p, item.ID))
	status, raw = corefixture.Request(t, http.MethodGet, p.Endpoint, detail, f.Token, nil, consumer)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NoError(t, json.Unmarshal(raw, &pulled))
	require.Equal(t, sent, pulled.OutboxItem)
	require.JSONEq(t, string(target), string(pulled.ReplyTarget))

	rejectSubmit(other, answer, http.StatusConflict, "failed_precondition")
	wrong := answer
	wrong.Message.ThreadID = "opaque/Other"
	rejectSubmit(consumer, wrong, http.StatusConflict, "failed_precondition")
	accepted := submit(answer)
	replay = submit(answer)
	require.True(t, replay.Duplicate)
	replay.Duplicate = false
	require.Equal(t, accepted, replay)
	wrong = answer
	wrong.InReplyToOutboxID = ""
	rejectSubmit(consumer, wrong, http.StatusConflict, "conflict")
	association := corefixture.RoleWork[corefixture.QuotedReplyRecord](t, p, role, "get_message", map[string]string{"messageId": accepted.MessageID})
	require.NotNil(t, association.QuotedReply)
	require.Equal(t, item.ID, association.QuotedReply.OutboxID)
	require.Equal(t, *ref, association.QuotedReply.BlockerRef)
	require.Equal(t, association, corefixture.ReadRecord[corefixture.QuotedReplyRecord](t, p, "trigger-messages/"+accepted.MessageID))
	corefixture.WaitRouteStatus(t, p, accepted.EventID, "sent")
	promptEvent := func(receipt core.Receipt) map[string]json.RawMessage {
		t.Helper()
		boundary.Driver.Mu.Lock()
		defer boundary.Driver.Mu.Unlock()
		for _, input := range boundary.Driver.Inputs[issue.SessionID] {
			var batch struct {
				Events []map[string]json.RawMessage
			}
			require.NoError(t, json.Unmarshal([]byte(internalBatchJSON(t, input.Content[0].Text.Text)), &batch))
			for _, event := range batch.Events {
				if string(event["event_id"]) == `"`+receipt.EventID+`"` {
					return event
				}
			}
		}
		t.Fatalf("Issue Session did not receive event %s", receipt.EventID)
		return nil
	}
	event := promptEvent(accepted)
	require.Contains(t, string(event["quotedReply"]), item.ID)
	require.Contains(t, string(event["quotedReply"]), ref.BlockerID)
	require.NotContains(t, event, "ticket")
	require.Equal(t, "true", string(event["inline"]))
	require.Equal(t, ticket, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID))
	resolve := func(ticket core.Ticket, id, messageID string) core.UpdateBlockersRequest {
		return core.UpdateBlockersRequest{
			OperationID: id, TicketID: ticket.ID, ExpectedRevision: ticket.Revision,
			UnblockedStatus: "pending",
			Resolve:         []core.BlockerResolution{{BlockerID: ticket.Blockers[0].ID, Reason: "Target confirmed", MessageID: messageID}},
		}
	}
	ticket = corefixture.RoleWork[core.WorkReceipt](t, p, role, "ticket_update_blockers", resolve(ticket, "resolve-target", accepted.MessageID)).Ticket
	require.Empty(t, ticket.Blockers)
	ticket = addBlocker(ticket, "replacement-target")
	late := newInput("late-answer", "Still east.")
	late.InReplyToOutboxID = item.ID
	lateReceipt := submit(late)
	corefixture.WaitRouteStatus(t, p, lateReceipt.EventID, "sent")
	event = promptEvent(lateReceipt)
	require.NotContains(t, event, "quotedReply")
	require.NotContains(t, event, "ticket")
	require.Equal(t, "true", string(event["inline"]))
	status, raw = corefixture.RequestMCPTool(t, p.Endpoint, "ticket_update_blockers", role, resolve(ticket, "late-resolution", lateReceipt.MessageID))
	errorCode(t, status, raw, http.StatusConflict, "failed_precondition")
	require.Equal(t, ticket, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID))

	reply.OperationID, reply.BlockerRef = "ordinary-reply", nil
	ordinary := corefixture.RoleWork[core.OutboxItem](t, p, role, "send_reply", reply)
	sent = corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(ordinary, "sent", ""), consumer)
	require.Nil(t, sent.Receipt)
	quoted := newInput("ordinary-quote", strings.Repeat("Long answer. ", 200))
	quoted.InReplyToOutboxID = ordinary.ID
	quoteReceipt := submit(quoted)
	corefixture.WaitRouteStatus(t, p, quoteReceipt.EventID, "sent")
	event = promptEvent(quoteReceipt)
	require.JSONEq(t, `{"outboxId":"`+ordinary.ID+`"}`, string(event["quotedReply"]))
	require.NotContains(t, event, "ticket")
	require.NotContains(t, event, "inline")

	reply.OperationID, reply.BlockerRef = "undeliverable", nil
	permanent := corefixture.RoleWork[core.OutboxItem](t, p, role, "send_reply", reply)
	rejected := corefixture.OutboxResult(permanent, "permanent_failure", "recipient_missing")
	require.Equal(t, "failed", corefixture.ResultOutbox(t, p, f.Token, rejected, consumer).Status)
	require.Equal(t, "failed", corefixture.ResultOutbox(t, p, f.Token, rejected, consumer).Status)
	notices := corefixture.WorkEvents(t, p, "outbox_failed")
	require.Len(t, notices, 1)
	require.Equal(t, issue.OwnerID, notices[0].Recipient.IssueID)
	corefixture.WaitWorkEvent(t, p, notices[0].ID, "sent")
}
