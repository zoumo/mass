package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func TestScheduledTaskScanRetriesFailedPageAfterFiringTail(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	db := store.database()
	cutoff := time.Now().UTC().Add(-time.Minute)
	at := cutoff.Format(model.UTCTimestamp)
	_, err = db.ExecContext(ctx, `WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<129)
 INSERT INTO scheduled_tasks(created_at,schedule_anchor,creation_key,creation_digest,body)
 SELECT ?,?,n,'digest',json_object('id','mass-st'||n,'status','active','revision',1,
 'content',json('[{"type":"text","text":"Check again."}]'),
 'schedule',json_object('type','once','runAt',?), 'nextRunAt',?) FROM ids`, at, at, at, at)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_first_page BEFORE UPDATE ON scheduled_tasks
 WHEN OLD.seq<=128 BEGIN SELECT RAISE(ABORT,'failed advance'); END`)
	require.NoError(t, err)
	require.Error(t, store.fireDueScheduledTasks(ctx, cutoff))
	var count int
	var task string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*),min(scheduled_task_id) FROM trigger_messages").Scan(&count, &task))
	require.Equal(t, 1, count)
	require.Equal(t, "mass-st129", task)

	_, err = db.ExecContext(ctx, "DROP TRIGGER fail_first_page")
	require.NoError(t, err)
	require.NoError(t, store.fireDueScheduledTasks(ctx, cutoff))
	var distinct int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*),count(DISTINCT scheduled_task_id) FROM trigger_messages").Scan(&count, &distinct))
	require.Equal(t, 129, count)
	require.Equal(t, 129, distinct)
}
