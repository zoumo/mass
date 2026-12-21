package scheduledtask

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/predicate"
	"github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type Record struct {
	ScheduledTask
	Seq       int64
	Anchor    time.Time
	DeletedAt *string
}

func Read(ctx context.Context, tasks *coreent.ScheduledTaskClient, filters ...predicate.ScheduledTask) (Record, error) {
	var task Record
	row, err := tasks.Query().Where(filters...).Select(scheduledtask.FieldBody, scheduledtask.FieldScheduleAnchor).Only(ctx)
	if coreent.IsNotFound(err) {
		return task, model.Problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return task, storageError()
	}
	if err := json.Unmarshal(row.Body, &task.ScheduledTask); err != nil {
		return task, storageError()
	}
	task.Anchor, err = time.Parse(model.UTCTimestamp, row.ScheduleAnchor)
	if err != nil {
		return task, storageError()
	}
	task.Seq = row.ID
	return task, nil
}

func (t *Record) Save(ctx context.Context, tasks *coreent.ScheduledTaskClient) error {
	body, err := json.Marshal(t.ScheduledTask)
	if err != nil {
		return storageError()
	}
	updated, err := tasks.Update().Where(scheduledtask.IDEQ(t.Seq)).
		SetScheduleAnchor(t.Anchor.Format(model.UTCTimestamp)).SetBody(body).SetNillableDeletedAt(t.DeletedAt).Save(ctx)
	if err != nil || updated != 1 {
		return storageError()
	}
	return nil
}

func (t *Record) SaveRevision(ctx context.Context, tx *sql.Tx, tasks *coreent.ScheduledTaskClient, saveRevision func(context.Context, *sql.Tx, string, int) error) error {
	if err := t.Save(ctx, tasks); err != nil {
		return err
	}
	return saveRevision(ctx, tx, t.ID, t.Revision)
}

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

func (t *Record) Apply(changes ScheduledTaskChanges, at time.Time) error {
	if changes.Schedule == nil && changes.Content == nil && changes.Status == nil {
		return model.Problem("invalid_argument", "provide a schedule, content or status change")
	}
	previousStatus := t.Status
	if changes.Status != nil {
		switch *changes.Status {
		case Active, Paused:
			t.Status = *changes.Status
		default:
			return model.Problem("invalid_argument", "status must be active or paused")
		}
	}
	if changes.Content != nil {
		t.Content = *changes.Content
	}
	if changes.Schedule != nil {
		t.Schedule, t.Anchor = *changes.Schedule, at
	}
	if changes.Schedule != nil || previousStatus != t.Status && t.Status == Active {
		next, err := t.Schedule.Next(t.Anchor, at)
		if err != nil {
			return err
		}
		if previousStatus == Paused && changes.Schedule == nil && t.Schedule.Type == "once" && next.Before(at) {
			t.Status = Completed
		}
		t.NextRunAt = next.UTC().Format(model.UTCTimestamp)
	}
	if t.Status != Active {
		t.NextRunAt = ""
	}
	t.Revision++
	t.UpdatedAt = at.Format(model.UTCTimestamp)
	return nil
}

func (t *Record) End(at time.Time) {
	t.Status, t.NextRunAt, t.UpdatedAt = Completed, "", at.UTC().Format(model.UTCTimestamp)
}

func (t *Record) Advance(ctx context.Context, tasks *coreent.ScheduledTaskClient, after, at time.Time) error {
	if t.Schedule.Type == "once" {
		t.End(at)
	} else {
		next, err := t.Schedule.Next(t.Anchor, after)
		switch {
		case errors.Is(err, ErrScheduleExhausted):
			t.End(at)
		case err != nil:
			return err
		default:
			t.NextRunAt, t.UpdatedAt = next.UTC().Format(model.UTCTimestamp), at.UTC().Format(model.UTCTimestamp)
		}
	}
	return t.Save(ctx, tasks)
}
