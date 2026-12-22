package scheduledtask

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func dueFixture(t *testing.T) (*sql.DB, time.Time) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), storage.Schema)
	require.NoError(t, err)
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	_, err = db.ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<258)
 INSERT INTO scheduled_tasks(created_at,schedule_anchor,creation_key,creation_digest,body)
 SELECT ?,?,n,'digest',json_object('status','active','revision',1,'schedule',json_object('type','once','runAt',?),
 'nextRunAt',CASE WHEN n=258 THEN ? ELSE ? END) FROM ids`,
		cutoff.Format(model.UTCTimestamp), cutoff.Format(model.UTCTimestamp), cutoff.Format(model.UTCTimestamp),
		cutoff.Add(time.Nanosecond).Format(model.UTCTimestamp), cutoff.Format(model.UTCTimestamp))
	require.NoError(t, err)
	return db, cutoff
}

func TestScheduledTaskDuePage(t *testing.T) {
	db, cutoff := dueFixture(t)
	page, err := duePage(t.Context(), db, cutoff, DueTask{}, 258)
	require.NoError(t, err)
	if len(page) != 128 {
		t.Fatalf("first query returned %d candidates, want 128", len(page))
	}
}

func TestScheduledTaskScanDue(t *testing.T) {
	db, cutoff := dueFixture(t)
	ctx := t.Context()
	seen := 0
	err := ScanDue(ctx, db, cutoff, func(task DueTask) error {
		seen++
		require.Equal(t, fmt.Sprintf("mass-st%d", seen), task.ID)
		if seen == 1 {
			_, err := db.ExecContext(ctx, `INSERT INTO scheduled_tasks(created_at,schedule_anchor,creation_key,creation_digest,body)
 SELECT created_at,schedule_anchor,'new',creation_digest,body FROM scheduled_tasks WHERE seq=1`)
			return err
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 257, seen)

	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	seen = 0
	err = ScanDue(cancelled, db, cutoff, func(task DueTask) error {
		seen++
		require.Equal(t, "mass-st1", task.ID)
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, seen)
}

func TestScheduledTaskRecoverDuePages(t *testing.T) {
	db, cutoff := dueFixture(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, Recover(ctx, tx, cutoff.Add(time.Nanosecond)))
	var completed int
	var active string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM scheduled_tasks WHERE status='completed'`).Scan(&completed))
	require.Equal(t, 257, completed)
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT id FROM scheduled_tasks WHERE status='active'`).Scan(&active))
	require.Equal(t, "mass-st258", active)
}
