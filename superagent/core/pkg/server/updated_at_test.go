package server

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

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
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
	require.NoError(t, issuepkg.Save(ctx, tx, &issuepkg.Issue{ID: "mass-i1", Title: "Issue"}))
	require.NoError(t, ticketpkg.Save(ctx, tx, &ticketpkg.Ticket{ID: "mass-i1-t1", IssueID: "mass-i1", Title: "Ticket"}))
	require.NoError(t, tx.Commit())

	var issueAt, ticketAt, issueBody, ticketBody string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at,body FROM issues WHERE id='mass-i1'").Scan(&issueAt, &issueBody))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at,body FROM tickets WHERE id='mass-i1-t1'").Scan(&ticketAt, &ticketBody))
	require.Greater(t, ticketAt, issueAt)
	var storedIssue issuepkg.Issue
	require.NoError(t, json.Unmarshal([]byte(issueBody), &storedIssue))
	require.Equal(t, issueAt, storedIssue.UpdatedAt)
	var storedTicket ticketpkg.Ticket
	require.NoError(t, json.Unmarshal([]byte(ticketBody), &storedTicket))
	require.Equal(t, ticketAt, storedTicket.UpdatedAt)

	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, ticketpkg.Save(ctx, tx, &storedTicket))
	require.NoError(t, tx.Commit())
	var next string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at FROM tickets WHERE id='mass-i1-t1'").Scan(&next))
	require.Greater(t, next, ticketAt)
}

func TestChangeWriteReceiptsMatchCoreReadsDuringClockRollback(t *testing.T) {
	server, httpServer := startCoreResourceFixture(t)
	store, ctx := server.store, t.Context()
	store.config = testStoreConfig(t)
	server.config.Massd = &MassdConfig{Endpoint: "invalid"}
	_, err := store.database().ExecContext(ctx, storage.QueryIndexSchema)
	require.NoError(t, err)

	createdAt := time.Now().Add(time.Hour).UTC()
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	issueID, err := store.issue.Create(ctx, tx, "issue", "", issuepkg.CreateRequest{Title: "Issue", Workspace: t.TempDir()}, createdAt.Format(model.UTCTimestamp))
	require.NoError(t, err)
	issue, err := issuepkg.Read(ctx, tx, issueID)
	require.NoError(t, err)
	require.Equal(t, issue.CreatedAt, issue.UpdatedAt)
	binding, err := readBindingByID(ctx, tx, issue.SessionBindingID)
	require.NoError(t, err)
	binding.State, binding.SessionID, binding.SessionUID = "ready", "issue", "issue"
	require.NoError(t, saveBinding(ctx, tx, binding))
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
		require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT updated_at FROM "+collection+" WHERE id=?", id).Scan(&indexed))
		require.Equal(t, indexed, record.UpdatedAt)
		return record.UpdatedAt
	}

	issueResponse, err := store.issue.Mutate(ctx, issueBinding(binding), "retitle_issue", []byte(`{"operationId":"rename","expectedRevision":1,"title":"Renamed"}`))
	require.NoError(t, err)
	var issueReceipt issuepkg.Issue
	require.NoError(t, json.Unmarshal(issueResponse.(json.RawMessage), &issueReceipt))
	require.Equal(t, createdAt.Add(time.Nanosecond).Format(model.UTCTimestamp), issueReceipt.UpdatedAt)
	require.Equal(t, issueReceipt.UpdatedAt, readTimestamp("issues", issueID))

	input, err := json.Marshal(ticketpkg.CreateTicketRequest{
		OperationID: "create", Title: "Ticket", Content: ticketpkg.Markdown("Verify the result"),
		Template: store.config.Sessions.Ticket.Templates[0].Name,
	})
	require.NoError(t, err)
	ticketResponse, err := store.ticket.Command(ctx, ticketBindingFromCore(binding), "create_ticket", input)
	require.NoError(t, err)
	var ticketReceipt ticketpkg.WorkReceipt
	require.NoError(t, json.Unmarshal(ticketResponse, &ticketReceipt))
	ticketID := ticketReceipt.Ticket.ID
	require.Equal(t, createdAt.Add(2*time.Nanosecond).Format(model.UTCTimestamp), ticketReceipt.Ticket.UpdatedAt)
	require.Equal(t, ticketReceipt.Ticket.UpdatedAt, readTimestamp("tickets", ticketID))

	worker := coreBindingFromTicket(*ticketReceipt.SessionBinding)
	worker.State, worker.SessionID, worker.SessionUID = "ready", "ticket", "ticket"
	require.NoError(t, store.updateBinding(ctx, worker))
	replyInput := []byte(`{"operationId":"reply","content":{"type":"markdown","data":{"text":"private reply"}}}`)
	reply, err := store.ticket.Reply(ctx, ticketBindingFromCore(worker), replyInput)
	require.NoError(t, err)
	replay, err := store.ticket.Reply(ctx, ticketBindingFromCore(worker), replyInput)
	require.NoError(t, err)
	require.JSONEq(t, string(reply), string(replay))
	replyAt := createdAt.Add(3 * time.Nanosecond).Format(model.UTCTimestamp)
	require.Equal(t, replyAt, readTimestamp("tickets", ticketID))
	status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/tickets/"+ticketID+"?view=sync")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var ticketSync ticketSyncProjection
	require.NoError(t, json.Unmarshal(body, &ticketSync))
	require.Equal(t, replyAt, ticketSync.UpdatedAt)
	require.NotContains(t, string(body), "private reply")
}

func TestChangeListCursorAndIssueRange(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.database().ExecContext(t.Context(), `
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
	var first model.Page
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
	var second model.Page
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, second.Items, 1)
	require.Contains(t, string(second.Items[0]), `"id":"mass-i2"`)
	require.Equal(t, "2026-07-02T00:00:00.000000000Z", second.UpdatedThrough)
	require.Empty(t, second.NextCursor)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/tickets?updatedSince=2026-07-01T00:00:00Z&issueCreatedAtFrom=2026-05-01T00:00:00Z")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var tickets model.Page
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
	_, err := db.ExecContext(t.Context(), storage.QueryIndexSchema)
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
	_, err := store.database().ExecContext(ctx, `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','2026-02-01T00:00:00.000000000Z','{"id":"mass-i1"}','t1',''),
 (2,'2026-01-01T00:00:00.000000000Z','2026-02-01T00:00:00.000000000Z','{"id":"mass-i2"}','t2',''),
 (3,'2026-01-01T00:00:00.000000000Z','2026-02-02T00:00:00.000000000Z','{"id":"mass-i3"}','t3','');`)
	require.NoError(t, err)
	readPage := func(since, cursor string) model.Page {
		t.Helper()
		query := url.Values{"updatedSince": {since}, "limit": {"1"}, "cursor": {cursor}}
		status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/issues?"+query.Encode())
		require.Equal(t, http.StatusOK, status, "%s", body)
		var page model.Page
		require.NoError(t, json.Unmarshal(body, &page))
		return page
	}
	const since = "2026-01-31T00:00:00Z"
	first := readPage(since, "")
	require.Len(t, first.Items, 1)
	require.JSONEq(t, `{"id":"mass-i1"}`, string(first.Items[0]))
	require.NotEmpty(t, first.NextCursor)

	issue := issuepkg.Issue{ID: "mass-i3", Title: "Updated"}
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, issuepkg.Save(ctx, tx, &issue))
	require.NoError(t, tx.Commit())
	require.Greater(t, issue.UpdatedAt, first.UpdatedThrough)

	second := readPage(since, first.NextCursor)
	require.Len(t, second.Items, 1)
	require.JSONEq(t, `{"id":"mass-i2"}`, string(second.Items[0]))
	require.Equal(t, first.UpdatedThrough, second.UpdatedThrough)
	require.Empty(t, second.NextCursor)

	nextRound := readPage(second.UpdatedThrough, "")
	require.Len(t, nextRound.Items, 1)
	var updated issuepkg.Issue
	require.NoError(t, json.Unmarshal(nextRound.Items[0], &updated))
	require.Equal(t, issue.ID, updated.ID)
	require.Equal(t, issue.Title, updated.Title)
	require.Equal(t, issue.UpdatedAt, nextRound.UpdatedThrough)
}

func TestTicketSyncProjection(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.database().ExecContext(t.Context(), `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{}','t','');
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'2026-01-02T00:00:00.000000000Z','2026-01-03T00:00:00.000000000Z',
 '{"id":"mass-i1-t1","issueId":"mass-i1","title":"Ticket","status":"blocked","statusContent":{"type":"markdown","data":{"text":"Need region 1"}}}','i','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/tickets/mass-i1-t1?view=sync&includeSummaries=true")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var ticket ticketSyncProjection
	require.NoError(t, json.Unmarshal(body, &ticket))
	require.NotNil(t, ticket.StatusContent)
	require.JSONEq(t, `{"text":"Need region 1"}`, string(ticket.StatusContent.Data))
	status, _, body = resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/tickets/mass-i1-t1?view=sync")
	require.Equal(t, http.StatusOK, status)
	require.NotContains(t, string(body), "statusContent")
}

func openSchemaDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "core.sqlite"))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), storage.Schema)
	require.NoError(t, err)
	return db
}
