package core_test

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func waitIssueArchive(t *testing.T, boundary *corefixture.RouteBoundary, p *corefixture.Process, value any) {
	t.Helper()
	var id, sessionName string
	switch b := value.(type) {
	case sessionpkg.SessionBinding:
		id, sessionName = b.ID, b.Namespace+"/"+b.Name
	default:
		t.Fatalf("unsupported binding type %T", value)
	}
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+id)
		session, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: current.Namespace, Name: current.Name})
		return err == nil && session.Spec.Archived && current.Archive == nil && current.SessionID == session.Status.NativeID &&
			sessionName == session.Metadata.Namespace+"/"+session.Metadata.Name
	}, 10*time.Second, 30*time.Millisecond, "binding %s", id)
}

func TestManualArchiveFencesRoleToolsUntilInput(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	denyArchived := func(b sessionpkg.SessionBinding, token, tool string, args any) {
		t.Helper()
		ref := resource.SessionRef{Namespace: b.Namespace, Name: b.Name}
		archived, err := boundary.Svc.ArchiveSessionWithForce(t.Context(), ref, false)
		require.NoError(t, err)
		require.True(t, archived.Spec.Archived)
		status, body := corefixture.RequestMCPTool(t, p.Endpoint, tool, token, args)
		errorCode(t, status, body, http.StatusConflict, "stale_binding")
		current, err := boundary.Svc.GetSession(ref)
		require.NoError(t, err)
		require.True(t, current.Spec.Archived)
		require.Equal(t, b.Namespace+"/"+b.Name, current.Metadata.Namespace+"/"+current.Metadata.Name)
	}

	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	routerToken := corefixture.RoleToken(t, f, router)
	first := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("first"))
	corefixture.WaitRouteStatus(t, p, first.EventID, "sent")
	route := corefixture.NewRoute("route", f.Dir, first)
	denyArchived(router, routerToken, "route_trigger_messages", route)
	require.Empty(t, internalRows(t, f, "kind='routed_message'"))
	second := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("second"))
	corefixture.WaitRouteStatus(t, p, second.EventID, "sent")
	decision := corefixture.Decide(t, p, routerToken, corefixture.NewRoute("both", f.Dir, first, second))
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, second.MessageID, "issue", issue.OwnerID)
	issueToken := corefixture.RoleToken(t, f, issue)
	create := corefixture.TicketInput(f.Dir, "during-archive")
	create.Content = corefixture.WorkContent("Start")
	denyArchived(issue, issueToken, "create_ticket", create)
	require.Empty(t, internalRows(t, f, "kind='ticket_created'"))
	follow := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("follow"))
	corefixture.WaitDelivered(t, p, follow.MessageID, "issue", issue.OwnerID)
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketToken := corefixture.RoleToken(t, f, ticket)
	reply := ticketpkg.ReplyIssueRequest{OperationID: "reply", Content: corefixture.MarkdownReply("Done")}
	denyArchived(ticket, ticketToken, "reply_issue", reply)
	require.Empty(t, internalRows(t, f, "kind='ticket_reply'"))
	next := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "send_to_ticket", corefixture.StartRequest("continue", work.Ticket))
	corefixture.WaitWorkEvent(t, p, next.NotificationEventID, "sent")
	corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, ticketToken, "reply_issue", reply)
	require.Len(t, internalRows(t, f, "kind='ticket_reply'"), 1)
}

func TestIssueArchiveCompletionTransaction(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	route := func(name string) (sessionpkg.SessionBinding, model.Receipt) {
		input := corefixture.TriggerInput(name)
		corefixture.SetTriggerConversation(&input, name)
		source := corefixture.SubmitTriggerInput(t, p, f, input)
		decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute(name, f.Dir, source))
		owner := decision.Targets[0].IssueID
		b := corefixture.WaitBinding(t, p, "issue", owner, "ready")
		corefixture.WaitDelivered(t, p, source.MessageID, "issue", owner)
		return b, source
	}
	other, _ := route("unrelated")
	b, source := route("archive")
	issue := startRoleMCP(t, f, b)
	create := func(name string) ticketpkg.Ticket {
		return mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(f.Dir, name)).Ticket
	}
	pending := create("pending")
	blocked := block(t, issue, create("blocked"), "wait", "Waiting")
	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", create("cancel-me"))).Ticket
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("start", create("active")))
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	ticket := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	// Seed retired rows with distinct live resources, including a historical
	// Issue that must not wait on its successor's pending reply.
	db := issueRecoveryDB(t, f)
	historical := func(current sessionpkg.SessionBinding) sessionpkg.SessionBinding {
		original, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: current.Namespace, Name: current.Name})
		require.NoError(t, err)
		old := current
		old.ID, old.Name, old.Generation = "old-"+current.ID, "old-"+current.Name, 0
		session, err := boundary.Svc.CreateSession(t.Context(), resource.Session{Metadata: resource.Metadata{Namespace: old.Namespace, Name: old.Name}, Spec: original.Spec})
		require.NoError(t, err)
		old.SessionID, old.SessionUID = session.Status.NativeID, session.Metadata.Namespace+"/"+session.Metadata.Name
		old.State, old.RetiredAt, old.RetiredReason = "revoked", current.CreatedAt, "replaced"
		raw, err := json.Marshal(old)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
   SELECT ?,role,owner_id,0,created_at,hex(randomblob(32)),'revoked',? FROM session_bindings WHERE id=?`, old.ID, raw, current.ID)
		require.NoError(t, err)
		return old
	}
	oldIssue, oldTicket := historical(b), historical(ticket)
	completed := mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", acceptance("earlier", create("completed"), work.NotificationEventID)).Ticket
	reply := mcpWork[delivery.OutboxItem](t, issue, "reply_trigger_message", delivery.ReplyRequest{OperationID: "final", MessageID: source.MessageID, Content: corefixture.MarkdownReply("Finished")})
	decision := corefixture.CompleteIssue("finish", 1, source.MessageID)
	mcpWorkError(t, issue, "complete_issue", "not_found", corefixture.CompleteIssue("finish", 1, "missing"))
	_, err := db.ExecContext(t.Context(), `CREATE TRIGGER reject_done BEFORE INSERT ON internal_events WHEN NEW.kind='issue_completed' BEGIN SELECT RAISE(ABORT,'rollback'); END`)
	require.NoError(t, err)
	mcpWorkError(t, issue, "complete_issue", "unavailable", decision)
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_done")
	require.NoError(t, err)
	read := func(before ticketpkg.Ticket) ticketpkg.Ticket {
		return corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+before.ID)
	}
	unfinished := []ticketpkg.Ticket{pending, blocked, work.Ticket}
	for _, before := range unfinished {
		require.Equal(t, before, read(before))
	}
	require.Nil(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+ticket.ID).Stop)
	done := mcpWork[issuepkg.Issue](t, issue, "complete_issue", decision)
	require.Equal(t, done, mcpWork[issuepkg.Issue](t, issue, "complete_issue", decision))
	mcpWorkError(t, issue, "complete_issue", "conflict", corefixture.CompleteIssue("finish", 2, source.MessageID))
	for _, before := range unfinished {
		after := read(before)
		require.Equal(t, "completed", after.Status)
		require.Equal(t, before.Revision+1, after.Revision)
		require.Equal(t, done.StatusContent, after.StatusContent)
		require.Len(t, internalRows(t, f, `kind='ticket_completed' AND sender_id=? AND receiver_id=? AND internal_info->>'$.completedByIssue'=? AND internal_info->>'$.previousStatus'=? AND refs->>'$[0].id'=?`, b.OwnerID, before.ID, b.OwnerID, before.Status, source.MessageID), 1)
	}
	require.Equal(t, canceled, read(canceled))
	require.Equal(t, completed, read(completed))
	corefixture.WaitObservedStop(t, p, "session-bindings", ticket.ID)
	for _, binding := range []sessionpkg.SessionBinding{ticket, oldIssue, oldTicket} {
		waitIssueArchive(t, boundary, p, binding)
	}
	p.Stop(t, false)
	p = f.Start()
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID)
		return current.Archive != nil && current.Archive.LastError == "awaiting_settlement"
	}, 5*time.Second, 30*time.Millisecond)
	for _, binding := range []sessionpkg.SessionBinding{b, router, other} {
		session, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
		require.NoError(t, err)
		require.False(t, session.Spec.Archived)
	}
	observeFixtureState(t, boundary, b, events.Running)
	require.Equal(t, "sent", corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(reply, "sent", "")).Status)
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID)
		return current.Archive != nil && current.Archive.LastError != "" && current.Archive.LastError != "awaiting_settlement"
	}, 5*time.Second, 30*time.Millisecond)
	session, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: b.Namespace, Name: b.Name})
	require.NoError(t, err)
	require.False(t, session.Spec.Archived)
	require.Equal(t, events.Running, session.Status.State)
	observeFixtureIdle(t, boundary, b)
	waitIssueArchive(t, boundary, p, b)
}

func TestIssueArchiveLateTicketCreate(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	var hold atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	proxy := corefixture.ControlRPC(t, boundary.URL, nil, func(method string) {
		if method == "session/create" && hold.CompareAndSwap(true, false) {
			close(started)
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
	})
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	b, token := workBoundaryIssue(t, f, p)
	hold.Store(true)
	req := corefixture.TicketInput(f.Dir, "late")
	req.Content = corefixture.WorkContent("Prepare checks")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", req)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Create did not start")
	}
	decision := corefixture.CompleteIssue("finish", 1, "")
	decision["refs"] = []map[string]string{{"kind": "internal_event", "id": work.NotificationEventID}}
	done := corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", decision)
	close(release)
	require.Equal(t, b.OwnerID, done.ID)
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "send_to_ticket", token, corefixture.StartRequest("late-send", work.Ticket))
	errorCode(t, status, data, http.StatusConflict, "failed_precondition")

	waitIssueArchive(t, boundary, p, *work.SessionBinding)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "superseded").SentAt)
}

func TestIssueArchiveConcurrentDispatch(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	b, token := workBoundaryIssue(t, f, p)
	ticket := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", corefixture.TicketInput(f.Dir, "concurrent")).Ticket
	evidence := internalRows(t, f, "kind='ticket_created'")
	require.Len(t, evidence, 1)
	decision := corefixture.CompleteIssue("finish", 1, "")
	decision["refs"] = []map[string]string{{"kind": "internal_event", "id": evidence[0].ID}}
	request, err := corefixture.NewMCPToolRequest(t.Context(), p.Endpoint, token, "send_to_ticket", corefixture.StartRequest("race", ticket))
	require.NoError(t, err)
	result := make(chan corefixture.MCPHTTPResult, 1)
	go func() { result <- corefixture.DoMCPRequest(request) }()
	done := corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", decision)
	response := <-result
	require.NoError(t, response.Err)
	status, body := corefixture.NormalizeMCPToolResult(t, response.Status, response.Body)
	final := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID)
	require.Equal(t, "completed", final.Status)
	if status == http.StatusOK {
		require.Equal(t, ticket.Revision+2, final.Revision)
		require.NotEmpty(t, final.CurrentSessionBindingID)
	} else {
		errorCode(t, status, body, http.StatusConflict, "failed_precondition")
		require.Equal(t, ticket.Revision+1, final.Revision)
		require.Empty(t, final.CurrentSessionBindingID)
	}
	reopened := corefixture.RoleWork[issuepkg.Issue](t, p, token, "reopen_issue", corefixture.ReopenIssue("resume", done.Revision))
	require.Equal(t, "active", reopened.Status)
	require.Nil(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID).Archive)
	require.Equal(t, final, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID))
}

func TestIssueArchiveScheduledInputWinsInFlight(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	var archives atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	proxy := corefixture.ControlRPC(t, boundary.URL, nil, func(method string) {
		if method == "session/archive" && archives.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
	})
	f, operator := corefixture.EventFixture(t, proxy)
	p := f.Start()
	b, token := workBoundaryIssue(t, f, p)
	task := corefixture.RoleWork[scheduledtask.ScheduledTask](t, p, token, "create_scheduled_task", corefixture.ScheduledTaskInput("wake", time.Now().UTC().Add(time.Hour).Format(time.RFC3339)))
	evidence := internalRows(t, f, "kind='routed_message'")
	require.Len(t, evidence, 1)
	decision := corefixture.CompleteIssue("finish", 1, "")
	decision["refs"] = []map[string]string{{"kind": "internal_event", "id": evidence[0].ID}}
	done := corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", decision)
	select {
	case <-started:
	case <-time.After(8 * time.Second):
		t.Fatal("archive did not start")
	}
	message := triggerOwnedTask(t, p, operator, task.ID)
	require.Nil(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID).Archive)
	close(release)
	require.Equal(t, message.EventID, corefixture.WaitDelivered(t, p, message.MessageID, "issue", b.OwnerID))
	waitIssueArchive(t, boundary, p, b)
	require.EqualValues(t, 2, archives.Load())
	require.Equal(t, done, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+b.OwnerID))
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Len(t, boundary.Driver.Inputs[boundary.NativeID(t, b.SessionID)], 2)
}

func TestIssueArchiveRestartBeforeAndAfterApply(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"before_rpc", "after_apply"} {
		t.Run(phase, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			var archives atomic.Int32
			applied := newReconciliationGate(t, 1)
			defer applied.open()
			proxy := corefixture.ProxyRPC(t, boundary.URL, func(method string, _ func()) bool {
				return method == "session/archive" && archives.Add(1) == 1 && phase == "after_apply"
			}, func() { applied.enter("archive") })
			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			binding, token := workBoundaryIssue(t, f, p)
			evidence := internalRows(t, f, "kind='routed_message'")
			require.Len(t, evidence, 1)
			var pending delivery.OutboxItem
			if phase == "before_rpc" {
				var message struct{ ID string }
				routed := corefixture.WorkEvents(t, p, "routed_message")
				require.Len(t, routed, 1)
				require.NotEmpty(t, routed[0].Refs)
				require.NoError(t, json.Unmarshal(routed[0].Refs[0], &message))
				pending = corefixture.RoleWork[delivery.OutboxItem](t, p, token, "reply_trigger_message", delivery.ReplyRequest{
					OperationID: "archive-restart-reply", MessageID: message.ID, Content: corefixture.MarkdownReply("Finished"),
				})
			}
			decision := corefixture.CompleteIssue("archive-restart", 1, "")
			decision["refs"] = []map[string]string{{"kind": "internal_event", "id": evidence[0].ID}}
			done := corefixture.RoleWork[issuepkg.Issue](t, p, token, "complete_issue", decision)
			if phase == "after_apply" {
				require.Equal(t, "archive", applied.next(t))
			} else {
				require.Eventually(t, func() bool {
					current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+binding.ID)
					return current.Archive != nil && current.Archive.LastError == "awaiting_settlement"
				}, 5*time.Second, 25*time.Millisecond)
			}
			p.Stop(t, true)
			applied.open()
			found, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
			require.NoError(t, err)
			require.Equal(t, phase == "after_apply", found.Spec.Archived)
			p = f.Start()
			if phase == "before_rpc" {
				require.Zero(t, archives.Load())
				require.Equal(t, "sent", corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(pending, "sent", "")).Status)
			}
			waitIssueArchive(t, boundary, p, binding)
			require.EqualValues(t, 1, archives.Load(), "archive already applied by MASS must not be repeated")
			require.Equal(t, done, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+binding.OwnerID))
		})
	}
}

func TestRetiredArchiveRejectsSessionIDReusedByCurrentBinding(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	_, token := workBoundaryIssue(t, f, p)
	_, current := reconciliationTicket(t, f, p, token, "retired-id-reuse")
	p.Stop(t, true)

	old := current
	old.ID, old.Generation, old.SessionUID = "retired-id-reuse", 0, "old-uid"
	old.State, old.RetiredAt, old.RetiredReason = "revoked", current.CreatedAt, "replaced"
	old.Close = &sessionpkg.BindingClose{ResourceVersion: "old-resource-version"}
	raw, err := json.Marshal(old)
	require.NoError(t, err)
	db := issueRecoveryDB(t, f)
	_, err = db.ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 SELECT ?,role,owner_id,0,created_at,hex(randomblob(32)),'revoked',? FROM session_bindings WHERE id=?`,
		old.ID, raw, current.ID)
	require.NoError(t, err)

	p = f.Start()
	require.Eventually(t, func() bool {
		binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
		return binding.Archive == nil && binding.LastError == "archive_obsolete"
	}, 5*time.Second, 25*time.Millisecond)
	found, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: current.Namespace, Name: current.Name})
	require.NoError(t, err)
	require.Equal(t, current.Namespace+"/"+current.Name, found.Metadata.Namespace+"/"+found.Metadata.Name)
	require.False(t, found.Spec.Archived)
}
