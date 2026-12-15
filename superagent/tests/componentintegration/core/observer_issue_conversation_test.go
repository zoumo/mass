package core_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type conversationRow struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	Kind             string `json:"kind"`
	IssueID          string `json:"issueId"`
	ThreadID         string `json:"threadId"`
	MessageID        string `json:"messageId"`
	EventID          string `json:"eventId"`
	Actor            string `json:"actor"`
	Recipient        string `json:"recipient"`
	LastMessageAt    string `json:"lastMessageAt"`
	DispatchKind     string `json:"dispatchKind"`
	SessionBindingID string `json:"sessionBindingId"`
	TicketID         string `json:"ticketId"`
	At               string `json:"at"`
	ReportID         string `json:"reportId"`
	ReportKind       string `json:"reportKind"`
	Summary          string `json:"summary"`
}

func issueConversationPath(query url.Values) string {
	path := "/apis/core/v1/issues"
	if id := query.Get("issueId"); id != "" {
		path += "/" + url.PathEscape(id) + "/activity"
		query.Del("issueId")
	}
	query.Set("view", "conversation")
	return path + "?" + query.Encode()
}

func conversationPage(t *testing.T, p *corefixture.Process, query url.Values) ([]conversationRow, string) {
	t.Helper()
	status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, issueConversationPath(query), "", nil)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var result core.Page
	require.NoError(t, json.Unmarshal(body, &result))
	rows := make([]conversationRow, 0, len(result.Items))
	for _, raw := range result.Items {
		var row conversationRow
		require.NoError(t, json.Unmarshal(raw, &row))
		rows = append(rows, row)
	}
	return rows, result.NextCursor
}

func TestObserverIssueConversationIngress(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)

	shared := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("shared", "shared:thread/%项目"))
	route := corefixture.NewRoute("first", []string{shared.MessageID}, f.Dir)
	route.Targets = append(route.Targets, core.RouteTarget{
		Create: &core.NewIssue{Title: "Issue second", Workspace: f.Dir}, MessageIDs: []string{shared.MessageID},
	})
	decision := corefixture.Decide(t, p, token, route)
	issueA, issueB := decision.Targets[0].IssueID, decision.Targets[1].IssueID

	unique := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("unique", "unique"))
	routeUnique := corefixture.NewRoute("unique", []string{unique.MessageID}, f.Dir)
	routeUnique.Targets[0].Create, routeUnique.Targets[0].IssueID = nil, issueB
	corefixture.Decide(t, p, token, routeUnique)

	first, cursor := conversationPage(t, p, url.Values{"limit": {"1"}})
	require.Len(t, first, 1)
	require.Equal(t, issueB, first[0].ID)
	require.NotEmpty(t, first[0].LastMessageAt)
	require.NotEmpty(t, cursor)
	rows, _ := conversationPage(t, p, url.Values{"limit": {"1"}, "search": {"FIRST"}})
	require.Equal(t, []string{issueA}, []string{rows[0].ID})

	// Promote the earlier Issue after the first page. Its older position
	// remains available across continuation, and a fresh reader sees the move.
	promote := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput("promote", "another"))
	routePromote := corefixture.NewRoute("promote", []string{promote.MessageID}, f.Dir)
	routePromote.Targets[0].Create, routePromote.Targets[0].IssueID = nil, issueA
	corefixture.Decide(t, p, token, routePromote)
	older, end := conversationPage(t, p, url.Values{"limit": {"1"}, "cursor": {cursor}})
	require.Empty(t, end)
	require.Len(t, older, 1)
	require.Equal(t, issueA, older[0].ID)
	latest, _ := conversationPage(t, p, url.Values{"limit": {"1"}})
	require.Equal(t, issueA, latest[0].ID)

	msg := corefixture.ConversationInput("direct", "unique")
	direct := corefixture.SubmitTriggerInput(t, p, f, msg)
	require.Equal(t, direct.EventID, corefixture.SubmitTriggerInput(t, p, f, msg).EventID)
	both, next := conversationPage(t, p, url.Values{"issueId": {issueB}, "limit": {"1"}})
	require.Len(t, both, 1)
	require.NotEmpty(t, next)
	require.Equal(t, "thread_direct/"+direct.EventID, both[0].ID)
	require.Equal(t, "thread_direct", both[0].Kind)
	require.Equal(t, issueB, both[0].IssueID)
	require.Equal(t, direct.ThreadID, both[0].ThreadID)
	require.Equal(t, direct.MessageID, both[0].MessageID)
	require.Equal(t, direct.EventID, both[0].EventID)
	require.Equal(t, "core", both[0].Actor)
	require.Equal(t, "issue", both[0].Recipient)
	routed, _ := conversationPage(t, p, url.Values{"issueId": {issueB}, "filter": {"router_routed"}})
	require.Len(t, routed, 2)
	require.Equal(t, shared.ThreadID, routed[1].ThreadID)
	require.Equal(t, shared.MessageID, routed[1].MessageID)
	require.Equal(t, decision.Targets[1].EventIDs[shared.MessageID], routed[1].EventID)
	require.Equal(t, "router", routed[1].Actor)
	directRows, _ := conversationPage(t, p, url.Values{"issueId": {issueB}, "filter": {"thread_direct"}})
	require.Equal(t, both, directRows)

	for _, check := range []struct {
		method string
		query  url.Values
		status int
	}{
		{"GET", url.Values{"issueId": {issueB}, "filter": {"router_routed"}, "cursor": {next}}, 400},
		{"GET", url.Values{"issueId": {issueA}, "cursor": {next}}, 400},
		{"GET", url.Values{"search": {"second"}, "cursor": {cursor}}, 400},
		{"GET", url.Values{"issueId": {issueA}, "eventId": {both[0].ID}}, 404},
		{"GET", url.Values{"issueId": {issueB}, "eventId": {both[0].ID}}, 200},
		{"HEAD", url.Values{}, 200},
		{"POST", url.Values{}, 405},
	} {
		status, body := corefixture.Request(t, check.method, p.Endpoint, issueConversationPath(check.query), "", nil)
		require.Equal(t, check.status, status, string(body))
	}
}

func TestObserverIssueConversationTicketDispatch(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	routerToken := corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	createIssue := func(label string) (core.SessionBinding, core.Receipt) {
		t.Helper()
		message := corefixture.SubmitTriggerInput(t, p, f, corefixture.ConversationInput(label, label))
		route := corefixture.Decide(t, p, routerToken, corefixture.NewRoute(label, []string{message.MessageID}, f.Dir))
		return corefixture.WaitBinding(t, p, "issue", route.Targets[0].IssueID, "ready"), message
	}
	issue, ingress := createIssue("dispatch")
	other, _ := createIssue("other")
	token := corefixture.RoleToken(t, f, issue)
	ticket := corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", corefixture.TicketInput(f.Dir, "dispatch")).Ticket

	rows, _ := conversationPage(t, p, url.Values{"issueId": {issue.OwnerID}, "filter": {"ticket_session_dispatch"}})
	require.Empty(t, rows)
	rows, _ = conversationPage(t, p, url.Values{"issueId": {issue.OwnerID}, "filter": {"ticket_created"}})
	require.Len(t, rows, 1)
	require.Equal(t, "ticket_created/"+ticket.ID, rows[0].ID)
	issues, _ := conversationPage(t, p, url.Values{})
	require.Equal(t, other.OwnerID, issues[0].ID, "creating a Ticket alone does not promote its Issue")

	started := corefixture.RoleWork[core.WorkReceipt](t, p, token, "start_ticket", corefixture.StartRequest("start", ticket))
	corefixture.WaitBinding(t, p, "ticket", started.SessionBinding.ID, "ready")
	before, cursor := conversationPage(t, p, url.Values{"issueId": {issue.OwnerID}, "limit": {"1"}})
	require.Len(t, before, 1)
	require.NotEmpty(t, cursor)
	require.Equal(t, "ticket_session_dispatch/"+started.SessionBinding.StartEventID, before[0].ID)
	issues, _ = conversationPage(t, p, url.Values{})
	require.Equal(t, issue.OwnerID, issues[0].ID, "Ticket Session startup is a conversation message")

	supplemented := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "supplement", TicketID: ticket.ID, ExpectedRevision: started.Ticket.Revision, Mode: "context_supplement",
		Content:   &core.StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"Context for Ticket Session"}`)},
		Materials: []core.Material{{Label: "Ingress", MessageID: ingress.MessageID}},
	})
	continued := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "continue", TicketID: ticket.ID, ExpectedRevision: supplemented.Ticket.Revision, Mode: "continue",
		Content: &core.StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"Continue the current work"}`)},
	})
	updated := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_update_requirements", core.UpdateRequirementsRequest{
		OperationID: "goal", TicketID: ticket.ID, ExpectedRevision: continued.Ticket.Revision, Goal: "Updated goal", NotifyTicketSession: true,
	})
	remainder, end := conversationPage(t, p, url.Values{"issueId": {issue.OwnerID}, "cursor": {cursor}})
	require.Empty(t, end)
	require.Len(t, remainder, 2)
	require.Equal(t, "ticket_created/"+ticket.ID, remainder[0].ID)
	require.Equal(t, ingress.MessageID, remainder[1].MessageID)

	result := corefixture.Page(t, p, "issues/"+issue.OwnerID+"/activity?view=conversation&filter=ticket_session_dispatch")
	want := []struct {
		kind, id, sessionBindingID string
	}{
		{"goal_notification", updated.NotificationEventID, started.SessionBinding.ID},
		{"ticket_session_update", continued.NotificationEventID, started.SessionBinding.ID},
		{"context_supplement", supplemented.NotificationEventID, started.SessionBinding.ID},
		{"ticket_session_started", started.SessionBinding.StartEventID, started.SessionBinding.ID},
	}
	require.Len(t, result.Items, len(want))
	var latestDispatchAt string
	for i, raw := range result.Items {
		var dispatch struct {
			ID               string `json:"id"`
			DispatchKind     string `json:"dispatchKind"`
			SessionBindingID string `json:"sessionBindingId"`
			TicketID         string `json:"ticketId"`
			At               string `json:"at"`
			Status           string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(raw, &dispatch))
		require.Equal(t, "ticket_session_dispatch/"+want[i].id, dispatch.ID)
		require.Equal(t, want[i].kind, dispatch.DispatchKind)
		if dispatch.Status == "dispatching" || dispatch.Status == "sent" {
			require.Equal(t, want[i].sessionBindingID, dispatch.SessionBindingID)
		}
		require.Equal(t, ticket.ID, dispatch.TicketID)
		require.NotEmpty(t, dispatch.Status)
		if i == 0 {
			latestDispatchAt = dispatch.At
		}
	}
	issues, _ = conversationPage(t, p, url.Values{})
	require.Equal(t, latestDispatchAt, issues[0].LastMessageAt)
	rows, _ = conversationPage(t, p, url.Values{"issueId": {other.OwnerID}})
	require.Len(t, rows, 1)
	require.True(t, strings.HasPrefix(rows[0].ID, "router_routed/"))
}

func TestObserverIssueConversationReport(t *testing.T) {
	f := corefixture.SeedIssueConversation(t, 0)
	p := f.Process
	issues, sidebarCursor := conversationPage(t, p, url.Values{"limit": {"1"}})
	require.Len(t, issues, 1)
	require.Equal(t, f.OtherIssueID, issues[0].ID)
	require.NotEmpty(t, sidebarCursor)
	first, timelineCursor := conversationPage(t, p, url.Values{"issueId": {f.IssueID}, "limit": {"1"}})
	require.Len(t, first, 1)
	require.Equal(t, "thread_direct/"+f.Direct.EventID, first[0].ID)
	require.Equal(t, f.Direct.ThreadID, first[0].ThreadID)
	require.NotEmpty(t, timelineCursor)

	report := corefixture.RoleWork[core.Report](t, p, f.TicketToken, "submit_report", f.Report)
	require.Equal(t, report, corefixture.RoleWork[core.Report](t, p, f.TicketToken, "submit_report", f.Report))
	notification := corefixture.ReadRecord[corefixture.WorkEventRecord](t, p, "internal-events/"+report.EventID)
	require.Equal(t, "report_submitted", notification.Kind)
	require.Equal(t, report, corefixture.ReadRecord[core.Report](t, p, "tickets/"+report.TicketID+"/reports/"+report.ID))

	older, next := conversationPage(t, p, url.Values{"limit": {"1"}, "cursor": {sidebarCursor}})
	require.Empty(t, next)
	require.Len(t, older, 1)
	require.Equal(t, f.IssueID, older[0].ID)
	require.Equal(t, first[0].At, older[0].LastMessageAt, "the Report cannot change sidebar continuation")
	issues, _ = conversationPage(t, p, url.Values{})
	require.Len(t, issues, 2)
	require.Equal(t, f.IssueID, issues[0].ID)
	require.Equal(t, report.CreatedAt, issues[0].LastMessageAt)

	remainder, _ := conversationPage(t, p, url.Values{"issueId": {f.IssueID}, "cursor": {timelineCursor}})
	require.Len(t, remainder, 3)
	require.Equal(t, "ticket_session_dispatch/"+f.Binding.StartEventID, remainder[0].ID)
	require.Equal(t, "ticket_created/"+f.Ticket.ID, remainder[1].ID)
	require.Equal(t, "router_routed/"+f.RoutedEventID, remainder[2].ID)

	all, _ := conversationPage(t, p, url.Values{"issueId": {f.IssueID}})
	require.Len(t, all, 5)
	require.Equal(t, append(first, remainder...), all[1:])
	want := conversationRow{
		ID: "report/" + report.ID, IssueID: f.IssueID, Kind: "report",
		Title: f.Ticket.Title, Actor: "ticket", Recipient: "issue", At: report.CreatedAt, ReportID: report.ID,
		TicketID: f.Ticket.ID, SessionBindingID: f.Binding.ID,
		ReportKind: f.Report.Kind, Summary: f.Report.Summary, EventID: report.EventID,
	}
	require.Equal(t, want, all[0])
	filtered, _ := conversationPage(t, p, url.Values{"issueId": {f.IssueID}, "filter": {"report"}})
	require.Equal(t, []conversationRow{want}, filtered)
	linked, _ := conversationPage(t, p, url.Values{"issueId": {f.IssueID}, "eventId": {want.ID}})
	require.Equal(t, filtered, linked)
}
