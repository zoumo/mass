package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/predicate"
	entscheduledtask "github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	scheduledtask "github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	"time"
)

func validateScheduledContent(content []events.ContentBlock) error {
	if err := (runtime.Input{Content: content}).Validate(); err != nil {
		return model.Problem("invalid_argument", err.Error())
	}
	return nil
}

func createScheduledTask(r scheduledtask.CreateRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		scope := b.ID
		if b.Role == "operator" {
			scope = b.Role
		}
		key := creationKey("scheduled-task", scope, r.OperationID)
		digest := creationDigest(r)
		tasks := storage.EntClientForTx(tx).ScheduledTask
		existing, err := tasks.Query().Where(entscheduledtask.CreationKeyEQ(key)).
			Select(entscheduledtask.FieldCreationDigest, entscheduledtask.FieldBody).Only(ctx)
		switch {
		case err == nil:
			if existing.CreationDigest != digest {
				return nil, model.Problem("conflict", "operationId has different creation parameters")
			}
			var task scheduledtask.ScheduledTask
			if err := json.Unmarshal(existing.Body, &task); err != nil {
				return nil, storageError()
			}
			return task, nil
		case !coreent.IsNotFound(err):
			return nil, storageError()
		}
		if err := validateScheduledContent(r.Content); err != nil {
			return nil, err
		}
		at := time.Now().UTC()
		next, err := r.Schedule.Next(at, at)
		if err != nil {
			return nil, err
		}
		task := scheduledtask.Record{
			Schedule: r.Schedule, Content: r.Content, Status: scheduledtask.Active,
			NextRunAt: next.UTC().Format(utcTimestamp), Revision: 1,
			CreatedAt: at.Format(utcTimestamp), UpdatedAt: at.Format(utcTimestamp),
			Anchor: at,
		}
		if b.Role != "operator" {
			issue, err := currentIssue(ctx, tx, b)
			if err != nil {
				return nil, err
			}
			task.Owner = &scheduledtask.Owner{Type: "issue", ID: issue.ID}
		}
		body, err := json.Marshal(task.ScheduledTask)
		if err != nil {
			return nil, storageError()
		}
		create := tasks.Create().SetCreatedAt(task.CreatedAt).
			SetScheduleAnchor(task.CreatedAt).SetBody(body).SetCreationKey(key).SetCreationDigest(digest)
		if task.Owner != nil {
			create.SetOwnerType(entscheduledtask.OwnerTypeIssue).SetOwnerID(task.Owner.ID)
		}
		row, err := create.Save(ctx)
		if err != nil {
			return nil, storageError()
		}
		// Ent gets the SQLite sequence from INSERT. Read the generated public ID
		// before persisting it in the task body and saving its revision trace.
		stored, err := tasks.Query().Where(entscheduledtask.IDEQ(row.ID)).Select(entscheduledtask.FieldBusinessID).Only(ctx)
		if err != nil || stored.BusinessID == "" {
			return nil, storageError()
		}
		task.Seq, task.ID = row.ID, stored.BusinessID
		return task.ScheduledTask, task.SaveRevision(ctx, tx, tasks, func(ctx context.Context, tx *sql.Tx, id string, revision int) error {
			return scheduledTaskRevision.save(ctx, tx, id, revision)
		})
	}
}

func scheduledTaskForChange(ctx context.Context, tasks *coreent.ScheduledTaskClient, b SessionBinding, r scheduledtask.Revision) (scheduledtask.Record, error) {
	if r.ScheduledTaskID == "" {
		return scheduledtask.Record{}, model.Problem("invalid_argument", "scheduledTaskId is required")
	}
	filters := []predicate.ScheduledTask{entscheduledtask.BusinessIDEQ(r.ScheduledTaskID), entscheduledtask.DeletedAtIsNil()}
	if b.Role == "operator" {
		filters = append(filters, entscheduledtask.OwnerTypeIsNil())
	} else {
		filters = append(filters, entscheduledtask.OwnerTypeEQ(entscheduledtask.OwnerTypeIssue), entscheduledtask.OwnerIDEQ(b.OwnerID))
	}
	task, err := scheduledtask.Read(ctx, tasks, filters...)
	if err != nil {
		return task, err
	}
	return task, checkRevision(task.ID, r.ExpectedRevision, task.Revision)
}

func updateScheduledTask(r scheduledtask.UpdateRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		tasks := storage.EntClientForTx(tx).ScheduledTask
		task, err := scheduledTaskForChange(ctx, tasks, b, r.Revision)
		if err != nil {
			return nil, err
		}
		if task.Status == scheduledtask.Completed {
			return nil, model.Problem("failed_precondition", "completed ScheduledTask cannot be updated")
		}
		if err := task.Apply(r.Changes, time.Now().UTC()); err != nil {
			return nil, err
		}
		return task.ScheduledTask, task.SaveRevision(ctx, tx, tasks, func(ctx context.Context, tx *sql.Tx, id string, revision int) error {
			return scheduledTaskRevision.save(ctx, tx, id, revision)
		})
	}
}

func deleteScheduledTask(r scheduledtask.Revision) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		tasks := storage.EntClientForTx(tx).ScheduledTask
		task, err := scheduledTaskForChange(ctx, tasks, b, r)
		if err != nil {
			return nil, err
		}
		task.End(time.Now().UTC())
		task.Revision++
		task.DeletedAt = &task.UpdatedAt
		return map[string]string{"scheduledTaskId": task.ID}, task.SaveRevision(ctx, tx, tasks, func(ctx context.Context, tx *sql.Tx, id string, revision int) error {
			return scheduledTaskRevision.save(ctx, tx, id, revision)
		})
	}
}

func (s *Store) scheduledTaskExists(ctx context.Context, id string) (bool, error) {
	exists, err := s.entities.ScheduledTask.Query().Where(entscheduledtask.BusinessIDEQ(id)).Exist(ctx)
	if err != nil {
		return false, storageError()
	}
	return exists, nil
}
