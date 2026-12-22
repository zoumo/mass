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
	seq      int64
}

const duePageSize = 128

type dueReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ScanDue closes each page before visiting its tasks. New inserts wait for the next scan.
func ScanDue(ctx context.Context, db dueReader, cutoff time.Time, visit func(DueTask) error) error {
	var maxSeq int64
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM scheduled_tasks").Scan(&maxSeq); err != nil {
		return storageError()
	}
	var after DueTask
	for maxSeq > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := duePage(ctx, db, cutoff, after, maxSeq)
		if err != nil {
			return err
		}
		for _, candidate := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(candidate); err != nil {
				return err
			}
		}
		if len(page) < duePageSize {
			break
		}
		after = page[len(page)-1]
	}
	return ctx.Err()
}

func duePage(ctx context.Context, db dueReader, cutoff time.Time, after DueTask, maxSeq int64) ([]DueTask, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,body->>'$.revision',next_run_at,seq FROM scheduled_tasks
 WHERE status='active' AND deleted_at IS NULL AND next_run_at<=? AND seq<=?
 AND (next_run_at,seq)>(?,?) ORDER BY next_run_at,seq LIMIT ?`,
		cutoff.UTC().Format(model.UTCTimestamp), maxSeq, after.RunAt, after.seq, duePageSize)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	var result []DueTask
	for rows.Next() {
		if result == nil {
			result = make([]DueTask, 0, duePageSize)
		}
		var task DueTask
		if err := rows.Scan(&task.ID, &task.Revision, &task.RunAt, &task.seq); err != nil {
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
	cutoff := startedAt.Add(-time.Nanosecond)
	tasks := storage.EntClientForTx(tx).ScheduledTask
	return ScanDue(ctx, tx, cutoff, func(candidate DueTask) error {
		task, err := Read(ctx, tasks, entscheduledtask.BusinessIDEQ(candidate.ID))
		if err != nil {
			return err
		}
		return task.Advance(ctx, tasks, cutoff, startedAt)
	})
}
