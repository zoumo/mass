package core

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSaveTopicAndIssueAdvanceUpdatedAtMonotonically(t *testing.T) {
	db := openSchemaDB(t)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `
INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{"id":"mass-t1"}','t','');
INSERT INTO issues(topic_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-t1',1,'2026-01-02T00:00:00.000000000Z','2026-01-02T00:00:00.000000000Z','{"id":"mass-t1-i1"}','i','');`)
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, saveTopic(ctx, tx, &Topic{ID: "mass-t1", Title: "Topic"}))
	require.NoError(t, saveIssue(ctx, tx, &Issue{ID: "mass-t1-i1", TopicID: "mass-t1", Title: "Issue"}))
	require.NoError(t, tx.Commit())

	var topicAt, issueAt, topicBody, issueBody string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at,body FROM topics WHERE id='mass-t1'").Scan(&topicAt, &topicBody))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at,body FROM issues WHERE id='mass-t1-i1'").Scan(&issueAt, &issueBody))
	require.Greater(t, issueAt, topicAt)
	var storedTopic Topic
	require.NoError(t, json.Unmarshal([]byte(topicBody), &storedTopic))
	require.Equal(t, topicAt, storedTopic.UpdatedAt)
	var storedIssue Issue
	require.NoError(t, json.Unmarshal([]byte(issueBody), &storedIssue))
	require.Equal(t, issueAt, storedIssue.UpdatedAt)

	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, saveIssueReport(ctx, tx, Issue{ID: "mass-t1-i1", TopicID: "mass-t1"}, "$.r", "mass-t1-i1-r1", "d"))
	require.NoError(t, tx.Commit())
	var next string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT updated_at FROM issues WHERE id='mass-t1-i1'").Scan(&next))
	require.Greater(t, next, issueAt)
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
	topicID, err := store.newTopic(ctx, tx, "topic", "", NewTopic{Title: "Topic", Workspace: t.TempDir()}, createdAt.Format(utcTimestamp))
	require.NoError(t, err)
	topic, err := readTopic(ctx, tx, topicID)
	require.NoError(t, err)
	require.Equal(t, topic.CreatedAt, topic.UpdatedAt)
	binding, err := readBindingByID(ctx, tx, topic.SessionBindingID)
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

	topicResponse, err := store.updateMCPTopic(ctx, binding, []byte(`{"operationId":"rename","expectedRevision":1,"title":"Renamed"}`))
	require.NoError(t, err)
	var topicReceipt Topic
	require.NoError(t, json.Unmarshal(topicResponse.(json.RawMessage), &topicReceipt))
	require.Equal(t, createdAt.Add(time.Nanosecond).Format(utcTimestamp), topicReceipt.UpdatedAt)
	require.Equal(t, topicReceipt.UpdatedAt, readTimestamp("topics", topicID))

	input, err := json.Marshal(CreateIssueRequest{
		OperationID: "create", Title: "Issue", Goal: "Verify the result",
		Template: store.config.Sessions.Issue.Templates[0].Name, Start: true,
	})
	require.NoError(t, err)
	issueResponse, err := store.workCommand(ctx, binding, "create_issue", input)
	require.NoError(t, err)
	var issueReceipt WorkReceipt
	require.NoError(t, json.Unmarshal(issueResponse, &issueReceipt))
	issueID := issueReceipt.Issue.ID
	require.Equal(t, createdAt.Add(2*time.Nanosecond).Format(utcTimestamp), issueReceipt.Issue.UpdatedAt)
	require.Equal(t, issueReceipt.Issue.UpdatedAt, readTimestamp("issues", issueID))

	reportInput := []byte(`{"operationId":"report","kind":"progress","summary":"private report summary","goalRevision":1}`)
	reportResponse, err := store.submitIssueReport(ctx, *issueReceipt.SessionBinding, reportInput)
	require.NoError(t, err)
	var report Report
	require.NoError(t, json.Unmarshal(reportResponse, &report))
	reportAt := readTimestamp("issues", issueID)
	require.Equal(t, createdAt.Add(3*time.Nanosecond).Format(utcTimestamp), reportAt)
	replayedReport, err := store.submitIssueReport(ctx, *issueReceipt.SessionBinding, reportInput)
	require.NoError(t, err)
	require.JSONEq(t, string(reportResponse), string(replayedReport))
	require.Equal(t, reportAt, readTimestamp("issues", issueID))
	status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/issues/"+issueID+"?view=sync")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var issueSync issueSyncProjection
	require.NoError(t, json.Unmarshal(body, &issueSync))
	require.Equal(t, reportAt, issueSync.UpdatedAt)
	require.Equal(t, &issueSyncReport{Kind: report.Kind, CreatedAt: report.CreatedAt}, issueSync.LatestReport)
	require.NotContains(t, string(body), "private report summary")
}

func TestChangeListCursorAndTopicRange(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.db.ExecContext(t.Context(), `
INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','2026-07-01T00:00:00.000000000Z','{"id":"mass-t1","title":"Old"}','t1',''),
 (2,'2026-06-01T00:00:00.000000000Z','2026-07-02T00:00:00.000000000Z','{"id":"mass-t2","title":"New"}','t2','');
INSERT INTO issues(topic_id,number,created_at,updated_at,body,creation_key,creation_digest) VALUES
 ('mass-t1',1,'2026-02-01T00:00:00.000000000Z','2026-07-03T00:00:00.000000000Z','{"id":"mass-t1-i1","topicId":"mass-t1","title":"Old issue","status":"active"}','i1',''),
 ('mass-t2',1,'2026-06-02T00:00:00.000000000Z','2026-07-04T00:00:00.000000000Z','{"id":"mass-t2-i1","topicId":"mass-t2","title":"New issue","status":"active"}','i2','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/topics?updatedSince=2026-06-30T00:00:00Z&limit=1")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var first Page
	require.NoError(t, json.Unmarshal(body, &first))
	require.Len(t, first.Items, 1)
	require.Contains(t, string(first.Items[0]), `"id":"mass-t1"`)
	require.Equal(t, "2026-07-02T00:00:00.000000000Z", first.UpdatedThrough)
	require.NotEmpty(t, first.NextCursor)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/topics?updatedSince=2026-07-01T00:00:00Z&limit=1&cursor="+url.QueryEscape(first.NextCursor))
	require.Equal(t, http.StatusBadRequest, status, "%s", body)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/topics?updatedSince=2026-06-30T00:00:00Z&limit=1&cursor="+url.QueryEscape(first.NextCursor))
	require.Equal(t, http.StatusOK, status, "%s", body)
	var second Page
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, second.Items, 1)
	require.Contains(t, string(second.Items[0]), `"id":"mass-t2"`)
	require.Equal(t, "2026-07-02T00:00:00.000000000Z", second.UpdatedThrough)
	require.Empty(t, second.NextCursor)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet,
		"/apis/core/v1/issues?updatedSince=2026-07-01T00:00:00Z&topicCreatedAtFrom=2026-05-01T00:00:00Z")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var issues Page
	require.NoError(t, json.Unmarshal(body, &issues))
	require.Len(t, issues.Items, 1)
	require.Contains(t, string(issues.Items[0]), `"id":"mass-t2-i1"`)
	require.Equal(t, "2026-07-04T00:00:00.000000000Z", issues.UpdatedThrough)
}

func TestChangeListDefersRowsUpdatedDuringPagination(t *testing.T) {
	server, httpServer := startCoreResourceFixture(t)
	store, ctx := server.store, t.Context()
	_, err := store.db.ExecContext(ctx, `
INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','2026-02-01T00:00:00.000000000Z','{"id":"mass-t1"}','t1',''),
 (2,'2026-01-01T00:00:00.000000000Z','2026-02-01T00:00:00.000000000Z','{"id":"mass-t2"}','t2',''),
 (3,'2026-01-01T00:00:00.000000000Z','2026-02-02T00:00:00.000000000Z','{"id":"mass-t3"}','t3','');`)
	require.NoError(t, err)
	readPage := func(since, cursor string) Page {
		t.Helper()
		query := url.Values{"updatedSince": {since}, "limit": {"1"}, "cursor": {cursor}}
		status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, "/apis/core/v1/topics?"+query.Encode())
		require.Equal(t, http.StatusOK, status, "%s", body)
		var page Page
		require.NoError(t, json.Unmarshal(body, &page))
		return page
	}
	const since = "2026-01-31T00:00:00Z"
	first := readPage(since, "")
	require.Len(t, first.Items, 1)
	require.JSONEq(t, `{"id":"mass-t1"}`, string(first.Items[0]))
	require.NotEmpty(t, first.NextCursor)

	topic := Topic{ID: "mass-t3", Title: "Updated"}
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, saveTopic(ctx, tx, &topic))
	require.NoError(t, tx.Commit())
	require.Greater(t, topic.UpdatedAt, first.UpdatedThrough)

	second := readPage(since, first.NextCursor)
	require.Len(t, second.Items, 1)
	require.JSONEq(t, `{"id":"mass-t2"}`, string(second.Items[0]))
	require.Equal(t, first.UpdatedThrough, second.UpdatedThrough)
	require.Empty(t, second.NextCursor)

	nextRound := readPage(second.UpdatedThrough, "")
	require.Len(t, nextRound.Items, 1)
	var updated Topic
	require.NoError(t, json.Unmarshal(nextRound.Items[0], &updated))
	require.Equal(t, topic.ID, updated.ID)
	require.Equal(t, topic.Title, updated.Title)
	require.Equal(t, topic.UpdatedAt, nextRound.UpdatedThrough)
}

func TestIssueSyncProjection(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.db.ExecContext(t.Context(), `
INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{}','t','');
INSERT INTO issues(topic_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-t1',1,'2026-01-02T00:00:00.000000000Z','2026-01-03T00:00:00.000000000Z',
 '{"id":"mass-t1-i1","topicId":"mass-t1","title":"Issue","goal":"Do the work","status":"blocked","blockers":[{"id":"b1","kind":"human","reason":"Need region 1"},{"id":"b2","kind":"human","reason":"Need region 2"},{"id":"b3","kind":"human","reason":"Need region 3"},{"id":"b4","kind":"human","reason":"Need region 4"},{"id":"b5","kind":"human","reason":"Need region 5"},{"id":"b6","kind":"human","reason":"Need region 6"}],"reports":[{"kind":"progress","createdAt":"2026-01-02T12:00:00Z","summary":"Verified staging","sessionBindingId":"b","goalRevision":1,"historical":false}],"currentSessionBindingId":"b","goalRevision":1}','i','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/issues/mass-t1-i1?view=sync&includeSummaries=true")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var issue issueSyncProjection
	require.NoError(t, json.Unmarshal(body, &issue))
	require.Equal(t, 6, issue.BlockerCount)
	require.Len(t, issue.Blockers, 5)
	require.Equal(t, "Need region 1", issue.Blockers[0].Reason)
	require.Equal(t, "Need region 5", issue.Blockers[4].Reason)
	require.Equal(t, "progress", issue.LatestReport.Kind)
	require.Equal(t, "Verified staging", issue.LatestReport.Summary)
}

func TestIssueSyncProjectionDropsInactiveReport(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.db.ExecContext(t.Context(), `
INSERT INTO topics(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','{}','t','');
INSERT INTO issues(topic_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-t1',1,'2026-01-02T00:00:00.000000000Z','2026-01-03T00:00:00.000000000Z',
 '{"id":"mass-t1-i1","topicId":"mass-t1","title":"Issue","goal":"Do the work","status":"active","reports":[{"kind":"ready","createdAt":"2026-01-02T12:00:00Z","summary":"Old result","sessionBindingId":"binding-old","goalRevision":1,"historical":false}],"currentSessionBindingId":"binding-new","goalRevision":2}','i','');`)
	require.NoError(t, err)

	status, _, body := resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/issues/mass-t1-i1?view=sync")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var issue issueSyncProjection
	require.NoError(t, json.Unmarshal(body, &issue))
	require.Nil(t, issue.LatestReport)
	require.NotContains(t, string(body), "Do the work")
	require.NotContains(t, string(body), "Old result")
	require.NotContains(t, string(body), "blockers")

	_, err = s.store.db.ExecContext(t.Context(), `UPDATE issues SET body=json_set(body,
 '$.currentSessionBindingId','binding-old','$.goalRevision',1) WHERE id='mass-t1-i1'`)
	require.NoError(t, err)
	status, _, body = resourceRequest(t, server.URL, http.MethodGet, "/apis/core/v1/issues/mass-t1-i1?view=sync&includeSummaries=true")
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.NoError(t, json.Unmarshal(body, &issue))
	require.Equal(t, "ready", issue.LatestReport.Kind)
	require.Equal(t, "Old result", issue.LatestReport.Summary)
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
DROP INDEX topics_updated_at;
DROP INDEX issues_updated_at;
ALTER TABLE topics DROP COLUMN updated_at;
ALTER TABLE issues DROP COLUMN updated_at;
ALTER TABLE topics DROP COLUMN meta;
ALTER TABLE issues DROP COLUMN meta;
PRAGMA user_version=30;
INSERT INTO topics(seq,created_at,body,creation_key,creation_digest) VALUES
 (1,'2026-01-01T00:00:00.000000000Z','{"title":"Preferred","updatedAt":"2026-03-01T00:00:00.000000000Z"}','legacy-1',''),
 (2,'2026-01-01T00:00:00.000000000Z','{"title":"Fallback"}','legacy-2','');
INSERT INTO issues(topic_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-t1',1,'2026-01-01T00:00:00.000000000Z','{"id":"mass-t1-i1","updatedAt":"2026-02-01T00:00:00.000000000Z"}','legacy-issue','');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err = OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var version int
	require.NoError(t, store.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, schemaVersion, version)
	rows, err := store.db.QueryContext(t.Context(), `
SELECT id,updated_at,coalesce(json_extract(body,'$.updatedAt'),'') FROM topics
UNION ALL
SELECT id,updated_at,coalesce(json_extract(body,'$.updatedAt'),'') FROM issues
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
		"2026-03-01T00:00:00.000000000Z",
		"2026-03-01T00:00:00.000000001Z",
		"2026-03-01T00:00:00.000000002Z",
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
