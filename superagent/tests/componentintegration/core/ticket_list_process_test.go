package core_test

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

const dropTicketQueryIndexes = `DROP INDEX work_items_parent_status_created;
DROP INDEX work_items_unfinished;`

func assertTicketQueryIndexes(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
 WHERE type='index' AND name IN ('work_items_parent_status_created','work_items_unfinished')`).Scan(&count))
	require.Equal(t, want, count)
}

func TestIssueTicketListAcrossIndexInstall(t *testing.T) {
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	binding, _ := workBoundaryIssue(t, f, p)
	issue := startRoleMCP(t, f, binding)
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	other := corefixture.TriggerInput("ticket-list-other-issue")
	other.Message.ThreadID, other.ReplyTarget = corefixture.FixtureThreadID("ticket-list-other"), nil
	message := corefixture.SubmitTriggerInput(t, p, f, other)
	decision := corefixture.Decide(t, p, router.token, corefixture.NewRoute("ticket-list-other", f.Dir, message))
	foreignBinding := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	foreign := startRoleMCP(t, f, foreignBinding)

	create := func(c *roleMCPClient, op string) ticketpkg.Ticket {
		t.Helper()
		return mcpWork[ticketpkg.WorkReceipt](t, c, "create_ticket", corefixture.TicketInput(f.Dir, op)).Ticket
	}
	first := create(issue, "first-pending")
	active := create(issue, "active")
	started := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("start-active", active))
	active, activeEvent := started.Ticket, started.NotificationEventID
	blocked := block(t, issue, create(issue, "blocked"), "block", "Await approval")
	completed := create(issue, "completed")
	completed = mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", acceptance("complete", completed, activeEvent)).Ticket
	canceled := create(issue, "canceled")
	canceled = mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", canceled)).Ticket
	second := create(issue, "second-pending")
	foreignTicket := create(foreign, "foreign-pending")

	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	assertTicketQueryIndexes(t, db, 2)
	const tied = "2026-01-01T00:00:00.000000000Z"
	setCreatedAt := func(id string) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), `UPDATE work_items SET created_at=? WHERE type='ticket' AND id=?`, tied, id)
		require.NoError(t, err)
	}
	setCreatedAt(first.ID)
	setCreatedAt(second.ID)
	_, err = db.ExecContext(t.Context(), dropTicketQueryIndexes)
	require.NoError(t, err)
	assertTicketQueryIndexes(t, db, 0)

	cases := []struct {
		status string
		ids    []string
	}{
		{"", []string{first.ID, second.ID, active.ID, blocked.ID, completed.ID, canceled.ID}},
		{"pending", []string{first.ID, second.ID}},
		{"active", []string{active.ID}},
		{"blocked", []string{blocked.ID}},
		{"completed", []string{completed.ID}},
		{"canceled", []string{canceled.ID}},
	}
	list := func(c *roleMCPClient, status string, limit int, cursor string) model.Page {
		t.Helper()
		return mcpWork[model.Page](t, c, "list_tickets", map[string]any{"status": status, "limit": limit, "cursor": cursor})
	}
	assertItems := func(page model.Page, ids ...string) {
		t.Helper()
		require.Len(t, page.Items, len(ids))
		for i, id := range ids {
			var row map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(page.Items[i], &row))
			require.JSONEq(t, `"`+id+`"`, string(row["id"]))
			require.NotContains(t, row, "reports")
			require.NotContains(t, row, "pullRequests")
		}
	}
	read := func(c *roleMCPClient) map[string]json.RawMessage {
		t.Helper()
		return mcpWork[map[string]json.RawMessage](t, c, "get_ticket", map[string]any{
			"ticketId": first.ID,
		})
	}
	baseline := map[string]model.Page{}
	for _, c := range cases {
		baseline[c.status] = list(issue, c.status, 50, "")
		assertItems(baseline[c.status], c.ids...)
	}
	schemas := issue.call("tools/list", struct{}{})["result"]
	detail := read(issue)
	require.NotContains(t, detail, "reports")
	delete(detail, "reports")
	delete(detail, "pullRequests")
	full, err := json.Marshal(detail)
	require.NoError(t, err)
	require.JSONEq(t, string(baseline["pending"].Items[0]), string(full))
	filtered := list(issue, "pending", 1, "")
	all := list(issue, "", 1, "")
	assertItems(filtered, first.ID)
	assertItems(all, first.ID)
	require.NotEmpty(t, filtered.NextCursor)
	require.NotEmpty(t, all.NextCursor)
	newTicket := create(issue, "new-but-backdated")
	setCreatedAt(newTicket.ID)
	p.Stop(t, false)
	var version int
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, currentCoreSchemaVersion, version)

	p = f.Start()
	for _, original := range []sessionpkg.SessionBinding{binding, foreignBinding, routerBinding} {
		ready := corefixture.WaitBinding(t, p, original.Role, original.OwnerID, "ready")
		require.Equal(t, original.ID, ready.ID)
	}
	assertTicketQueryIndexes(t, db, 2)
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, currentCoreSchemaVersion, version)
	issue = startRoleMCP(t, f, binding)
	foreign = startRoleMCP(t, f, foreignBinding)
	router = startRoleMCP(t, f, routerBinding)
	listed := issue.call("tools/list", struct{}{})["result"]
	require.JSONEq(t, string(schemas), string(listed))
	var tools struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(listed, &tools))
	inputs := map[string]json.RawMessage{}
	for _, tool := range tools.Tools {
		inputs[tool.Name] = tool.InputSchema
	}
	require.JSONEq(t, `{"type":"object","required":[],"additionalProperties":false,"properties":{
 "status":{"type":"string","enum":["pending","active","blocked","completed","canceled"]},
 "cursor":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1,"maximum":200}}}`, string(inputs["list_tickets"]))
	require.JSONEq(t, `{"type":"object","required":["ticketId"],"additionalProperties":false,"properties":{
 "ticketId":{"type":"string","minLength":1}}}`, string(inputs["get_ticket"]))

	for _, c := range cases[2:] {
		require.Equal(t, baseline[c.status], list(issue, c.status, 50, ""))
	}
	for status, previous := range map[string]model.Page{"": all, "pending": filtered} {
		next := list(issue, status, 50, previous.NextCursor)
		require.Equal(t, baseline[status].Items[1:], next.Items)
		require.Empty(t, next.NextCursor)
	}
	pending := []string{first.ID, second.ID, newTicket.ID}
	slices.Sort(pending)
	assertItems(list(issue, "pending", 50, ""), pending...)
	assertItems(list(foreign, "pending", 50, ""), foreignTicket.ID)
	assertItems(list(foreign, "active", 50, ""))
	mcpWorkError(t, foreign, "list_tickets", "invalid_argument", map[string]string{"status": "pending", "cursor": filtered.NextCursor})
	mcpWorkError(t, issue, "list_tickets", "invalid_argument", map[string]string{"cursor": filtered.NextCursor})
	mcpWorkError(t, issue, "list_tickets", "invalid_argument", map[string]string{"status": "Active"})
	mcpWorkError(t, router, "list_tickets", "forbidden", struct{}{})
	mcpWorkError(t, router, "get_ticket", "forbidden", map[string]string{"ticketId": first.ID})
	mcpWorkError(t, foreign, "get_ticket", "not_found", map[string]string{"ticketId": first.ID})
	require.JSONEq(t, string(full), string(mcpWork[json.RawMessage](t, issue, "get_ticket", map[string]string{"ticketId": first.ID})))
	require.NotContains(t, read(issue), "reports")
}
