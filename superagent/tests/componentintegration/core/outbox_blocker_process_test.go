package core_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestOutboxQuotedRepliesAddressOneBlockerAndResumeCurrentSessionBinding(t *testing.T) {
	t.Parallel()
	boundary, f := corefixture.NewRouteBoundary(t), corefixture.New(t)

	otherSource := core.Source{Source: "other", AccountID: "account-2"}
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)
	origin := corefixture.TriggerInput("questions-origin")
	source := corefixture.SubmitTriggerInput(t, p, f, origin)
	route := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("questions-topic", []string{source.MessageID}, f.Dir))
	topic := corefixture.WaitBinding(t, p, "topic", route.Targets[0].TopicID, "ready")
	role := corefixture.RoleToken(t, f, topic)
	create := corefixture.TicketInput(f.Dir, "question-a")
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, role, "create_ticket", create)
	corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	second := corefixture.RoleWork[core.WorkReceipt](t, p, role, "create_ticket", corefixture.TicketInput(f.Dir, "question-b")).Ticket
	add := func(ticket core.Ticket, operation string, reasons ...core.BlockerInput) core.Ticket {
		return corefixture.RoleWork[core.WorkReceipt](t, p, role, "ticket_update_blockers", core.UpdateBlockersRequest{
			OperationID: operation, TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Add: reasons,
		}).Ticket
	}
	a := add(work.Ticket, "wait-a", corefixture.Human("Confirm the region"), corefixture.Human("Confirm the date"))
	b := add(second, "wait-b", corefixture.Human("Confirm the owner"))
	require.Equal(t, "mass-t1-t1-b1", a.Blockers[0].ID)
	require.Equal(t, "mass-t1-t1-b2", a.Blockers[1].ID)
	require.Equal(t, "mass-t1-t2-b1", b.Blockers[0].ID)
	ask := func(ticket core.Ticket, blocker core.Blocker, id string) core.OutboxItem {
		ref := &core.BlockerRef{TicketID: ticket.ID, BlockerID: blocker.ID}
		req := core.ReplyRequest{OperationID: "ask-" + id, MessageID: source.MessageID, Content: corefixture.MarkdownReply(blocker.Reason), BlockerRef: ref}
		item := corefixture.RoleWork[core.OutboxItem](t, p, role, "send_reply", req)
		require.Equal(t, ref, item.BlockerRef)
		return item
	}
	region := ask(a, a.Blockers[0], "a1")
	date := ask(a, a.Blockers[1], "a2")
	owner := ask(b, b.Blockers[0], "b")
	code, raw := corefixture.RequestMCPTool(t, p.Endpoint, "send_reply", routerToken,
		core.ReplyRequest{OperationID: "router-blocker", MessageID: source.MessageID, Content: corefixture.MarkdownReply("Ask"), BlockerRef: region.BlockerRef})
	errorCode(t, code, raw, http.StatusForbidden, "forbidden")

	markSent := func(item core.OutboxItem) {
		corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(item, "sent", ""))
	}
	markSent(date)
	markSent(owner)
	quote := func(id, outboxID, text string) core.SubmitTriggerMessageRequest {
		msg := corefixture.TriggerInput(id)
		msg.Message.Content[0].Text.Text = text
		msg.InReplyToOutboxID = outboxID
		return msg
	}
	match := func(msg core.Receipt) corefixture.QuotedReplyRecord {
		return corefixture.RoleWork[corefixture.QuotedReplyRecord](t, p, role, "get_message", map[string]string{"messageId": msg.MessageID})
	}

	ambiguous := corefixture.SubmitTriggerInput(t, p, f, quote("ambiguous", "", "Yes"))
	require.Nil(t, match(ambiguous).QuotedReply)
	partialInput := quote("partial-region", region.ID, "Use east region")
	code, raw = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, partialInput)
	errorCode(t, code, raw, http.StatusConflict, "failed_precondition")
	markSent(region)
	partial := corefixture.SubmitTriggerInput(t, p, f, partialInput)
	require.NotNil(t, match(partial).QuotedReply)
	require.Equal(t, region.ID, match(partial).QuotedReply.OutboxID)
	require.Equal(t, *region.BlockerRef, match(partial).QuotedReply.BlockerRef)
	list := corefixture.RoleWork[core.Page](t, p, role, "list_messages", map[string]any{"threadId": source.ThreadID})
	require.Len(t, list.Items, 3)
	require.Contains(t, string(list.Items[2]), region.ID)

	wrongThread := quote("wrong-thread", date.ID, "Date")
	corefixture.SetTriggerConversation(&wrongThread, "elsewhere")
	code, raw = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, wrongThread)
	errorCode(t, code, raw, http.StatusConflict, "failed_precondition")
	foreign := quote("foreign-account", date.ID, "Date")
	code, raw = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, foreign, otherSource)
	errorCode(t, code, raw, http.StatusConflict, "failed_precondition")
	require.Equal(t, a, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+a.ID))
	require.Equal(t, b, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+b.ID))
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_session_update"))

	resolve := func(operation string, ticket core.Ticket, blockerID string, msg core.Receipt) core.UpdateBlockersRequest {
		return core.UpdateBlockersRequest{
			OperationID: operation, TicketID: ticket.ID, ExpectedRevision: ticket.Revision,
			Resolve: []core.BlockerResolution{{BlockerID: blockerID, Reason: "Confirmed by the user", MessageID: msg.MessageID}},
		}
	}
	for _, wrong := range []core.UpdateBlockersRequest{
		resolve("wrong-ticket", b, b.Blockers[0].ID, partial),
		resolve("wrong-part", a, a.Blockers[1].ID, partial),
	} {
		code, raw = corefixture.RequestMCPTool(t, p.Endpoint, "ticket_update_blockers", role, wrong)
		errorCode(t, code, raw, http.StatusConflict, "failed_precondition")
	}
	resolved := corefixture.RoleWork[core.WorkReceipt](t, p, role, "ticket_update_blockers", resolve("resolve-region", a, a.Blockers[0].ID, partial))
	require.Equal(t, "blocked", resolved.Ticket.Status)
	require.Equal(t, a.Blockers[1:], resolved.Ticket.Blockers)
	require.Equal(t, partial.MessageID, resolved.Ticket.ResolvedBlockers[0].Resolution.MessageID)
	require.Empty(t, resolved.NotificationEventID)
	a = resolved.Ticket

	final := corefixture.SubmitTriggerInput(t, p, f, quote("date-answer", date.ID, "Tuesday UTC"))
	corefixture.WaitRouteStatus(t, p, final.EventID, "sent")
	require.Equal(t, *date.BlockerRef, match(final).QuotedReply.BlockerRef)
	continueWork := resolve("resolve-date-and-continue", a, a.Blockers[0].ID, final)
	continueWork.NotifyTicketSession = true
	continueWork.UnblockedStatus = "active"
	p.Stop(t, true)
	stage := "internal_event_before_settlement"
	p = f.Start("SUPERAGENT_TEST_GATE_DIR="+f.Dir, "SUPERAGENT_TEST_GATE_STAGE="+stage)
	topic = corefixture.WaitBinding(t, p, "topic", topic.OwnerID, "ready")
	role = corefixture.RoleToken(t, f, topic)
	require.Equal(t, *date.BlockerRef, match(final).QuotedReply.BlockerRef)
	continued := corefixture.RoleWork[core.WorkReceipt](t, p, role, "ticket_update_blockers", continueWork)
	require.Equal(t, work.SessionBinding.ID, continued.Ticket.CurrentSessionBindingID)
	require.Equal(t, "active", continued.Ticket.Status)
	require.Empty(t, continued.Ticket.Blockers)
	require.Equal(t, region.BlockerRef.BlockerID, continued.Ticket.ResolvedBlockers[0].ID)
	require.Equal(t, date.BlockerRef.BlockerID, continued.Ticket.ResolvedBlockers[1].ID)
	require.NotEmpty(t, continued.NotificationEventID)
	waitWorkGate(t, f.Dir, stage)
	p.Stop(t, true)
	p = f.Start()
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "ticket_update_blockers", role, continueWork)
	errorCode(t, status, body, http.StatusConflict, "conflict")
	require.Equal(t, continued.Ticket, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+a.ID))
	delivered := corefixture.WaitWorkEvent(t, p, continued.NotificationEventID, "sent")
	require.Equal(t, "ticket_session_update", delivered.Kind)
	require.Equal(t, work.SessionBinding.ID, delivered.Recipient.SessionBindingID)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_session_update"), 1)
	require.Equal(t, b, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+b.ID))

	reblocked := add(continued.Ticket, "new-region-blocker", corefixture.Human("Confirm the region"))
	require.Equal(t, "mass-t1-t1-b3", reblocked.Blockers[0].ID)
	late := corefixture.SubmitTriggerInput(t, p, f, quote("late-region", region.ID, "The region is still east"))
	require.Equal(t, *region.BlockerRef, match(late).QuotedReply.BlockerRef)
	code, raw = corefixture.RequestMCPTool(t, p.Endpoint, "ticket_update_blockers", role,
		resolve("late-is-old", reblocked, reblocked.Blockers[0].ID, late))
	errorCode(t, code, raw, http.StatusConflict, "failed_precondition")
	require.Equal(t, reblocked, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+a.ID))
}
