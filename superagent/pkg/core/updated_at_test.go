package core

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSaveIssueAndTicketAdvanceUpdatedAtMonotonically(t *testing.T) {
	db := openSchemaDB(t)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{"id":"mass-i1"}','t','');
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'2026-01-02T00:00:00.000000000Z','2026-01-02T00:00:00.000000000Z','{"id":"mass-i1-t1"}','i','');`)
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, saveIssue(ctx, tx, &Issue{ID: "mass-i1", Title: "Issue"}))
	require.NoError(t, saveTicket(ctx, tx, &Ticket{ID: "mass-i1-t1", IssueID: "mass-i1", Title: "Ticket"}))
	require.NoError(t, tx.Commit())

	var issueAt, ticketAt, issueBody, ticketBody string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at,body FROM issues WHERE id='mass-i1'").Scan(&issueAt, &issueBody))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at,body FROM tickets WHERE id='mass-i1-t1'").Scan(&ticketAt, &ticketBody))
	require.Greater(t, ticketAt, issueAt)
	var storedIssue Issue
	require.NoError(t, json.Unmarshal([]byte(issueBody), &storedIssue))
	require.Equal(t, issueAt, storedIssue.UpdatedAt)
	var storedTicket Ticket
	require.NoError(t, json.Unmarshal([]byte(ticketBody), &storedTicket))
	require.Equal(t, ticketAt, storedTicket.UpdatedAt)

	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, saveTicketReport(ctx, tx, Ticket{ID: "mass-i1-t1", IssueID: "mass-i1"}, "$.r", "mass-i1-t1-r1", "d"))
	require.NoError(t, tx.Commit())
	var next string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at FROM tickets WHERE id='mass-i1-t1'").Scan(&next))
	require.Greater(t, next, ticketAt)
}

func TestChangeWriteReceiptsMatchCoreReadsDuringClockRollback(t *testing.T) {
	server, httpServer := startCoreResourceFixture(t)
	store, ctx := server.store, t.Context()
	store.config = testStoreConfig(t)
	_, err := store.db.ExecContext(ctx, queryIndexSchema)
	require.NoError(t, err)

	createdAt := time.Now().Add(time.Hour).UTC()
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	issueID, err := store.newIssue(ctx, tx, "issue", "", NewIssue{Title: "Issue", Workspace: t.TempDir()}, createdAt.Format(utcTimestamp))
	require.NoError(t, err)
	issue, err := readIssue(ctx, tx, issueID)
	require.NoError(t, err)
	require.Equal(t, issue.CreatedAt, issue.UpdatedAt)
	binding, err := readBindingByID(ctx, tx, issue.SessionBindingID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	readTimestamp := func(collection, id string) string {
		t.Helper()
		status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/"+collection+"/"+id)
		require.Equal(t, http.StatusOK, status, "%s", body)
		var record struct {
			UpdatedAt string `json:"updatedAt"`
		}
		require.NoError(t, json.Unmarshal(body, &record))
		var indexed string
		require.NoError(t, store.db.QueryRowContext(t.Context(), "SELECT updated_at FROM "+collection+" WHERE id=?", id).Scan(&indexed))
		require.Equal(t, indexed, record.UpdatedAt)
		return record.UpdatedAt
	}

	issueResponse, err := store.updateMCPIssue(ctx, binding, []byte(`{"operationId":"rename","expectedRevision":1,"title":"Renamed"}`))
	require.NoError(t, err)
	var issueReceipt Issue
	require.NoError(t, json.Unmarshal(issueResponse.(json.RawMessage), &issueReceipt))
	require.Equal(t, createdAt.Add(time.Nanosecond).Format(utcTimestamp), issueReceipt.UpdatedAt)
	require.Equal(t, issueReceipt.UpdatedAt, readTimestamp("issues", issueID))

	input, err := json.Marshal(CreateTicketRequest{
		OperationID: "create", Title: "Ticket", Goal: "Verify the result",
		Template: store.config.Sessions.Ticket.Templates[0].Name, Start: true,
	})
	require.NoError(t, err)
	ticketResponse, err := store.workCommand(ctx, binding, "create_ticket", input)
	require.NoError(t, err)
	var ticketReceipt WorkReceipt
	require.NoError(t, json.Unmarshal(ticketResponse, &ticketReceipt))
	ticketID := ticketReceipt.Ticket.ID
	require.Equal(t, createdAt.Add(2*time.Nanosecond).Format(utcTimestamp), ticketReceipt.Ticket.UpdatedAt)
	require.Equal(t, ticketReceipt.Ticket.UpdatedAt, readTimestamp("tickets", ticketID))

	reportInput := []byte(`{"operationId":"report","kind":"progress","summary":"private report summary","goalRevision":1}`)
	reportResponse, err := store.submitTicketReport(ctx, *ticketReceipt.SessionBinding, reportInput)
	require.NoError(t, err)
	var report Report
	require.NoError(t, json.Unmarshal(reportResponse, &report))
	reportAt := readTimestamp("tickets", ticketID)
	require.Equal(t, createdAt.Add(3*time.Nanosecond).Format(utcTimestamp), reportAt)
	replayedReport, err := store.submitTicketReport(ctx, *ticketReceipt.SessionBinding, reportInput)
	require.NoError(t, err)
	require.JSONEq(t, string(reportResponse), string(replayedReport))
	require.Equal(t, reportAt, readTimestamp("tickets", ticketID))
	status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/tickets/"+ticketID+"?view=sync")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var ticketSync ticketSyncProjection
	require.NoError(t, json.Unmarshal(body, &ticketSync))
	require.Equal(t, reportAt, ticketSync.UpdatedAt)
	require.Equal(t, &ticketSyncReport{Kind: report.Kind, CreatedAt: report.CreatedAt}, ticketSync.LatestReport)
	require.NotContains(t, string(body), "private report summary")
}

func TestChangeListCursorAndIssueRange(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.db.ExecContext(t.Context(), `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','2026-07-01T00:00:00.000000000Z','{"id":"mass-i1","title":"Old"}','t1',''),
 (2,'2026-06-01T00:00:00.000000000Z','2026-07-02T00:00:00.000000000Z','{"id":"mass-i2","title":"New"}','t2','');
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest) VALUES
 ('mass-i1',1,'2026-02-01T00:00:00.000000000Z','2026-07-03T00:00:00.000000000Z','{"id":"mass-i1-t1","issueId":"mass-i1","title":"Old ticket","status":"active"}','i1',''),
 ('mass-i2',1,'2026-06-02T00:00:00.000000000Z','2026-07-04T00:00:00.000000000Z','{"id":"mass-i2-t1","issueId":"mass-i2","title":"New ticket","status":"active"}','i2','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/issues?updatedSince=2026-06-30T00:00:00Z&limit=1")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var first Page
	require.NoError(t, json.Unmarshal(body, &first))
	require.Len(t, first.Items, 1)
	require.Contains(t, string(first.Items[0]), `"id":"mass-i1"`)
	require.Equal(t, "2026-07-02T00:00:00.000000000Z", first.UpdatedThrough)
	require.NotEmpty(t, first.NextCursor)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/issues?updatedSince=2026-07-01T00:00:00Z&limit=1&cursor="+url.QueryEscape(first.NextCursor))
	require.Equal(t, http.StatusBadRequest, status, "%s", body)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/issues?updatedSince=2026-06-30T00:00:00Z&limit=1&cursor="+url.QueryEscape(first.NextCursor))
	require.Equal(t, http.StatusOK, status, "%s", body)
	var second Page
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, second.Items, 1)
	require.Contains(t, string(second.Items[0]), `"id":"mass-i2"`)
	require.Equal(t, "2026-07-02T00:00:00.000000000Z", second.UpdatedThrough)
	require.Empty(t, second.NextCursor)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/tickets?updatedSince=2026-07-01T00:00:00Z&issueCreatedAtFrom=2026-05-01T00:00:00Z")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var tickets Page
	require.NoError(t, json.Unmarshal(body, &tickets))
	require.Len(t, tickets.Items, 1)
	require.Contains(t, string(tickets.Items[0]), `"id":"mass-i2-t1"`)
	require.Equal(t, "2026-07-04T00:00:00.000000000Z", tickets.UpdatedThrough)
}

func TestChangeListRejectsLegacyCursor(t *testing.T) {
	_, server := startCoreResourceFixture(t)
	// Both releases had an "issues" list, but the old list described child
	// Issues. Reject its mode even when collection and times match.
	old := cursor{
		Kind: "issues", Mode: "change", Filter: "updatedSince:2026-01-01T00:00:00.000000000Z",
		UpperAt: "2026-02-01T00:00:00.000000000Z",
		At:      "2026-02-01T00:00:00.000000000Z", ID: "mass-t1-i1",
	}
	raw, err := json.Marshal(old)
	require.NoError(t, err)
	status, _, body := resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/issues?updatedSince=2026-01-01T00:00:00Z&cursor="+base64.RawURLEncoding.EncodeToString(raw))
	require.Equal(t, http.StatusBadRequest, status, "%s", body)
}

func TestChangeListQueryIndexes(t *testing.T) {
	db := openSchemaDB(t)
	_, err := db.ExecContext(t.Context(), queryIndexSchema)
	require.NoError(t, err)
	for _, tc := range []struct{ statement, index string }{
		{"SELECT id FROM issues WHERE updated_at>=? AND updated_at<=? AND (updated_at,id)>(?,?) ORDER BY updated_at,id LIMIT 50", "issues_updated_at"},
		{"SELECT id FROM tickets WHERE updated_at>=? AND updated_at<=? AND EXISTS (SELECT 1 FROM issues i WHERE i.id=tickets.issue_id AND i.created_at>='2026-01-01') AND (updated_at,id)>(?,?) ORDER BY updated_at,id LIMIT 50", "tickets_updated_at"},
		{"SELECT id FROM tickets WHERE issue_id=? AND (created_at,id)>(?,?) AND seq<=? ORDER BY created_at,id LIMIT 50", "tickets_issue"},
	} {
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.statement, "", "", "", "")
		require.NoError(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Contains(t, plan[0], "USING")
		require.Contains(t, plan[0], tc.index+" ")
		require.NotContains(t, strings.Join(plan, "\n"), "TEMP B-TREE")
	}
}

func TestChangeListDefersRowsUpdatedDuringPagination(t *testing.T) {
	server, httpServer := startCoreResourceFixture(t)
	store, ctx := server.store, t.Context()
	_, err := store.db.ExecContext(ctx, `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','2026-02-01T00:00:00.000000000Z','{"id":"mass-i1"}','t1',''),
 (2,'2026-01-01T00:00:00.000000000Z','2026-02-01T00:00:00.000000000Z','{"id":"mass-i2"}','t2',''),
 (3,'2026-01-01T00:00:00.000000000Z','2026-02-02T00:00:00.000000000Z','{"id":"mass-i3"}','t3','');`)
	require.NoError(t, err)
	readPage := func(since, cursor string) Page {
		t.Helper()
		query := url.Values{"updatedSince": {since}, "limit": {"1"}, "cursor": {cursor}}
		status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/issues?"+query.Encode())
		require.Equal(t, http.StatusOK, status, "%s", body)
		var page Page
		require.NoError(t, json.Unmarshal(body, &page))
		return page
	}
	const since = "2026-01-31T00:00:00Z"
	first := readPage(since, "")
	require.Len(t, first.Items, 1)
	require.JSONEq(t, `{"id":"mass-i1"}`, string(first.Items[0]))
	require.NotEmpty(t, first.NextCursor)

	issue := Issue{ID: "mass-i3", Title: "Updated"}
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, saveIssue(ctx, tx, &issue))
	require.NoError(t, tx.Commit())
	require.Greater(t, issue.UpdatedAt, first.UpdatedThrough)

	second := readPage(since, first.NextCursor)
	require.Len(t, second.Items, 1)
	require.JSONEq(t, `{"id":"mass-i2"}`, string(second.Items[0]))
	require.Equal(t, first.UpdatedThrough, second.UpdatedThrough)
	require.Empty(t, second.NextCursor)

	nextRound := readPage(second.UpdatedThrough, "")
	require.Len(t, nextRound.Items, 1)
	var updated Issue
	require.NoError(t, json.Unmarshal(nextRound.Items[0], &updated))
	require.Equal(t, issue.ID, updated.ID)
	require.Equal(t, issue.Title, updated.Title)
	require.Equal(t, issue.UpdatedAt, nextRound.UpdatedThrough)
}

func TestTicketSyncProjection(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.db.ExecContext(t.Context(), `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{}','t','');
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'2026-01-02T00:00:00.000000000Z','2026-01-03T00:00:00.000000000Z',
 '{"id":"mass-i1-t1","issueId":"mass-i1","title":"Ticket","goal":"Do the work","status":"blocked","blockers":[{"id":"b1","kind":"human","reason":"Need region 1"},{"id":"b2","kind":"human","reason":"Need region 2"},{"id":"b3","kind":"human","reason":"Need region 3"},{"id":"b4","kind":"human","reason":"Need region 4"},{"id":"b5","kind":"human","reason":"Need region 5"},{"id":"b6","kind":"human","reason":"Need region 6"}],"reports":[{"kind":"progress","createdAt":"2026-01-02T12:00:00Z","summary":"Verified staging","sessionBindingId":"b","goalRevision":1,"historical":false}],"currentSessionBindingId":"b","goalRevision":1}','i','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/tickets/mass-i1-t1?view=sync&includeSummaries=true")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var ticket ticketSyncProjection
	require.NoError(t, json.Unmarshal(body, &ticket))
	require.Equal(t, 6, ticket.BlockerCount)
	require.Len(t, ticket.Blockers, 5)
	require.Equal(t, "Need region 1", ticket.Blockers[0].Reason)
	require.Equal(t, "Need region 5", ticket.Blockers[4].Reason)
	require.Equal(t, "progress", ticket.LatestReport.Kind)
	require.Equal(t, "Verified staging", ticket.LatestReport.Summary)
}

func TestTicketSyncProjectionDropsInactiveReport(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.db.ExecContext(t.Context(), `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{}','t','');
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'2026-01-02T00:00:00.000000000Z','2026-01-03T00:00:00.000000000Z',
 '{"id":"mass-i1-t1","issueId":"mass-i1","title":"Ticket","goal":"Do the work","status":"active","reports":[{"kind":"ready","createdAt":"2026-01-02T12:00:00Z","summary":"Old result","sessionBindingId":"binding-old","goalRevision":1,"historical":false}],"currentSessionBindingId":"binding-new","goalRevision":2}','i','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/tickets/mass-i1-t1?view=sync")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var ticket ticketSyncProjection
	require.NoError(t, json.Unmarshal(body, &ticket))
	require.Nil(t, ticket.LatestReport)
	require.NotContains(t, string(body), "Do the work")
	require.NotContains(t, string(body), "Old result")
	require.NotContains(t, string(body), "blockers")

	_, err = s.store.db.ExecContext(t.Context(), `UPDATE tickets SET body=json_set(body,
 '$.currentSessionBindingId','binding-old','$.goalRevision',1) WHERE id='mass-i1-t1'`)
	require.NoError(t, err)
	status, _, body = resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/tickets/mass-i1-t1?view=sync&includeSummaries=true")
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.NoError(t, json.Unmarshal(body, &ticket))
	require.Equal(t, "ready", ticket.LatestReport.Kind)
	require.Equal(t, "Old result", ticket.LatestReport.Summary)
}

func TestStoreMigrationBackfillsUpdatedAt(t *testing.T) {
	config := testStoreConfig(t)
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	require.NoError(t, store.Close())

	db, err := sql.Open("sqlite", filepath.Join(config.DataDir, "core.sqlite"))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), `
DROP INDEX issues_updated_at;
DROP INDEX tickets_updated_at;
ALTER TABLE issues DROP COLUMN updated_at;
ALTER TABLE tickets DROP COLUMN updated_at;
ALTER TABLE issues DROP COLUMN meta;
ALTER TABLE tickets DROP COLUMN meta;
PRAGMA user_version=32;
INSERT INTO issues(seq,created_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','{"title":"Preferred","updatedAt":"2026-03-01T00:00:00.000000000Z"}','legacy-1',''),
 (2,'2026-01-01T00:00:00.000000000Z','{"title":"Fallback"}','legacy-2','');
INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'2026-01-01T00:00:00.000000000Z','{"id":"mass-i1-t1","updatedAt":"2026-02-01T00:00:00.000000000Z"}','legacy-ticket','');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err = OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var version int
	require.NoError(t, store.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, schemaVersion, version)
	rows, err := store.db.QueryContext(t.Context(), `
SELECT id,updated_at,coalesce(json_extract(body,'$.updatedAt'),'') FROM issues
UNION ALL
SELECT id,updated_at,coalesce(json_extract(body,'$.updatedAt'),'') FROM tickets
ORDER BY updated_at,id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var stamps []string
	for rows.Next() {
		var id, updatedAt, bodyUpdatedAt string
		require.NoError(t, rows.Scan(&id, &updatedAt, &bodyUpdatedAt))
		require.Equal(t, updatedAt, bodyUpdatedAt, "business JSON %s", id)
		stamps = append(stamps, updatedAt)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{
		"2026-01-01T00:00:00.000000000Z",
		"2026-02-01T00:00:00.000000000Z",
		"2026-03-01T00:00:00.000000000Z",
	}, stamps)
}

func openSchemaDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "core.sqlite"))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err)
	return db
}
