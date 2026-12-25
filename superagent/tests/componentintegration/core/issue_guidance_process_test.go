package core_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

// The peer scripts the Issue's decisions. Core routes real Messages, Ticket
// replies and channel receipts through the same Issue across both waits.
func TestIssueGuidance(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct{ name, goal string }{
		{"two_decisions", "Resolve account switching. Ask before implementing."},
		{"design_only", "Deliver only the reviewed design."},
		{"authorized", "Design and implement account switching."},
		{"waiting_for_ticket", "Ask the reviewer to verify account switching."},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			f, _ := corefixture.EventFixture(t, corefixture.NewRouteBoundary(t).URL)
			p := f.Start()
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			submit := func(id, text, quote string) model.Receipt {
				t.Helper()
				input := corefixture.TriggerInput(id)
				input.Message.Content[0].Text.Text = text
				input.InReplyToOutboxID = quote
				receipt := corefixture.SubmitTriggerInput(t, p, f, input)
				t.Logf("%s %s: %s", receipt.ThreadID, receipt.MessageID, text)
				return receipt
			}
			first := submit("m1", scenario.goal, "")
			route := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("accounts", f.Dir, first))
			owner := corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready")
			corefixture.WaitDelivered(t, p, first.MessageID, "issue", owner.OwnerID)
			issue := startRoleMCP(t, f, owner)
			read := func() issuepkg.Issue { return mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}) }
			initial := read()
			start := func(id, task string, refs ...ticketpkg.EventReference) ticketpkg.WorkReceipt {
				t.Helper()
				request := corefixture.TicketInput(f.Dir, id)
				request.Title, request.Content, request.Refs = task, corefixture.WorkContent(task), refs
				work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", request)
				corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
				t.Logf("create_ticket %s: %s", work.Ticket.ID, task)
				return work
			}
			accept := func(work ticketpkg.WorkReceipt, result string) ticketpkg.EventReference {
				t.Helper()
				binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
				reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, binding), "reply_issue",
					ticketpkg.ReplyIssueRequest{OperationID: "review-" + work.Ticket.ID, Content: corefixture.MarkdownReply(result)})
				corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
				request := acceptance("accept-"+work.Ticket.ID, work.Ticket, reply.EventID)
				request.Content = corefixture.WorkContent(result)
				done := mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", request)
				require.Equal(t, "completed", done.Ticket.Status)
				t.Logf("reply_issue %s: %s, complete_ticket %s", reply.EventID, result, work.Ticket.ID)
				return request.Refs[0]
			}
			send := func(message model.Receipt, text string) string {
				t.Helper()
				reply := mcpWork[delivery.OutboxItem](t, issue, "reply_trigger_message", delivery.ReplyRequest{
					OperationID: "reply-" + message.MessageID, MessageID: message.MessageID, Content: corefixture.MarkdownReply(text),
				})
				require.Equal(t, "pending", reply.Status)
				sent := corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(reply, "sent", ""))
				history := mcpWork[struct{ Replies []delivery.OutboxItem }](t, issue, "get_trigger_message",
					map[string]any{"messageId": message.MessageID, "include": []string{"replies"}})
				require.Equal(t, []delivery.OutboxItem{sent}, history.Replies)
				require.Equal(t, "sent", sent.Status)
				require.Equal(t, corefixture.MarkdownReply(text), sent.Content)
				t.Logf("reply_trigger_message %s pending -> sent: %s", message.MessageID, text)
				return sent.ID
			}
			design := start("review-b", "Review B v2", corefixture.MessageRefs(first.MessageID)...)
			if scenario.name == "waiting_for_ticket" {
				require.Equal(t, "active", read().Status)
				require.Empty(t, corefixture.WorkEvents(t, p, "issue_blocked"))
				require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply"))
				return
			}
			evidence := accept(design, "B v2 passed review")
			switch scenario.name {
			case "design_only":
				send(first, "Reviewed design B v2 uses seven tables.")
				request := corefixture.CompleteIssue("deliver", read().Revision, first.MessageID)
				request["refs"] = []ticketpkg.EventReference{evidence}
				done := mcpWork[issuepkg.Issue](t, issue, "complete_issue", request)
				require.Equal(t, "completed", done.Status)
				require.Equal(t, done, read())
				return
			case "authorized":
				start("implement", "Implement B v2", evidence, corefixture.MessageRefs(first.MessageID)[0])
				require.Equal(t, "active", read().Status)
				require.Empty(t, corefixture.WorkEvents(t, p, "issue_blocked"))
				return
			}

			decide := func(source model.Receipt, question, id, answer string) model.Receipt {
				t.Helper()
				quote := send(source, question)
				reason := corefixture.MarkdownReply(question + " See " + source.MessageID)
				blocked := mcpWork[issuepkg.Issue](t, issue, "update_issue_block", issueBlockArgs("wait-"+id, read().Revision, reason))
				require.Equal(t, "blocked", blocked.Status)
				require.Equal(t, &reason, blocked.StatusContent)
				t.Logf("update_issue_block %s r%d blocked", owner.OwnerID, blocked.Revision)
				next := submit(id, answer, quote)
				require.Equal(t, first.ThreadID, next.ThreadID)
				corefixture.WaitDelivered(t, p, next.MessageID, "issue", owner.OwnerID)
				current := read()
				require.Equal(t, blocked, current)
				active := mcpWork[issuepkg.Issue](t, issue, "update_issue_block", issueBlockArgs("clear-"+id, current.Revision, nil))
				require.Equal(t, "active", active.Status)
				require.Nil(t, active.StatusContent)
				require.Equal(t, initial.SessionBindingID, active.SessionBindingID)
				t.Logf("update_issue_block %s r%d active", owner.OwnerID, active.Revision)
				return next
			}
			second := decide(first, "B v2 passed. Approve seven tables so we can implement?", "m2", "Reject seven tables. Redesign with a separate database.")
			revision := start("review-d", "Revise and review D v2", corefixture.MessageRefs(first.MessageID, second.MessageID)...)
			approved := accept(revision, "D v2 passed review")
			third := decide(second, "D v2 passed. Approve creating v8 so we can implement?", "m3", "Implement D v2 and handle the old database automatically on startup.")
			start("implement", "Implement D v2 with automatic legacy database handling", approved, corefixture.MessageRefs(third.MessageID)[0])
			require.Len(t, corefixture.WorkEvents(t, p, "issue_blocked"), 2)
			require.Len(t, corefixture.WorkEvents(t, p, "issue_unblocked"), 2)
			require.Empty(t, corefixture.WorkEvents(t, p, "issue_completed"))
			require.Empty(t, corefixture.WorkEvents(t, p, "issue_reopened"))
			require.Len(t, corefixture.Page(t, p, "outbox-messages?issueId="+owner.OwnerID).Items, 2)
		})
	}
}
