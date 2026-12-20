package scheduledtask

import (
	"context"
	"database/sql"
	"time"

	entscheduledtask "github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type DueTask struct {
	ID       string
	Revision int
	RunAt    string
}

func DueTasks(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, cutoff time.Time,
) ([]DueTask, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,body->>'$.revision',next_run_at FROM scheduled_tasks
 WHERE status='active' AND deleted_at IS NULL AND next_run_at<=? ORDER BY next_run_at,seq`, cutoff.UTC().Format(model.UTCTimestamp))
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	var result []DueTask
	for rows.Next() {
		var task DueTask
		if err := rows.Scan(&task.ID, &task.Revision, &task.RunAt); err != nil {
			return nil, storageError()
		}
		result = append(result, task)
	}
	if rows.Err() != nil {
		return nil, storageError()
	}
	return result, nil
}

func Recover(ctx context.Context, tx *sql.Tx, startedAt time.Time) error {
	missed, err := DueTasks(ctx, tx, startedAt.Add(-time.Nanosecond))
	if err != nil {
		return err
	}
	tasks := storage.EntClientForTx(tx).ScheduledTask
	for _, candidate := range missed {
		task, err := Read(ctx, tasks, entscheduledtask.BusinessIDEQ(candidate.ID))
		if err != nil {
			return err
		}
		if err := task.Advance(ctx, tasks, startedAt.Add(-time.Nanosecond), startedAt); err != nil {
			return err
		}
	}
	return nil
}
