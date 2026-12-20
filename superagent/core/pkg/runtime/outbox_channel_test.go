package core

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func TestOutboxDeliveryQueryPlan(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(t.Context(), testStoreConfig(t), coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	db := store.database()
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}

	const due = "2026-01-02T00:00:00.000000000Z"
	exec(`DROP INDEX outbox_delivery_pending; DROP INDEX outbox_delivery_retry;
 INSERT INTO threads(id,source,native_id,created_at,last_message_at)
 VALUES('test','dws','test','','');
 INSERT INTO trigger_messages(source,account_id,native_id,thread_id,accepted_at,canonical,body)
 VALUES('dws','mine','first','test','','{}','{}'),('dws','other','second','test','','{}','{}');
 WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<140000)
 INSERT INTO outbox(author_kind,author_id,id,message_id,content,status,receipt)
 SELECT 'router','router','bulk-'||i,
 CASE WHEN i<=120000 THEN 'mass-m1' ELSE 'mass-m2' END,
 '{"type":"markdown","data":{"text":"bulk"}}',
 CASE WHEN i<=100000 THEN 'sent' WHEN i<=120000 OR i>130000 THEN 'failed' ELSE 'pending' END,
 CASE WHEN i BETWEEN 100001 AND 110000 THEN '{"errorCode":"permanent"}'
      WHEN i BETWEEN 110001 AND 120000 THEN '{"retryAt":"2026-01-03T00:00:00.000000000Z"}'
      WHEN i>130000 THEN '{"retryAt":"2026-01-01T00:00:00.000000000Z"}' END
 FROM n;
 INSERT INTO outbox(author_kind,author_id,id,message_id,content,status,receipt)
 VALUES('router','router','due-1','mass-m1','{}','failed','{"retryAt":"2026-01-01T00:00:00.000000000Z"}'),
       ('router','router','pending','mass-m1','{}','pending',NULL),
       ('router','router','due-2','mass-m1','{}','failed','{"retryAt":"` + due + `"}');
 ANALYZE;`)

	plan := func(name, query string, args ...any) string {
		t.Helper()
		rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var steps []string
		for rows.Next() {
			var node, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&node, &parent, &unused, &detail))
			steps = append(steps, detail)
		}
		require.NoError(t, rows.Err())
		text := strings.Join(steps, "\n")
		t.Logf("%s:\n%s", name, text)
		return text
	}
	const upper = 140003
	const legacy = `SELECT ` + channelOutboxProjection + `,printf('%020d',outbox.seq),id
 FROM (SELECT rowid AS seq,* FROM outbox) AS outbox
 WHERE seq<=?` + channelOutboxScope + ` AND (outbox.status='pending'
 OR (outbox.status='failed' AND json_extract(outbox.receipt,'$.retryAt')<=?))
 ORDER BY printf('%020d',outbox.seq) ASC,id ASC LIMIT ?`

	var sqliteVersion string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&sqliteVersion))
	t.Logf("driver modernc.org/sqlite, SQLite %s, %d outbox rows", sqliteVersion, upper)
	require.Contains(t, plan("legacy delivery", legacy, upper, "dws", "missing", due, 3), "SEARCH outbox USING INTEGER PRIMARY KEY (rowid<?)")
	require.Contains(t, plan("delivery high-water mark", "SELECT COALESCE(MAX(rowid),0) FROM outbox"), "SEARCH outbox")
	run := func(name, query string, args ...any) []string {
		t.Helper()
		start := time.Now()
		rows, err := db.QueryContext(ctx, query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var body, at, id string
			require.NoError(t, rows.Scan(&body, &at, &id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		t.Logf("%s returned %d rows in %s", name, len(ids), time.Since(start))
		return ids
	}
	require.Empty(t, run("legacy no match", legacy, upper, "dws", "missing", due, 3))
	require.Equal(t, []string{"due-1", "pending", "due-2"}, run("legacy matches", legacy, upper, "dws", "mine", due, 3))

	exec(storage.OutboxDeliveryIndexes)
	check := func(name string) {
		t.Helper()
		args := []any{0, upper, "dws", "missing", 3, due, 0, upper, "dws", "missing", 3, 3}
		candidatePlan := plan(name, outboxDeliveryPage, args...)
		require.Contains(t, candidatePlan, "SEARCH outbox USING INDEX outbox_delivery_pending (status=? AND rowid>? AND rowid<?)")
		require.Contains(t, candidatePlan, "SEARCH outbox USING INDEX outbox_delivery_retry (<expr><?)")
		require.Contains(t, candidatePlan, "SEARCH outbox USING INTEGER PRIMARY KEY (rowid=?)")
		require.NotContains(t, candidatePlan, "SEARCH outbox USING INTEGER PRIMARY KEY (rowid<?)")
		require.NotContains(t, candidatePlan, "SCAN outbox")
		require.Empty(t, run(name+" no match", outboxDeliveryPage, args...))
	}
	check("startup indexes")
	exec("ANALYZE")
	check("analyzed startup indexes")

	require.Equal(t, []string{"due-1", "pending", "due-2"}, run("delivery matches", outboxDeliveryPage,
		0, upper, "dws", "mine", 3, due, 0, upper, "dws", "mine", 3, 3))
	require.Equal(t, []string{"pending"}, run("delivery continuation with upper bound", outboxDeliveryPage,
		140001, 140002, "dws", "mine", 3, due, 140001, 140002, "dws", "mine", 3, 3))
}
