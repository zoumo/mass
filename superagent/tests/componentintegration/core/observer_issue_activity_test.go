package core_test

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type issueEvent struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	At         string `json:"at"`
	TicketID   string `json:"ticketId"`
	MessageID  string `json:"messageId"`
	Actor      string `json:"actor"`
	Title      string `json:"title"`
	ReportID   string `json:"reportId"`
	Summary    string `json:"summary"`
	Historical bool   `json:"historical"`
	Status     string `json:"status"`
}

func issueActivityPath(t *testing.T, query string) string {
	t.Helper()
	params, err := url.ParseQuery(query)
	require.NoError(t, err)
	path := "/apis/core/v1/issues/" + url.PathEscape(params.Get("issueId")) + "/activity"
	params.Del("issueId")
	return path + "?" + params.Encode()
}

func issueEvents(t *testing.T, p *corefixture.Process, query string) ([]issueEvent, string) {
	t.Helper()
	status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, issueActivityPath(t, query), "", nil)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var got core.Page
	require.NoError(t, json.Unmarshal(body, &got))
	var rows []issueEvent
	for _, raw := range got.Items {
		var item issueEvent
		require.NoError(t, json.Unmarshal(raw, &item))
		rows = append(rows, item)
	}
	return rows, got.NextCursor
}

func TestObserverIssueActivityWatermark(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("timeline"))
	const at = "2024-05-05T05:05:05.000000000Z"
	const updated = "2024-05-06T05:05:05.000000000Z"
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	insert := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	for _, issue := range []string{"mass-i1", "mass-i2"} {
		insert(`INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES(?2,json_object('id',?1,'status','active','title',?1,'createdAt',?2),?1,'')`, issue, at)
	}
	insert(`INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES('mass-i1',1,?1,
 json_object('id','mass-i1-t1','issueId','mass-i1','title','Older snapshot','status','completed','createdAt',?1,'updatedAt',?2,'goalRevision',4),'a','')`, at, updated)
	insert(`INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES('mass-i1',2,?1,
 json_object('id','mass-i1-t2','issueId','mass-i1','title','Ticket B','status','pending','createdAt',?1,'updatedAt',?1),'b','')`, at)
	addEvent := func(id string) {
		insert(`INSERT INTO internal_events(event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,delivery_status)
 VALUES(?1,'routed_message',?2,'router','router','issue','mass-i1',1,
 json_array(json_object('kind','trigger_message','id',?3)),'sent')`, id, at, receipt.MessageID)
	}
	addEvent("receive")
	query := "issueId=mass-i1&limit=1"
	first, token := issueEvents(t, p, query)
	require.Len(t, first, 1)
	require.Equal(t, "ticket_snapshot", first[0].Kind)
	require.Empty(t, first[0].Actor)
	require.NotEmpty(t, token)
	for _, wrong := range []string{"issueId=mass-i2", "issueId=mass-i1&filter=message", "issueId=mass-i1&order=oldest"} {
		status, _ := corefixture.Request(t, "GET", p.Endpoint, issueActivityPath(t, wrong+"&cursor="+url.QueryEscape(token)), "", nil)
		require.Equal(t, 400, status)
	}
	// A late insertion even with the exact same saved timestamp must not enter page two.
	addEvent("late")
	all := first
	for token != "" {
		next, cursor := issueEvents(t, p, query+"&cursor="+url.QueryEscape(token))
		require.Len(t, next, 1)
		all = append(all, next...)
		token = cursor
	}
	require.Len(t, all, 4)
	// Rows tied at the same timestamp are ordered by descending activity ID.
	require.Equal(t, []string{"ticket_created", "ticket_created", "routed_message"}, []string{all[1].Kind, all[2].Kind, all[3].Kind})
	require.Equal(t, "mass-i1-t2", all[1].TicketID)
	require.Equal(t, "mass-i1-t1", all[2].TicketID)
	require.Empty(t, all[1].MessageID)
	require.Equal(t, "router", all[3].Actor)
	require.Equal(t, "sent", all[3].Status)
	msg, _ := issueEvents(t, p, "issueId=mass-i1&filter=message")
	require.Len(t, msg, 2)
	tickets, _ := issueEvents(t, p, "issueId=mass-i1&filter=ticket")
	require.Len(t, tickets, 3)
	for _, row := range tickets {
		require.NotEqual(t, "completion", row.Kind)
		require.NotEqual(t, "goal_notification", row.Kind)
		require.Empty(t, row.MessageID)
	}
	empty, cursor := issueEvents(t, p, "issueId=mass-i2")
	require.Empty(t, empty)
	require.Empty(t, cursor)
	for _, test := range []struct {
		method, query string
		status        int
	}{
		{"GET", "issueId=missing", 404}, {"GET", "issueId=mass-i1&filter=unknown", 400}, {"GET", "", 400}, {"GET", "issueId=mass-i1&limit=201", 400}, {"GET", "issueId=mass-i1&cursor=broken", 400}, {"HEAD", "issueId=mass-i1", 200}, {"POST", "issueId=mass-i1", 405},
	} {
		t.Run(fmt.Sprintf("%s_%s", test.method, test.query), func(t *testing.T) {
			status, _ := corefixture.Request(t, test.method, p.Endpoint, issueActivityPath(t, test.query), "", nil)
			require.Equal(t, test.status, status)
		})
	}
}

func TestObserverIssueActivitySavedActions(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("activity-saved"))
	d := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("activity-saved", []string{m.MessageID}, f.Dir))
	issue := corefixture.WaitBinding(t, p, "issue", d.Targets[0].IssueID, "ready")
	token := corefixture.RoleToken(t, f, issue)
	created := corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", corefixture.TicketInput(f.Dir, "activity-saved"))
	b := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_update_blockers", core.UpdateBlockersRequest{
		OperationID: "hold", TicketID: created.Ticket.ID, ExpectedRevision: created.Ticket.Revision, Add: []core.BlockerInput{corefixture.Human("review needed")},
	})
	resolved := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_update_blockers", core.UpdateBlockersRequest{OperationID: "resolve", TicketID: b.Ticket.ID, ExpectedRevision: b.Ticket.Revision, UnblockedStatus: "pending", Resolve: []core.BlockerResolution{{BlockerID: b.Ticket.Blockers[0].ID, Reason: "review recorded"}}})
	canceled := corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_cancel", corefixture.TicketLifecycle("cancel", resolved.Ticket))
	corefixture.RoleWork[core.WorkReceipt](t, p, token, "ticket_reopen", corefixture.TicketLifecycle("reopen", canceled.Ticket))
	got, _ := issueEvents(t, p, "issueId="+issue.OwnerID+"&filter=ticket")
	kinds := []string{}
	for _, event := range got {
		kinds = append(kinds, event.Kind)
		require.Equal(t, created.Ticket.ID, event.TicketID)
		require.Equal(t, "issue", event.Actor)
		require.Empty(t, event.MessageID)
	}
	require.Equal(t, []string{"reopening", "cancellation", "blocker_resolved", "ticket_created"}, kinds)
	cli := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), "observe", "issue-activity", issue.OwnerID, "--filter", "ticket", "--endpoint", p.Endpoint)
	body, err := cli.Output()
	require.NoError(t, err)
	var actual struct{ Items []issueEvent }
	require.NoError(t, json.Unmarshal(body, &actual))
	require.Equal(t, got, actual.Items)
}

func TestObserverReportNotifications(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	const issue, ticket, at = "mass-i1", "mass-i1-t1", "2025-01-01T00:00:00.000000000Z"
	const createdAt = "2024-12-31T23:59:59.000000000Z"
	exec(`INSERT INTO issues(created_at,body,creation_key,creation_digest) VALUES (?,'{}','one',''),(?,'{}','two','')`, createdAt, createdAt)
	exec(`INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES(?,1,?,'{"title":"Report history","reports":[]}','ticket','')`, issue, createdAt)
	add := func(n int, kind, status, recipient, refTicket, refReport, refKind string, historical bool) {
		t.Helper()
		id, event := fmt.Sprintf("%s-r%d", ticket, n), fmt.Sprintf("event-%d", n)
		report := core.Report{
			ID: id, TicketID: ticket, IssueID: issue, SessionBindingID: "binding", Revision: 1,
			Kind: "progress", Summary: "Summary " + id, Details: "Private details", CreatedAt: at, EventID: event, Historical: historical,
		}
		raw, err := json.Marshal(report)
		require.NoError(t, err)
		exec(`UPDATE tickets SET body=json_insert(body,'$.reports[#]',json(?)) WHERE id=?`, string(raw), ticket)
		if refReport == "" {
			refReport = id
		}
		exec(`INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,created_at,delivery_status)
 VALUES(?,?,'ticket','ticket','issue',?,1,json_array(json_object('kind',?,'ticket_id',?,'id',?,'goal_revision',1)),?,?)`,
			event, kind, recipient, refKind, refTicket, refReport, at, status)
	}
	add(1, "report_submitted", "pending", issue, ticket, "", "report", false)
	add(2, "context_supplement", "superseded", issue, ticket, "", "report", true)
	add(3, "context_supplement", "sent", issue, ticket, "", "ticket", true)
	add(4, "report_submitted", "sent", "mass-i2", ticket, "", "report", false)
	add(5, "report_submitted", "sent", issue, "mass-i1-t2", "", "report", false)
	add(6, "report_submitted", "sent", issue, ticket, ticket+"-r1", "report", false)
	// A second event that references the same Report cannot replace its saved event ID.
	exec(`INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,created_at,delivery_status)
 SELECT 'duplicate',kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,created_at,'sent' FROM internal_events WHERE event_id='event-1'`)
	activityQuery := "issueId=" + issue + "&filter=ticket&limit=1"
	activity, activityCursor := issueEvents(t, p, activityQuery)
	require.Len(t, activity, 1)
	require.Equal(t, ticket+"-r2", activity[0].ReportID)
	require.True(t, activity[0].Historical)
	require.NotEmpty(t, activityCursor)
	timeline, timelineCursor := conversationPage(t, p, url.Values{"issueId": {issue}, "filter": {"report"}, "limit": {"1"}})
	require.Len(t, timeline, 1)
	require.Equal(t, "report/"+ticket+"-r2", timeline[0].ID)
	require.NotEmpty(t, timelineCursor)
	add(7, "report_submitted", "sent", issue, ticket, "", "report", false)
	rest, _ := issueEvents(t, p, activityQuery+"&cursor="+url.QueryEscape(activityCursor))
	require.Len(t, rest, 1)
	require.Equal(t, "report_submitted/"+ticket+"-r1/"+at, rest[0].ID)
	require.Equal(t, ticket, rest[0].TicketID)
	require.Equal(t, "Summary "+ticket+"-r1", rest[0].Summary)
	tail, end := conversationPage(t, p, url.Values{"issueId": {issue}, "filter": {"report"}, "limit": {"1"}, "cursor": {timelineCursor}})
	require.Empty(t, end)
	require.Len(t, tail, 1)
	require.Equal(t, ticket+"-r1", tail[0].ReportID)
	visible, _ := conversationPage(t, p, url.Values{"issueId": {issue}, "filter": {"report"}})
	require.Len(t, visible, 3)
	require.Equal(t, ticket+"-r7", visible[0].ReportID)
	other, _ := conversationPage(t, p, url.Values{"issueId": {"mass-i2"}, "filter": {"report"}})
	require.Empty(t, other)
	for _, tc := range []struct{ cursor, path string }{
		{activityCursor, issueActivityPath(t, activityQuery)},
		{timelineCursor, issueConversationPath(url.Values{"issueId": {issue}, "filter": {"report"}})},
	} {
		raw, err := base64.RawURLEncoding.DecodeString(tc.cursor)
		require.NoError(t, err)
		var old map[string]any
		require.NoError(t, json.Unmarshal(raw, &old))
		delete(old, "version")
		old["reports"] = 2
		raw, err = json.Marshal(old)
		require.NoError(t, err)
		status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, tc.path+"&cursor="+base64.RawURLEncoding.EncodeToString(raw), "", nil)
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, string(body), "restart from the first page")
	}
}
