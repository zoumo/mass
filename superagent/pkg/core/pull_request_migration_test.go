package core

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPullRequestMigrationRollsBackAtStorageMaxPages(t *testing.T) {
	config := testStoreConfig(t)
	ctx := t.Context()
	require.NoError(t, os.MkdirAll(config.DataDir, 0o700))
	path := filepath.Join(config.DataDir, "core.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	// The base tables include the change timestamp columns added after v29.
	// Remove them before seeding the legacy rows and recording the database identity.
	_, err = db.ExecContext(ctx, schema+baseQueryIndexes+reportEventIndexes+fmt.Sprintf(`
 ALTER TABLE topics DROP COLUMN updated_at;
 ALTER TABLE issues DROP COLUMN updated_at;
 PRAGMA application_id=%d;
 PRAGMA user_version=29;
 PRAGMA journal_mode=WAL;`, applicationID))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
 INSERT INTO topics(created_at,body,creation_key,creation_digest) VALUES('created','{"id":"mass-t1","unrelated":7}','topic','fixture');
 WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<500),
 urls AS (SELECT n,'https://review.example/'||printf('%0500d',n) AS url FROM numbers)
 INSERT INTO threads(id,source,native_id,created_at,last_message_at,subscriptions)
 SELECT url,'',url,'created','',json_array(json_object('id','sub-'||n,'topicId','mass-t1','threadId',url,'createdAt','created'))
 FROM urls;
 INSERT INTO issues(topic_id,number,created_at,body,creation_key,creation_digest)
 SELECT 'mass-t1',1,'created',json_object('id','mass-t1-i1','reports',json_array(),'pullRequests',
 json_group_array(json_object('id','pr-'||seq,'topicId','mass-t1','issueId','mass-t1-i1',
 'canonicalUrl',id,'threadId',id,'subscriptionId','sub-'||seq,'sequence',seq,'createdAt','created') ORDER BY seq DESC)),
 'issue','fixture' FROM threads;
 CREATE VIEW work_pull_requests AS SELECT p.value AS body FROM issues,json_each(issues.body,'$.pullRequests') p;
 VACUUM;
 PRAGMA wal_checkpoint(TRUNCATE);`)
	require.NoError(t, err)
	var originalIssue string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT body FROM issues WHERE id='mass-t1-i1'").Scan(&originalIssue))
	var pages int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages))
	config.StorageMaxPages = pages

	_, err = OpenStore(t.Context(), config, TelemetryOptions{})
	require.ErrorContains(t, err, "unavailable")
	var version, views, app, laterColumns int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	require.Equal(t, 29, version)
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app))
	require.Equal(t, applicationID, app)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name='work_pull_requests'").Scan(&views))
	require.Equal(t, 1, views)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM pragma_table_info('topics') WHERE name IN ('updated_at','meta')) +
 (SELECT count(*) FROM pragma_table_info('issues') WHERE name IN ('updated_at','meta'))`).Scan(&laterColumns))
	require.Zero(t, laterColumns, "schema 29 has no updated_at or meta columns")
	var issue, topic string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT body FROM issues WHERE id='mass-t1-i1'").Scan(&issue))
	require.Equal(t, originalIssue, issue)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT body FROM topics WHERE id='mass-t1'").Scan(&topic))
	require.JSONEq(t, `{"id":"mass-t1","unrelated":7}`, topic)

	config.StorageMaxPages = 0
	start := time.Now()
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var grown int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&grown))
	require.Greater(t, grown, pages)
	t.Logf("500 Issue-only links migrated in %s, page count %d to %d", time.Since(start), pages, grown)
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(file)
		require.NoError(t, err)
		t.Logf("%s: %d bytes after migration", filepath.Base(file), info.Size())
	}
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	require.Equal(t, schemaVersion, version)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name='work_pull_requests'").Scan(&views))
	require.Zero(t, views)
	var issueUpdatedAt, issueMeta, topicMeta string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT body,updated_at,meta FROM issues WHERE id='mass-t1-i1'").Scan(&issue, &issueUpdatedAt, &issueMeta))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT meta FROM topics WHERE id='mass-t1'").Scan(&topicMeta))
	require.Equal(t, "{}", issueMeta)
	require.Equal(t, "{}", topicMeta)
	require.JSONEq(t, fmt.Sprintf(`{"id":"mass-t1-i1","reports":[],"updatedAt":%q}`, issueUpdatedAt), issue)
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	loaded, err := readTopic(ctx, tx, "mass-t1")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.Len(t, loaded.PullRequests, 500)
	for i, link := range loaded.PullRequests {
		require.Equal(t, fmt.Sprintf("pr-%d", i+1), link.ID)
	}
	_, err = store.Get(ctx, "pull-requests", "pr-1")
	require.ErrorContains(t, err, "not_found")
	_, err = store.List(ctx, "pull-requests", "", "", 1)
	require.ErrorContains(t, err, "not_found")
}
