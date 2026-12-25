package core_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestTicketNativeWorkLifecycle(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	owner, source := nativeWorkIssue(t, f, p, peer, router, "implementation")
	other, foreign := nativeWorkIssue(t, f, p, peer, router, "unrelated")
	issue := startRoleMCP(t, f, owner)
	otherIssue := startRoleMCP(t, f, other)
	create := corefixture.TicketInput("", "implement")
	create.Content = corefixture.WorkContent("Implement and test")
	create.Refs = corefixture.MessageRefs(foreign.MessageID)
	mcpWorkError(t, issue, "create_ticket", "not_found", create)
	create.Refs[0].Inline = true
	mcpWorkError(t, issue, "create_ticket", "not_found", create)
	create.Refs = corefixture.MessageRefs(source.MessageID)
	impl := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	require.Equal(t, "mass-i1-t3", impl.Ticket.ID)
	require.Equal(t, impl, mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create))
	create.Title = "changed"
	mcpWorkError(t, issue, "create_ticket", "conflict", create)
	review := corefixture.TicketInput("", "review")
	review.Title = "Independent acceptance"
	review.Template = "review"
	pending := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", review)
	require.Nil(t, pending.SessionBinding)
	require.Equal(t, "pending", pending.Ticket.Status)
	require.NotEmpty(t, pending.Ticket.CurrentSessionBindingID)
	context := corefixture.TicketLifecycle("context", pending.Ticket)
	context.Refs = corefixture.MessageRefs(source.MessageID)
	extra := mcpWork[ticketpkg.WorkReceipt](t, issue, "supplement_ticket", context)
	require.Nil(t, extra.SessionBinding)
	require.Equal(t, "pending", extra.Ticket.Status)
	require.Len(t, ticketBindings(t, p), 2)
	worker := corefixture.WaitBinding(t, p, "ticket", impl.SessionBinding.ID, "ready")
	implementer := startRoleMCP(t, f, worker)
	receive := func(session string, ids ...string) string {
		t.Helper()
		call := peer.next(t, "turn/start")
		require.Equal(t, session, call.session)
		decodeInternalBatch(t, call, ids...)
		require.NotContains(t, call.text, "internal_info")
		require.NotContains(t, call.text, "sessionBindingId")
		call.accept()
		for _, id := range ids {
			corefixture.WaitWorkEvent(t, p, id, "sent")
		}
		return call.text
	}
	require.Contains(t, receive(worker.SessionID, impl.NotificationEventID), "Implement and test")
	read := func(c *roleMCPClient) {
		t.Helper()
		msg := mcpWork[model.Message](t, c, "get_trigger_message", map[string]string{"messageId": source.MessageID})
		require.Equal(t, source.MessageID, msg.ID)
		require.NotEmpty(t, msg.Content)
		require.Empty(t, msg.ReplyTarget)
	}
	read(implementer)
	extraInput := mcpWork[ticketpkg.WorkReceipt](t, issue, "supplement_ticket", corefixture.TicketLifecycle("background", impl.Ticket))
	contextCall := peer.next(t, "thread/inject_items")
	require.Equal(t, worker.SessionID, contextCall.session)
	decodeInternalBatch(t, contextCall, extraInput.NotificationEventID)
	contextCall.accept()
	corefixture.WaitWorkEvent(t, p, extraInput.NotificationEventID, "sent")
	impl.Ticket = extraInput.Ticket
	mcpWorkError(t, implementer, "complete_ticket", "forbidden", acceptance("self", impl.Ticket, impl.NotificationEventID))
	mcpWorkError(t, implementer, "reply_issue", "not_found", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("self grant"), Refs: corefixture.MessageRefs(foreign.MessageID)})
	mcpWorkError(t, implementer, "get_trigger_message", "not_found", map[string]string{"messageId": foreign.MessageID})
	reply := func(c *roleMCPClient, text string, refs ...ticketpkg.EventReference) string {
		t.Helper()
		req := ticketpkg.ReplyIssueRequest{OperationID: text, Content: corefixture.MarkdownReply(text), Refs: refs}
		result := mcpWork[ticketpkg.ReplyReceipt](t, c, "reply_issue", req)
		require.Equal(t, result, mcpWork[ticketpkg.ReplyReceipt](t, c, "reply_issue", req))
		require.Contains(t, receive(owner.SessionID, result.EventID), text)
		return result.EventID
	}
	send := func(op string, ticket ticketpkg.Ticket, evidence string) ticketpkg.WorkReceipt {
		t.Helper()
		req := corefixture.TicketLifecycle(op, ticket)
		req.Refs = []ticketpkg.EventReference{{Kind: "internal_event", ID: evidence}}
		return mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", req)
	}
	first := reply(implementer, "commit abc")
	verify := send("Review abc", extra.Ticket, first)
	reviewer := corefixture.WaitBinding(t, p, "ticket", verify.SessionBinding.ID, "ready")
	require.NotEqual(t, worker.SessionID, reviewer.SessionID)
	verifier := startRoleMCP(t, f, reviewer)
	read(verifier)
	reviewInput := mcpWork[corefixture.InternalEvent](t, verifier, "get_internal_event", map[string]string{"event_id": first})
	require.Equal(t, first, reviewInput.ID)
	require.NotNil(t, reviewInput.Content)
	require.Equal(t, corefixture.MarkdownReply("commit abc"), *reviewInput.Content)
	injected := peer.next(t, "thread/inject_items")
	require.Equal(t, reviewer.SessionID, injected.session)
	decodeInternalBatch(t, injected, extra.NotificationEventID)
	injected.accept()
	corefixture.WaitWorkEvent(t, p, extra.NotificationEventID, "sent")
	require.Contains(t, receive(reviewer.SessionID, verify.NotificationEventID), "Review abc")
	mcpWorkError(t, verifier, "reply_issue", "not_found", ticketpkg.ReplyIssueRequest{
		Content: corefixture.MarkdownReply("Unknown evidence"), Refs: []ticketpkg.EventReference{{Kind: "internal_event", ID: "missing"}},
	})
	mcpWorkError(t, verifier, "reply_issue", "not_found", map[string]any{
		"triggerEventId": first, "content": corefixture.MarkdownReply("Wrong trigger"),
	})
	sibling := ticketpkg.EventReference{Kind: "internal_event", ID: first}
	rejected := reply(verifier, "Missing regression test", sibling)
	saved := corefixture.ReadRecord[struct{ Refs []ticketpkg.EventReference }](t, p, "internal-events/"+rejected)
	require.Equal(t, []ticketpkg.EventReference{sibling}, saved.Refs)
	fix := send("Add regression test", impl.Ticket, rejected)
	require.Contains(t, receive(worker.SessionID, fix.NotificationEventID), "Add regression test")
	fixed := reply(implementer, "commit def")
	again := send("Review def", verify.Ticket, fixed)
	require.Contains(t, receive(reviewer.SessionID, again.NotificationEventID), "Review def")
	passed := reply(verifier, "Verified def")
	otherWork := mcpWork[ticketpkg.WorkReceipt](t, otherIssue, "create_ticket", corefixture.TicketInput("", "foreign"))
	mcpWorkError(t, otherIssue, "complete_ticket", "not_found", acceptance("foreign-target", fix.Ticket, passed))
	mcpWorkError(t, otherIssue, "complete_ticket", "not_found", acceptance("unknown", otherWork.Ticket, "missing"))
	supplement := corefixture.TicketLifecycle("foreign-context", otherWork.Ticket)
	supplement.Refs = []ticketpkg.EventReference{{Kind: "internal_event", ID: passed}}
	updated := mcpWork[ticketpkg.WorkReceipt](t, otherIssue, "supplement_ticket", supplement)
	accepted := mcpWork[ticketpkg.WorkReceipt](t, otherIssue, "complete_ticket", acceptance("foreign-accept", updated.Ticket, passed))
	require.Equal(t, "completed", accepted.Ticket.Status)
	conclusion := corefixture.CompleteIssue("finish", 1, foreign.MessageID)
	conclusion["refs"] = supplement.Refs
	finished := mcpWork[issuepkg.Issue](t, otherIssue, "complete_issue", conclusion)
	require.Equal(t, "completed", finished.Status)
	for _, item := range []ticketpkg.Ticket{fix.Ticket, again.Ticket} {
		result := mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", acceptance("accept-"+item.ID, item, passed))
		require.Equal(t, "completed", result.Ticket.Status)
		require.Equal(t, corefixture.WorkContent("Reviewed the checks"), result.Ticket.StatusContent)
		require.Equal(t, item.CurrentSessionBindingID, result.Ticket.CurrentSessionBindingID)
		history := mcpWork[struct {
			Events []struct {
				Kind string
				Refs []ticketpkg.EventReference
			}
		}](t, issue, "list_internal_events", map[string]string{"ticketId": item.ID})
		require.NotEmpty(t, history.Events)
		require.Equal(t, "ticket_completed", history.Events[0].Kind)
		require.Equal(t, []ticketpkg.EventReference{{Kind: "internal_event", ID: passed}}, history.Events[0].Refs)
	}
	activity, _ := issueEvents(t, p, "issueId="+owner.OwnerID+"&filter=ticket")
	require.GreaterOrEqual(t, len(activity), 2)
	for _, row := range activity[:2] {
		require.Equal(t, "ticket_completed", row.Kind)
		require.Equal(t, []ticketpkg.EventReference{{Kind: "internal_event", ID: passed}}, row.Refs)
	}
	evidence := corefixture.ReadRecord[struct {
		Sender  corefixture.EventParty  `json:"sender"`
		Content model.StructuredContent `json:"content"`
	}](t, p, "internal-events/"+passed)
	require.Equal(t, reviewer.OwnerID, evidence.Sender.TicketID)
	require.Equal(t, corefixture.MarkdownReply("Verified def"), evidence.Content)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 4)
	mcpWorkError(t, implementer, "reply_issue", "stale_binding", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("late")})
}

func TestTicketConcurrentRepliesAndRestart(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	owner, token := workBoundaryIssue(t, f, p)
	issue := startRoleMCP(t, f, owner)
	create := corefixture.TicketInput(f.Dir, "start")
	create.Content = corefixture.WorkContent("Full work")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	b := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	ticketToken := corefixture.RoleToken(t, f, b)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_reply BEFORE INSERT ON internal_events WHEN NEW.kind='ticket_reply' BEGIN SELECT RAISE(ABORT,'reply'); END`)
	require.NoError(t, err)
	req := ticketpkg.ReplyIssueRequest{OperationID: "retry", Content: corefixture.MarkdownReply(strings.Repeat("evidence", 1800))}
	ticket := startRoleMCP(t, f, b)
	mcpWorkError(t, ticket, "reply_issue", "unavailable", req)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply"))
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_reply")
	require.NoError(t, err)
	results := make(chan corefixture.MCPHTTPResult, 8)
	for i := range 8 {
		args := req
		if i >= 4 {
			args.OperationID = strconv.Itoa(i)
		}
		request, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, ticketToken, "reply_issue", args)
		require.NoError(t, err)
		go func() { results <- corefixture.DoMCPRequest(request) }()
	}
	for range 8 {
		result := <-results
		require.NoError(t, result.Err)
		require.Equal(t, http.StatusOK, result.Status)
		require.Contains(t, string(result.Body), "event_id")
		require.NotContains(t, string(result.Body), `"isError":true`)
	}
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 5)
	saved := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", req)
	mcpWorkError(t, ticket, "reply_issue", "conflict", ticketpkg.ReplyIssueRequest{OperationID: req.OperationID, Content: corefixture.MarkdownReply("changed")})
	corefixture.WaitWorkEvent(t, p, saved.EventID, "sent")
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready")
	require.Equal(t, saved, corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, ticketToken, "reply_issue", req))
	require.Equal(t, work, corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", create))
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 5)
	var event struct{ Content model.StructuredContent }
	raw := corefixture.RoleWork[json.RawMessage](t, p, token, "get_internal_event", map[string]string{"event_id": saved.EventID})
	require.NoError(t, json.Unmarshal(raw, &event))
	require.Equal(t, req.Content, event.Content)
	require.NotContains(t, string(raw), "internal_info")
}

func TestTicketContextBlockAndRestart(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.Mu.Lock()
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	_, token := workBoundaryIssue(t, f, p)
	command := func(tool string, req any) ticketpkg.WorkReceipt {
		t.Helper()
		return corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, tool, req)
	}
	pending := command("create_ticket", corefixture.TicketInput(f.Dir, "pending"))
	binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+pending.Ticket.CurrentSessionBindingID)
	require.Equal(t, pending.Ticket.ID, binding.OwnerID)
	require.Equal(t, 1, binding.Generation)
	require.Equal(t, "unassigned", binding.State)
	require.Empty(t, binding.SessionUID)
	require.False(t, binding.PreparationStarted)
	extra := command("supplement_ticket", corefixture.TicketLifecycle("context", pending.Ticket))
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "issue", pending.Ticket.IssueID, "ready")
	require.Equal(t, []sessionpkg.SessionBinding{binding}, ticketBindings(t, p))
	_, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
	require.Error(t, err)
	started := command("send_to_ticket", corefixture.TicketLifecycle("start", extra.Ticket))
	b := corefixture.WaitBinding(t, p, "ticket", started.SessionBinding.ID, "ready")
	require.Equal(t, binding.ID, b.ID)
	require.Equal(t, binding.Generation, b.Generation)
	corefixture.WaitWorkEvent(t, p, extra.NotificationEventID, "sent")
	corefixture.WaitWorkEvent(t, p, started.NotificationEventID, "sent")
	receipt := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("Need access")})
	require.NotEmpty(t, receipt.EventID)
	reason := corefixture.TicketLifecycle("external access", started.Ticket)
	blocked := command("block_ticket", reason)
	require.Equal(t, "blocked", blocked.Ticket.Status)
	require.Equal(t, reason.Content, blocked.Ticket.StatusContent)
	resumed := command("send_to_ticket", corefixture.TicketLifecycle("granted", blocked.Ticket))
	require.Nil(t, resumed.Ticket.StatusContent)
	require.Equal(t, b.ID, resumed.Ticket.CurrentSessionBindingID)
	corefixture.WaitWorkEvent(t, p, resumed.NotificationEventID, "sent")
	second := command("create_ticket", corefixture.TicketInput(f.Dir, "second"))
	canceled := command("cancel_ticket", corefixture.TicketLifecycle("cancel", second.Ticket))
	reopened := command("reopen_ticket", corefixture.TicketLifecycle("restart", canceled.Ticket))
	require.Equal(t, "active", reopened.Ticket.Status)
	require.Nil(t, reopened.Ticket.StatusContent)
	require.NotEmpty(t, reopened.Ticket.CurrentSessionBindingID)
	corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "sent")
}

type ticketIdentityConflict struct {
	transport.API
	replacedUID atomic.Pointer[string]
}

func (api *ticketIdentityConflict) GetSession(ref resource.SessionRef) (resource.Session, error) {
	session, err := api.API.GetSession(ref)
	if uid := api.replacedUID.Load(); err == nil && uid != nil && session.Metadata.UID == *uid {
		session.Metadata.UID = "replacement-uid"
	}
	return session, err
}

func TestTicketRejectWorkAfterBindingConflict(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	api := &ticketIdentityConflict{API: boundary.Svc}
	rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "ticket-conflict"})
	require.NoError(t, err)
	server := httptest.NewServer(rpc)
	t.Cleanup(func() { rpc.Shutdown(); server.Close() })
	f := corefixture.New(t)
	f.ConfigureExecution("ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc")
	p := f.Start()
	owner, _ := workBoundaryIssue(t, f, p)
	issue := startRoleMCP(t, f, owner)
	create := corefixture.TicketInput(f.Dir, "start")
	create.Content = corefixture.WorkContent("Verify A")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, binding), "reply_issue", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("A complete")})
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")

	api.replacedUID.Store(&binding.SessionUID)
	update := updateReminderWork(t, issue, work)
	blocked := corefixture.WaitBinding(t, p, "ticket", binding.ID, "blocked")
	require.Equal(t, "session_configuration_conflict", blocked.LastError)
	api.replacedUID.Store(nil)
	notices := corefixture.WorkEvents(t, p, "ticket_execution_unconfirmed")
	require.Len(t, notices, 1)
	require.Len(t, notices[0].Refs, 2)
	require.Contains(t, string(notices[0].Refs[1]), update.NotificationEventID)
	corefixture.WaitWorkEvent(t, p, notices[0].ID, "sent")

	follow := corefixture.TicketLifecycle("send-C", update.Ticket)
	for _, phase := range []string{"normal", "restart"} {
		if phase == "restart" {
			p.Stop(t, true)
			p = f.Start()
			owner = corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready")
			issue = startRoleMCP(t, f, owner)
		}
		require.Equal(t, update, updateReminderWork(t, issue, work))
		before := corefixture.Page(t, p, "internal-events")
		failure := mcpWorkError(t, issue, "send_to_ticket", "failed_precondition", follow)
		require.Contains(t, failure.Message, blocked.LastError)
		require.Equal(t, update.Ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+update.Ticket.ID))
		require.Equal(t, []sessionpkg.SessionBinding{blocked}, ticketBindings(t, p))
		require.Equal(t, before, corefixture.Page(t, p, "internal-events"))
	}
}
