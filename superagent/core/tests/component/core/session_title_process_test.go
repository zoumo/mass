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
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type titleWrite struct {
	sessionID string
	title     string
}

type titleFixture struct {
	*corefixture.Fixture
	*corefixture.RouteBoundary
	process       *corefixture.Process
	issue         sessionpkg.SessionBinding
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
	f.expectWrite(t, router, "[R]")
	msg := corefixture.SubmitTriggerInput(t, f.process, f.Fixture, corefixture.TriggerInput("title"))
	route := corefixture.NewRoute("title", f.Dir, msg)
	route.Targets[0].Create.Title = "原 Issue 标题"
	decision := corefixture.Decide(t, f.process, corefixture.RoleToken(t, f.Fixture, router), route)
	f.issue = corefixture.WaitBinding(t, f.process, "issue", decision.Targets[0].IssueID, "ready")
	f.issueToken = corefixture.RoleToken(t, f.Fixture, f.issue)
	corefixture.WaitDelivered(t, f.process, msg.MessageID, "issue", f.issue.OwnerID)
	f.expectWrite(t, f.issue, "[I "+decision.Targets[0].IssueID+"] 原 Issue 标题")
	return f
}

func (f *titleFixture) session(t *testing.T, binding sessionpkg.SessionBinding) resource.Session {
	t.Helper()
	session, err := f.Svc.GetSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
	require.NoError(t, err)
	require.Equal(t, binding.Namespace+"/"+binding.Name, sessionpkg.StableSessionKey(session))
	require.Equal(t, binding.SessionID, session.Status.NativeID)
	return session
}

func (f *titleFixture) expectWrite(t *testing.T, binding sessionpkg.SessionBinding, title string) {
	t.Helper()
	f.expectNativeWrite(t, binding, title)
	require.Eventually(t, func() bool {
		return f.session(t, binding).Metadata.Annotations[resource.SessionTitleAnnotation] == title
	}, 3*time.Second, 10*time.Millisecond)
}

func (f *titleFixture) expectNativeWrite(t *testing.T, binding sessionpkg.SessionBinding, title string) {
	t.Helper()
	select {
	case actual := <-f.writes:
		require.Equal(t, title, actual.title)
		session := f.session(t, binding)
		require.NotEmpty(t, session.Status.NativeID)
		require.NotEqual(t, session.Status.SessionID, session.Status.NativeID)
		require.Equal(t, session.Status.NativeID, actual.sessionID)
	case <-time.After(7 * time.Second):
		t.Fatalf("no title write for %s", binding.ID)
	}
}

func (f *titleFixture) expectQuiet(t *testing.T) {
	t.Helper()
	require.Never(t, func() bool { return len(f.writes) != 0 || f.patches.Load() != 0 }, 200*time.Millisecond, 10*time.Millisecond)
}

func (f *titleFixture) createTicket(t *testing.T, title string, start bool) ticketpkg.WorkReceipt {
	t.Helper()
	input := corefixture.TicketInput(f.Dir, "create-"+title)
	input.Title = title
	if start {
		input.Content = corefixture.WorkContent("Start")
	}
	return corefixture.RoleWork[ticketpkg.WorkReceipt](t, f.process, f.issueToken, "create_ticket", input)
}

func (f *titleFixture) editIssue(t *testing.T, revision int, title string) issuepkg.Issue {
	t.Helper()
	return corefixture.RoleWork[issuepkg.Issue](t, f.process, f.issueToken, "retitle_issue", map[string]any{
		"operationId": "edit-" + title, "expectedRevision": revision, "title": title,
	})
}

func TestIssueTitleAndTicketTitleStayIndependent(t *testing.T) {
	f := newTitleFixture(t, nil)
	initial := f.session(t, f.issue)
	active := f.createTicket(t, "原 Ticket 标题", true)
	require.Equal(t, "原 Ticket 标题", active.Ticket.Title)
	ticket := corefixture.WaitBinding(t, f.process, "ticket", active.SessionBinding.ID, "ready")
	f.expectWrite(t, ticket, "[T "+active.Ticket.ID+"] "+active.Ticket.Title)
	pending := f.createTicket(t, "unstarted", false).Ticket
	require.NotEmpty(t, pending.CurrentSessionBindingID)
	require.Len(t, corefixture.Bindings(t, f.process), 4)

	renamed := f.editIssue(t, 1, "新 Issue 标题")
	f.expectWrite(t, f.issue, "[I "+renamed.ID+"] "+renamed.Title)
	require.Equal(t, "[T "+active.Ticket.ID+"] "+active.Ticket.Title, f.session(t, ticket).Metadata.Annotations[resource.SessionTitleAnnotation])
	require.Equal(t, renamed.Revision, f.editIssue(t, 1, renamed.Title).Revision)
	f.expectQuiet(t)

	started := corefixture.RoleWork[ticketpkg.WorkReceipt](t, f.process, f.issueToken, "send_to_ticket", ticketpkg.TicketRequest{
		Content:     corefixture.WorkContent("Start"),
		OperationID: "start", TicketID: pending.ID, ExpectedRevision: pending.Revision,
	})
	startedBinding := corefixture.WaitBinding(t, f.process, "ticket", started.SessionBinding.ID, "ready")
	f.expectWrite(t, startedBinding, "[T "+pending.ID+"] "+pending.Title)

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
	require.Equal(t, "[I "+renamed.ID+"] "+renamed.Title, current.Metadata.Annotations[resource.SessionTitleAnnotation])
	f.expectQuiet(t)
}

func TestSessionTitleRollbackAndOfflineRecovery(t *testing.T) {
	f := newTitleFixture(t, nil)
	f.createTicket(t, "unfinished", false)
	status, body := corefixture.RequestMCPTool(t, f.process.Endpoint, "retitle_issue", f.issueToken, map[string]any{
		"operationId": "rollback", "expectedRevision": 1, "title": "must roll back",
		"transition": map[string]any{"action": "complete", "reason": "finish", "evidence": []string{"verified"}},
	})
	require.Equal(t, http.StatusBadRequest, status, string(body))
	require.Contains(t, string(body), "invalid_argument")
	issue := corefixture.ReadRecord[issuepkg.Issue](t, f.process, "issues/"+f.issue.OwnerID)
	require.Equal(t, "原 Issue 标题", issue.Title)
	require.Equal(t, 1, issue.Revision)
	f.expectQuiet(t)

	ref := resource.SessionRef{Namespace: f.issue.Namespace, Name: f.issue.Name}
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
	require.Equal(t, "[I "+issue.ID+"] "+issue.Title, observed.Metadata.Annotations[resource.SessionTitleAnnotation])

	f.process.Stop(t, true)
	f.process = f.Start()
	resumed := corefixture.WaitBinding(t, f.process, "issue", issue.ID, "ready")
	require.Equal(t, f.issue.ID, resumed.ID)
	require.Equal(t, f.issue.SessionUID, resumed.SessionUID)
	require.Equal(t, f.issue.SessionID, resumed.SessionID)
	require.Equal(t, f.issue.RuntimeRef, resumed.RuntimeRef)
	require.Equal(t, f.issue.Config, resumed.Config)
	require.Equal(t, "live/model", f.session(t, resumed).Spec.Config.Model)
	require.Equal(t, "live/effort", f.session(t, resumed).Spec.Config.Effort)
	f.expectWrite(t, resumed, "[I "+latest.ID+"] "+latest.Title)
	message := corefixture.SubmitTriggerInput(t, f.process, f.Fixture, corefixture.TriggerInput("after live configuration"))
	require.Equal(t, "issue", corefixture.WaitRouteStatus(t, f.process, message.EventID, "sent").Recipient.Kind)
	corefixture.WaitDelivered(t, f.process, message.MessageID, "issue", resumed.OwnerID)
	f.expectQuiet(t)
}

func TestTicketTitleAcrossRetirement(t *testing.T) {
	f := newTitleFixture(t, nil)
	work := f.createTicket(t, "ticket", true)
	ticket := corefixture.WaitBinding(t, f.process, "ticket", work.SessionBinding.ID, "ready")
	f.expectWrite(t, ticket, "[T "+work.Ticket.ID+"] "+work.Ticket.Title)
	const liveModel = "live/ticket-model"
	updated, err := f.Svc.SetSessionConfig(t.Context(), resource.SessionRef{Namespace: ticket.Namespace, Name: ticket.Name}, runtime.ConfigChange{ID: agent.ConfigModel, Value: liveModel})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceCommitted, updated.Receipt.Persistence)
	current := work.Ticket
	retired := corefixture.RoleWork[ticketpkg.WorkReceipt](t, f.process, f.issueToken, "cancel_ticket", corefixture.TicketLifecycle("cancel", current))
	require.Equal(t, ticket.ID, retired.Ticket.CurrentSessionBindingID)
	require.Equal(t, "dormant", retired.SessionBinding.State)

	if goruntime.GOOS != "darwin" && goruntime.GOOS != "linux" {
		return
	}
	nativeID := f.session(t, ticket).Status.NativeID
	f.Driver.Mu.Lock()
	f.Driver.AllowResume = true
	source := f.Driver.Sources[nativeID]
	f.Driver.Mu.Unlock()
	corefixture.WaitObservedStop(t, f.process, "session-bindings", ticket.ID)
	state := events.Idle
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: ticket.Namespace,
		SessionName: ticket.Name, SessionID: nativeID, Time: time.Now(),
	}, events.StateUpdate{State: state}, source)
	require.NoError(t, err)
	require.NoError(t, f.Driver.Pipe.Send(t.Context(), event))
	require.Eventually(t, func() bool { return f.session(t, ticket).Status.State == events.Idle }, 3*time.Second, 20*time.Millisecond)
	status, body := corefixture.Request(t, http.MethodPost, f.process.Endpoint,
		"/apis/core/v1/session-bindings/"+ticket.ID+"/recoveries", f.operatorToken, map[string]any{
			"operationId": "settle", "mode": "settle", "reconciliation": "Verified old Session ownership",
			"acceptPossibleDuplicate": true,
		})
	require.Equal(t, http.StatusOK, status, string(body))
	reopened := corefixture.RoleWork[ticketpkg.WorkReceipt](t, f.process, f.issueToken, "reopen_ticket", ticketpkg.TicketRequest{OperationID: "reopen", TicketID: current.ID, ExpectedRevision: retired.Ticket.Revision})
	started := corefixture.RoleWork[ticketpkg.WorkReceipt](t, f.process, f.issueToken, "send_to_ticket", ticketpkg.TicketRequest{
		Content:     corefixture.WorkContent("Start"),
		OperationID: "start-replacement", TicketID: current.ID, ExpectedRevision: reopened.Ticket.Revision,
	})
	replacement := corefixture.WaitBinding(t, f.process, "ticket", started.SessionBinding.ID, "ready")
	require.Equal(t, ticket.ID, replacement.ID)
	require.Equal(t, ticket.SessionID, replacement.SessionID)
	require.Equal(t, ticket.SessionUID, replacement.SessionUID)
	require.Equal(t, ticket.RuntimeRef, replacement.RuntimeRef)
	expectedConfig := ticket.Config
	expectedConfig.Model = liveModel
	require.Equal(t, expectedConfig, replacement.Config)
	resumed := f.session(t, replacement)
	require.Equal(t, liveModel, resumed.Spec.Config.Model)
	require.Equal(t, "[T "+reopened.Ticket.ID+"] "+reopened.Ticket.Title, resumed.Metadata.Annotations[resource.SessionTitleAnnotation])
	f.expectQuiet(t)
}
