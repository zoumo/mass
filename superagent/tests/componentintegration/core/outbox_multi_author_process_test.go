package core_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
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
	reply := func(author, operation, text string) core.OutboxItem {
		t.Helper()
		args := core.ReplyRequest{OperationID: operation, MessageID: message.MessageID, Content: corefixture.MarkdownReply(text)}
		item := corefixture.RoleWork[core.OutboxItem](t, p, author, "reply_trigger_message", args)
		require.Equal(t, args.Content, item.Content)
		require.Equal(t, args.MessageID, item.MessageID)
		require.Equal(t, item, corefixture.RoleWork[core.OutboxItem](t, p, author, "reply_trigger_message", args))
		return item
	}
	routed := reply(authors[0], "answer", "Assigned")
	original := reply(authors[1], "answer", "Checking")
	failed := reply(authors[2], "answer", "Reviewed")
	followUp := reply(authors[1], "follow-up", "Finished")
	page := corefixture.ListOutbox(t, p.Endpoint, f.Token, "")
	require.Len(t, page.Items, 4)
	for i, want := range []core.OutboxItem{routed, original, failed, followUp} {
		var delivery struct {
			core.OutboxItem
			ReplyTarget json.RawMessage
		}
		require.NoError(t, json.Unmarshal(page.Items[i], &delivery))
		require.Equal(t, want, delivery.OutboxItem)
		require.JSONEq(t, string(input.ReplyTarget), string(delivery.ReplyTarget))
	}
	settle := func(item core.OutboxItem, outcome, code string) core.OutboxItem {
		t.Helper()
		return corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(item, outcome, code))
	}
	routed = settle(routed, "sent", "")
	original = settle(original, "sent", "")
	failed = settle(failed, "retryable_failure", "busy")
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
	var retry core.OutboxItem
	require.NoError(t, json.Unmarshal(due[0], &retry))
	require.Equal(t, failed, retry)
	recovered := settle(retry, "sent", "")
	require.Equal(t, "sent", recovered.Status)
	require.Nil(t, recovered.Receipt)
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	require.Len(t, corefixture.Page(t, p, "outbox-messages?messageId="+message.MessageID).Items, 4)
	require.Len(t, corefixture.Page(t, p, "outbox-messages?issueId="+first).Items, 2)
	for i, want := range [][]core.OutboxItem{{routed}, {original, followUp}, {recovered}} {
		history := corefixture.RoleWork[struct{ Replies []core.OutboxItem }](t, p, authors[i], "get_trigger_message", map[string]any{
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
