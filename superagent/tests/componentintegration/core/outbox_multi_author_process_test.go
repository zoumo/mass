package core_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestOutboxIndependentAuthorsRetryAndQuotedReply(t *testing.T) {
	t.Parallel()
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	clock, advance := outboxClock(t, f)
	p := f.Start(clock)
	token := func(role, owner string) string {
		t.Helper()
		return corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, role, owner, "ready"))
	}
	router := token("router", "")
	input := corefixture.TriggerInput("shared-question")
	message := corefixture.SubmitTriggerInput(t, p, f, input)
	route := corefixture.NewRoute("first", f.Dir, message)
	route.Targets = append(route.Targets, corefixture.NewRoute("second", f.Dir, message).Targets[0])
	decision := corefixture.Decide(t, p, router, route)
	require.Len(t, decision.Targets, 2)
	first, second := decision.Targets[0].IssueID, decision.Targets[1].IssueID
	require.NotEqual(t, first, second)
	authors := []string{router, token("issue", first), token("issue", second)}
	settle := func(item delivery.OutboxItem, outcome, code string) delivery.OutboxItem {
		t.Helper()
		return corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(item, outcome, code))
	}
	readMessage := func(author string) map[string]json.RawMessage {
		t.Helper()
		return corefixture.RoleWork[map[string]json.RawMessage](t, p, author, "get_trigger_message", map[string]string{"messageId": message.MessageID})
	}
	initial := readMessage(router)
	require.NotContains(t, initial, "replyRequired")
	reply := func(author, operation, text string) delivery.OutboxItem {
		t.Helper()
		require.Equal(t, initial, readMessage(author), "another author's delivery state must not change the Message")
		args := delivery.ReplyRequest{OperationID: operation, MessageID: message.MessageID, Content: corefixture.MarkdownReply(text)}
		item := corefixture.RoleWork[delivery.OutboxItem](t, p, author, "reply_trigger_message", args)
		require.Equal(t, args.Content, item.Content)
		require.Equal(t, args.MessageID, item.MessageID)
		require.Equal(t, item, corefixture.RoleWork[delivery.OutboxItem](t, p, author, "reply_trigger_message", args))
		var delivery struct {
			delivery.OutboxItem
			ReplyTarget json.RawMessage
		}
		status, data := corefixture.Request(t, "GET", p.Endpoint, corefixture.ChannelOutboxPath+"/"+item.ID+"?view=delivery", f.Token, nil)
		require.Equal(t, 200, status)
		require.NoError(t, json.Unmarshal(data, &delivery))
		require.Equal(t, item, delivery.OutboxItem)
		require.JSONEq(t, string(input.ReplyTarget), string(delivery.ReplyTarget))
		return item
	}
	routed := reply(authors[0], "answer", "Assigned")
	task := corefixture.OutboxResult(routed, "pending", "")
	task.TaskID = "router-delivery"
	routed = corefixture.ResultOutbox(t, p, f.Token, task)
	require.Equal(t, task.TaskID, routed.Receipt.TaskID)
	require.Equal(t, "pending", routed.Status)
	original := reply(authors[1], "answer", "Checking")
	routed = settle(routed, "sent", "")
	original = settle(original, "sent", "")
	require.Equal(t, "sent", original.Status)
	failed := reply(authors[2], "answer", "Reviewed")
	failed = settle(failed, "retryable_failure", "busy")
	require.Equal(t, "failed", failed.Status)
	followUp := reply(authors[1], "follow-up", "Finished")
	followUp = settle(followUp, "sent", "")
	require.Equal(t, "busy", failed.Receipt.ErrorCode)
	require.NotEmpty(t, failed.Receipt.RetryAt)
	p.Stop(t, true)
	p = f.Start(clock)
	authors = []string{token("router", ""), token("issue", first), token("issue", second)}
	require.Equal(t, failed, reply(authors[2], "answer", "Reviewed"))
	require.Equal(t, original, reply(authors[1], "answer", "Checking"))
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	advance(61 * time.Second)
	due := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
	require.Len(t, due, 1)
	var retry delivery.OutboxItem
	require.NoError(t, json.Unmarshal(due[0], &retry))
	require.Equal(t, failed, retry)
	recovered := settle(retry, "sent", "")
	require.Equal(t, "sent", recovered.Status)
	require.Nil(t, recovered.Receipt)
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	require.Len(t, corefixture.Page(t, p, "outbox-messages?messageId="+message.MessageID).Items, 4)
	require.Len(t, corefixture.Page(t, p, "outbox-messages?issueId="+first).Items, 2)
	for i, want := range [][]delivery.OutboxItem{{routed}, {original, followUp}, {recovered}} {
		history := corefixture.RoleWork[struct{ Replies []delivery.OutboxItem }](t, p, authors[i], "get_trigger_message", map[string]any{
			"messageId": message.MessageID, "include": []string{"replies"},
		})
		require.ElementsMatch(t, want, history.Replies)
	}
	answer := corefixture.TriggerInput("quote-first-answer")
	answer.InReplyToOutboxID = original.ID
	quoted := corefixture.SubmitTriggerInput(t, p, f, answer)
	for _, owner := range []string{first, second} {
		corefixture.WaitDelivered(t, p, quoted.MessageID, "issue", owner)
	}
	for _, author := range authors {
		view := corefixture.RoleWork[corefixture.QuotedReplyRecord](t, p, author, "get_trigger_message", map[string]string{"messageId": quoted.MessageID})
		require.NotNil(t, view.QuotedReply)
		require.Equal(t, original.ID, view.QuotedReply.OutboxID)
	}
}
