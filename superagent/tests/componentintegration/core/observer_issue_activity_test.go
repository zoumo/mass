package core_test

import (
	"database/sql"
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
	Refs       []core.EventReference `json:"refs"`
	ID         string                `json:"id"`
	Kind       string                `json:"kind"`
	At         string                `json:"at"`
	TicketID   string                `json:"ticketId"`
	MessageID  string                `json:"messageId"`
	SenderKind string                `json:"sender_kind"`
	Title      string                `json:"title"`
	Summary    string                `json:"summary"`
	Status     string                `json:"status"`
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
 json_object('id','mass-i1-t1','issueId','mass-i1','title','Older snapshot','status','completed','createdAt',?1,'updatedAt',?2),'a','')`, at, updated)
	insert(`INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES('mass-i1',2,?1,
 json_object('id','mass-i1-t2','issueId','mass-i1','title','Ticket B','status','pending','createdAt',?1,'updatedAt',?1),'b','')`, at)
	addEvent := func(id string) {
		insert(`INSERT INTO internal_events(event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,delivery_status)
 VALUES(?1,'routed_message',?2,'router','router','issue','mass-i1',1,
 json_array(json_object('kind','trigger_message','id',?3)),'sent')`, id, at, receipt.MessageID)
	}
	addEvent("receive")
	insert(`INSERT INTO internal_events(event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery)
 VALUES('create1','ticket_created',?1,'issue','mass-i1','ticket','mass-i1-t1',0),
 ('create2','ticket_created',?1,'issue','mass-i1','ticket','mass-i1-t2',0),
 ('summary','issue_summary_updated',?1,'issue','mass-i1','issue','mass-i1',0)`, at)
	query := "issueId=mass-i1&limit=1"
	first, token := issueEvents(t, p, query)
	require.Len(t, first, 1)
	require.Equal(t, "issue_summary_updated", first[0].Kind)
	require.Equal(t, "issue", first[0].SenderKind)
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
	// Rows tied at the same timestamp are ordered by descending sequence.
	require.Equal(t, []string{"ticket_created", "ticket_created", "routed_message"}, []string{all[1].Kind, all[2].Kind, all[3].Kind})
	require.Equal(t, "mass-i1-t2", all[1].TicketID)
	require.Equal(t, "mass-i1-t1", all[2].TicketID)
	require.Empty(t, all[1].MessageID)
	require.Equal(t, "router", all[3].SenderKind)
	require.Equal(t, "sent", all[3].Status)
	msg, _ := issueEvents(t, p, "issueId=mass-i1&filter=message")
	require.Len(t, msg, 2)
	tickets, _ := issueEvents(t, p, "issueId=mass-i1&filter=ticket")
	require.Len(t, tickets, 2)
	for _, row := range tickets {
		require.Equal(t, "ticket_created", row.Kind)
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
	route := corefixture.NewRoute("activity-saved", f.Dir, m)
	route.Reason = "Observer diagnostic only"
	d := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), route)
	issue := corefixture.WaitBinding(t, p, "issue", d.Targets[0].IssueID, "ready")
	token := corefixture.RoleToken(t, f, issue)
	eventID := d.Targets[0].EventIDs[m.MessageID]
	detail := corefixture.ReadRecord[map[string]any](t, p, "internal-events/"+eventID)
	require.Equal(t, route.Reason, detail["internal_info"])
	require.NotContains(t, detail, "body")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.Endpoint+"/apis/core/v1/internal-events/"+eventID, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://untrusted.example")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	agent := corefixture.RoleCall(t, p, token, "get_internal_event", map[string]string{"event_id": eventID})
	require.NotContains(t, string(agent), route.Reason)
	require.NotContains(t, string(agent), "internal_info")
	created := corefixture.RoleWork[core.WorkReceipt](t, p, token, "create_ticket", corefixture.TicketInput(f.Dir, "activity-saved"))
	held := corefixture.RoleWork[core.WorkReceipt](t, p, token, "block_ticket", corefixture.TicketLifecycle("hold", created.Ticket))
	resolved := corefixture.RoleWork[core.WorkReceipt](t, p, token, "send_to_ticket", corefixture.StartRequest("resolve", held.Ticket))
	canceled := corefixture.RoleWork[core.WorkReceipt](t, p, token, "cancel_ticket", corefixture.TicketLifecycle("cancel", resolved.Ticket))
	corefixture.RoleWork[core.WorkReceipt](t, p, token, "reopen_ticket", reopenRequest("reopen", canceled.Ticket))
	got, _ := issueEvents(t, p, "issueId="+issue.OwnerID+"&filter=ticket")
	kinds := []string{}
	for _, event := range got {
		kinds = append(kinds, event.Kind)
		require.Equal(t, created.Ticket.ID, event.TicketID)
		require.Equal(t, "issue", event.SenderKind)
		require.Empty(t, event.MessageID)
	}
	require.Equal(t, []string{"ticket_reopened", "ticket_canceled", "ticket_session_started", "ticket_blocked", "ticket_created"}, kinds)
	cli := corefixture.Command(t.Context(), corefixture.BuildCoreWithGates(t), "observe", "issue-activity", issue.OwnerID, "--filter", "ticket", "--endpoint", p.Endpoint)
	body, err := cli.Output()
	require.NoError(t, err)
	var actual struct{ Items []issueEvent }
	require.NoError(t, json.Unmarshal(body, &actual))
	require.Equal(t, got, actual.Items)
}

func TestObserverIssueActivityReminderOwnership(t *testing.T) {
	f := corefixture.New(t)
	// Core also writes in the background. Give each fixture write exclusive
	// access, then read the committed history through the restarted Core.
	seed := func(p *corefixture.Process, query string) *corefixture.Process {
		t.Helper()
		p.Stop(t, false)
		db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), query)
		require.NoError(t, db.Close())
		require.NoError(t, err)
		return f.Start()
	}
	p := seed(f.Start(), `
 INSERT INTO issues(created_at,body,creation_key,creation_digest) VALUES('2026-01-01','{}','owner','');
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES ('mass-i1',1,'2026-01-01','{}','worker','');
 INSERT INTO internal_events(event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,delivery_status,refs)
 VALUES ('remind','reply_reminder','2026-01-03','core','core','ticket','mass-i1-t1',1,'sent','[]'),
 ('missing','ticket_reply_missing','2026-01-02','core','core','issue','mass-i1',1,'sent','[{"kind":"ticket","id":"mass-i1-t1"}]'),
 ('uncertain','ticket_execution_unconfirmed','2026-01-01','core','core','issue','mass-i1',1,'sent','[{"kind":"ticket","id":"mass-i1-t1"}]');`)
	rows, _ := issueEvents(t, p, "issueId=mass-i1&filter=ticket")
	require.Len(t, rows, 2)
	require.Equal(t, "ticket_execution_unconfirmed", rows[0].Kind)
	require.Equal(t, "ticket_reply_missing", rows[1].Kind)
	for _, row := range rows {
		require.Equal(t, "mass-i1-t1", row.TicketID)
	}
	page := corefixture.Page(t, p, "internal-events?ticketId=mass-i1-t1&order=newest")
	require.Len(t, page.Items, 1)
	require.Contains(t, string(page.Items[0]), "reply_reminder")
	p = seed(p, `INSERT INTO internal_events(event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,delivery_status)
 VALUES ('reply','ticket_reply','2026-01-01','ticket','mass-i1-t1','issue','mass-i1',1,'sent')`)
	for _, test := range []struct{ order, first, second string }{
		{"&order=newest", "ticket_reply", "reply_reminder"},
		{"", "reply_reminder", "ticket_reply"},
	} {
		path := "internal-events?ticketId=mass-i1-t1&limit=1" + test.order
		first := corefixture.Page(t, p, path)
		require.Len(t, first.Items, 1)
		require.Contains(t, string(first.Items[0]), test.first)
		require.NotEmpty(t, first.NextCursor)
		next := corefixture.Page(t, p, path+"&cursor="+url.QueryEscape(first.NextCursor))
		require.Len(t, next.Items, 1)
		require.Contains(t, string(next.Items[0]), test.second)
		require.Empty(t, next.NextCursor)
	}
}
