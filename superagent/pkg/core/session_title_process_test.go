package core_test

import (
	"context"
	"net/http"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type titleWrite struct {
	sessionID string
	title     string
}

type titleFixture struct {
	*corefixture.Fixture
	*corefixture.RouteBoundary
	process       *corefixture.Process
	issue         core.SessionBinding
	issueToken    string
	operatorToken string
	writes        chan titleWrite
	patches       atomic.Int64
}

func newTitleFixture(t *testing.T, setTitle func(context.Context, string) error) *titleFixture {
	t.Helper()
	f := &titleFixture{Fixture: corefixture.New(t), writes: make(chan titleWrite, 32), operatorToken: strings.Repeat("O", 48)}
	f.SeedToken("admin.token", f.operatorToken)
	f.RouteBoundary = corefixture.NewRouteTitleBoundary(t, func(ctx context.Context, id, title string) error {
		f.writes <- titleWrite{id, title}
		if setTitle != nil {
			return setTitle(ctx, title)
		}
		return nil
	})
	endpoint := corefixture.ProxyRPC(t, f.URL, func(method string, _ func()) bool {
		if method == "session.patchAnnotations" {
			f.patches.Add(1)
		}
		return false
	}, func() {})
	f.ConfigureExecution(endpoint)
	f.process = f.Start()
	router := corefixture.WaitBinding(t, f.process, "router", "", "ready")
	msg := corefixture.SubmitTriggerInput(t, f.process, f.Fixture, corefixture.TriggerInput("title"))
	route := corefixture.NewRoute("title", []string{msg.MessageID}, f.Dir)
	route.Targets[0].Create.Title = "原 Issue 标题"
	decision := corefixture.Decide(t, f.process, corefixture.RoleToken(t, f.Fixture, router), route)
	f.issue = corefixture.WaitBinding(t, f.process, "issue", decision.Targets[0].IssueID, "ready")
	f.issueToken = corefixture.RoleToken(t, f.Fixture, f.issue)
	corefixture.WaitDelivered(t, f.process, msg.MessageID, "issue", f.issue.OwnerID)
	f.expectWrite(t, f.issue, "原 Issue 标题")
	return f
}

func (f *titleFixture) session(t *testing.T, binding core.SessionBinding) resource.Session {
	t.Helper()
	session, err := f.Svc.GetSession(resource.SessionRef{SessionID: binding.SessionID})
	require.NoError(t, err)
	return session
}

func (f *titleFixture) expectWrite(t *testing.T, binding core.SessionBinding, title string) {
	t.Helper()
	f.expectNativeWrite(t, binding, title)
	require.Eventually(t, func() bool {
		return f.session(t, binding).Metadata.Annotations[resource.SessionTitleAnnotation] == title
	}, 3*time.Second, 10*time.Millisecond)
}

func (f *titleFixture) expectNativeWrite(t *testing.T, binding core.SessionBinding, title string) {
	t.Helper()
	select {
	case actual := <-f.writes:
		require.Equal(t, title, actual.title)
		require.Equal(t, binding.SessionID, actual.sessionID)
	case <-time.After(7 * time.Second):
		t.Fatalf("no title write for %s", binding.ID)
	}
}

func (f *titleFixture) expectQuiet(t *testing.T) {
	t.Helper()
	require.Never(t, func() bool { return len(f.writes) != 0 || f.patches.Load() != 0 }, 200*time.Millisecond, 10*time.Millisecond)
}

func (f *titleFixture) createTicket(t *testing.T, title string, start bool) core.WorkReceipt {
	t.Helper()
	input := corefixture.TicketInput(f.Dir, "create-"+title)
	input.Title, input.Start = title, start
	return corefixture.RoleWork[core.WorkReceipt](t, f.process, f.issueToken, "create_ticket", input)
}

func (f *titleFixture) editTicket(t *testing.T, token string, ticket core.Ticket, title string) core.Ticket {
	t.Helper()
	args := map[string]any{"operationId": "edit-" + title, "expectedRevision": ticket.Revision, "title": title}
	if token == f.issueToken {
		args["ticketId"] = ticket.ID
	}
	return corefixture.RoleWork[core.WorkReceipt](t, f.process, token, "update_ticket", args).Ticket
}

func (f *titleFixture) editIssue(t *testing.T, revision int, title string) core.Issue {
	t.Helper()
	return corefixture.RoleWork[core.Issue](t, f.process, f.issueToken, "update_issue", map[string]any{
		"operationId": "edit-" + title, "expectedRevision": revision, "title": title,
	})
}

func TestIssueTitleAndTicketTitleStayIndependent(t *testing.T) {
	f := newTitleFixture(t, nil)
	initial := f.session(t, f.issue)
	active := f.createTicket(t, "原 Ticket 标题", true)
	ticket := corefixture.WaitBinding(t, f.process, "ticket", active.SessionBinding.ID, "ready")
	f.expectWrite(t, ticket, active.Ticket.Title)
	pending := f.createTicket(t, "unstarted", false).Ticket
	pending = f.editTicket(t, f.issueToken, pending, "最新待启动标题")
	require.Empty(t, pending.CurrentSessionBindingID)
	require.Len(t, corefixture.Bindings(t, f.process), 3)

	renamed := f.editIssue(t, 1, "新 Issue 标题")
	f.expectWrite(t, f.issue, renamed.Title)
	require.Equal(t, active.Ticket.Title, f.session(t, ticket).Metadata.Annotations[resource.SessionTitleAnnotation])
	require.Equal(t, renamed.Revision, f.editIssue(t, renamed.Revision, renamed.Title).Revision)
	f.expectQuiet(t)

	started := corefixture.RoleWork[core.WorkReceipt](t, f.process, f.issueToken, "start_ticket", core.StartTicketRequest{
		OperationID: "start", TicketID: pending.ID, ExpectedRevision: pending.Revision,
	})
	startedBinding := corefixture.WaitBinding(t, f.process, "ticket", started.SessionBinding.ID, "ready")
	f.expectWrite(t, startedBinding, pending.Title)

	f.process.Stop(t, true)
	f.process = f.Start()
	same := corefixture.WaitBinding(t, f.process, "issue", f.issue.OwnerID, "ready")
	require.Equal(t, f.issue.ID, same.ID)
	require.Equal(t, f.issue.SessionID, same.SessionID)
	require.Equal(t, f.issue.SessionUID, same.SessionUID)
	require.Empty(t, same.LastError)
	current := f.session(t, same)
	require.Equal(t, initial.Spec, current.Spec)
	require.Equal(t, initial.Metadata.Generation, current.Metadata.Generation)
	require.Equal(t, initial.Metadata.Name, current.Metadata.Name)
	require.Equal(t, renamed.Title, current.Metadata.Annotations[resource.SessionTitleAnnotation])
	f.expectQuiet(t)
}

func TestSessionTitleRollbackAndOfflineRecovery(t *testing.T) {
	f := newTitleFixture(t, nil)
	f.createTicket(t, "unfinished", false)
	status, body := corefixture.RequestMCPTool(t, f.process.Endpoint, "update_issue", f.issueToken, map[string]any{
		"operationId": "rollback", "expectedRevision": 1, "title": "must roll back",
		"transition": map[string]any{"action": "complete", "reason": "finish", "evidence": []string{"verified"}},
	})
	require.Equal(t, http.StatusConflict, status, string(body))
	require.Contains(t, string(body), "every Ticket must be terminal")
	issue := corefixture.ReadRecord[core.Issue](t, f.process, "issues/"+f.issue.OwnerID)
	require.Equal(t, "原 Issue 标题", issue.Title)
	require.Equal(t, 1, issue.Revision)
	f.expectQuiet(t)

	ref := resource.SessionRef{SessionID: f.issue.SessionID}
	for _, change := range []runtime.ConfigChange{
		{ID: agent.ConfigModel, Value: "live/model"},
		{ID: agent.ConfigEffort, Value: "live/effort"},
	} {
		updated, err := f.Svc.SetSessionConfig(t.Context(), ref, change)
		require.NoError(t, err)
		require.Equal(t, runtime.ConfigPersistenceCommitted, updated.Receipt.Persistence)
	}
	f.Driver.Mu.Lock()
	f.Driver.AllowResume = true
	f.Driver.Mu.Unlock()
	closed, err := f.Svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	require.EqualValues(t, "offline", closed.Status.State)
	offline := f.editIssue(t, issue.Revision, "offline edit")
	latest := f.editIssue(t, offline.Revision, "恢复后的最新标题")
	f.expectQuiet(t)
	observed := f.session(t, f.issue)
	require.EqualValues(t, "offline", observed.Status.State)
	require.Equal(t, issue.Title, observed.Metadata.Annotations[resource.SessionTitleAnnotation])

	f.process.Stop(t, true)
	f.process = f.Start()
	resumed := corefixture.WaitBinding(t, f.process, "issue", issue.ID, "ready")
	require.Equal(t, f.issue.ID, resumed.ID)
	require.Equal(t, f.issue.SessionUID, resumed.SessionUID)
	require.Equal(t, f.issue.SessionID, resumed.SessionID)
	require.Equal(t, f.issue.ExecutionProfile, resumed.ExecutionProfile)
	require.Equal(t, "live/model", f.session(t, resumed).Spec.Config.Model)
	require.Equal(t, "live/effort", f.session(t, resumed).Spec.Config.Effort)
	f.expectWrite(t, resumed, latest.Title)
	router := corefixture.WaitBinding(t, f.process, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, f.process, f.Fixture, corefixture.TriggerInput("after live configuration"))
	route := corefixture.NewRoute("route-after-config", []string{message.MessageID}, f.Dir)
	route.Targets = []core.RouteTarget{{IssueID: resumed.OwnerID, MessageIDs: route.MessageIDs}}
	corefixture.Decide(t, f.process, corefixture.RoleToken(t, f.Fixture, router), route)
	corefixture.WaitDelivered(t, f.process, message.MessageID, "issue", resumed.OwnerID)
	f.expectQuiet(t)
}

func TestTicketTitleLatestWinsAndRetirement(t *testing.T) {
	release := make(chan struct{}, 2)
	f := newTitleFixture(t, func(ctx context.Context, title string) error {
		switch title {
		case "first rename", "retiring rename":
			select {
			case <-release:
				if title == "first rename" {
					return &runtime.OperationError{Code: "outcome_unknown", Reason: "fixture"}
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		case "unsupported rename":
			return runtime.Unsupported()
		case "unknown rename":
			return &runtime.OperationError{Code: "outcome_unknown", Reason: "fixture"}
		}
		return nil
	})
	work := f.createTicket(t, "ticket", true)
	ticket := corefixture.WaitBinding(t, f.process, "ticket", work.SessionBinding.ID, "ready")
	f.expectWrite(t, ticket, work.Ticket.Title)
	updated, err := f.Svc.SetSessionConfig(t.Context(), resource.SessionRef{SessionID: ticket.SessionID}, runtime.ConfigChange{ID: agent.ConfigModel, Value: "live/ticket-model"})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceCommitted, updated.Receipt.Persistence)
	token := corefixture.RoleToken(t, f.Fixture, ticket)
	current := f.editTicket(t, token, work.Ticket, "first rename")
	f.expectNativeWrite(t, ticket, current.Title)
	require.Equal(t, work.Ticket.Title, f.session(t, ticket).Metadata.Annotations[resource.SessionTitleAnnotation])
	current = f.editTicket(t, f.issueToken, current, "intermediate rename")
	current = f.editTicket(t, token, current, "latest rename")
	f.expectQuiet(t)
	release <- struct{}{}
	f.expectWrite(t, ticket, current.Title)
	saved := current.Title

	for _, title := range []string{"unsupported rename", "unknown rename"} {
		current = f.editTicket(t, f.issueToken, current, title)
		f.expectNativeWrite(t, ticket, title)
		require.Equal(t, title, corefixture.ReadRecord[core.Ticket](t, f.process, "tickets/"+current.ID).Title)
		f.expectQuiet(t)
		require.Equal(t, saved, f.session(t, ticket).Metadata.Annotations[resource.SessionTitleAnnotation])
	}

	current = f.editTicket(t, token, current, "retiring rename")
	f.expectNativeWrite(t, ticket, current.Title)
	current = f.editTicket(t, token, current, "queued before retirement")
	retired := corefixture.RoleWork[core.WorkReceipt](t, f.process, f.issueToken, "update_ticket", map[string]any{
		"operationId": "cancel", "expectedRevision": current.Revision, "ticketId": current.ID,
		"transition": map[string]string{"action": "cancel", "reason": "replace work"},
	})
	require.Empty(t, retired.Ticket.CurrentSessionBindingID)
	require.Equal(t, "revoked", retired.SessionBinding.State)
	release <- struct{}{}
	f.expectQuiet(t)
	require.Equal(t, "retiring rename", f.session(t, ticket).Metadata.Annotations[resource.SessionTitleAnnotation])

	if goruntime.GOOS != "darwin" && goruntime.GOOS != "linux" {
		return
	}
	f.Driver.Mu.Lock()
	f.Driver.AllowResume = true
	source := f.Driver.Sources[ticket.SessionID]
	f.Driver.Mu.Unlock()
	corefixture.WaitObservedStop(t, f.process, "session-bindings", ticket.ID)
	state := events.Idle
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: ticket.Namespace,
		SessionName: ticket.Name, SessionID: ticket.SessionID, Time: time.Now(),
	}, events.StateUpdate{State: &state}, source)
	require.NoError(t, err)
	require.NoError(t, f.Driver.Pipe.Send(t.Context(), event))
	require.Eventually(t, func() bool { return f.session(t, ticket).Status.State == events.Idle }, 3*time.Second, 20*time.Millisecond)
	status, body := corefixture.Request(t, http.MethodPost, f.process.Endpoint,
		"/apis/core/v1/session-bindings/"+ticket.ID+"/recoveries", f.operatorToken, map[string]any{
			"operationId": "settle", "mode": "settle", "reconciliation": "Verified old Session ownership",
			"acceptPossibleDuplicate": true,
		})
	require.Equal(t, http.StatusOK, status, string(body))
	reopened := corefixture.RoleWork[core.WorkReceipt](t, f.process, f.issueToken, "update_ticket", map[string]any{
		"operationId": "reopen", "expectedRevision": retired.Ticket.Revision, "ticketId": current.ID,
		"title": "replacement title", "transition": map[string]string{"action": "reopen", "reason": "new work"},
	})
	started := corefixture.RoleWork[core.WorkReceipt](t, f.process, f.issueToken, "start_ticket", core.StartTicketRequest{
		OperationID: "start-replacement", TicketID: current.ID, ExpectedRevision: reopened.Ticket.Revision,
	})
	replacement := corefixture.WaitBinding(t, f.process, "ticket", started.SessionBinding.ID, "ready")
	require.NotEqual(t, ticket.ID, replacement.ID)
	require.Equal(t, ticket.SessionID, replacement.SessionID)
	require.Equal(t, ticket.SessionUID, replacement.SessionUID)
	require.Equal(t, ticket.ExecutionProfile, replacement.ExecutionProfile)
	require.Equal(t, "live/ticket-model", f.session(t, replacement).Spec.Config.Model)
	f.expectWrite(t, replacement, reopened.Ticket.Title)
	f.expectQuiet(t)
}
