package scheduledtask

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/predicate"
	entscheduledtask "github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type (
	Binding  struct{ ID, Role, OwnerID string }
	Mutation func(context.Context, *sql.Tx, Binding) (any, error)
)

type MutationDependencies struct {
	CreationKey    func(prefix, scope, operation string) string
	CreationDigest func(any) string
	CurrentIssueID func(context.Context, *sql.Tx, Binding) (string, error)
	CheckRevision  func(id string, expected, current int) error
	SaveRevision   func(context.Context, *sql.Tx, string, int) error
}

func CreateMutation(r CreateScheduledTaskRequest, d MutationDependencies) Mutation {
	return func(ctx context.Context, tx *sql.Tx, b Binding) (any, error) {
		scope := b.ID
		if b.Role == "operator" {
			scope = b.Role
		}
		key, digest := d.CreationKey("scheduled-task", scope, r.OperationID), d.CreationDigest(r)
		tasks := storage.EntClientForTx(tx).ScheduledTask
		existing, err := tasks.Query().Where(entscheduledtask.CreationKeyEQ(key)).Select(entscheduledtask.FieldCreationDigest, entscheduledtask.FieldBody).Only(ctx)
		switch {
		case err == nil:
			if existing.CreationDigest != digest {
				return nil, model.Problem("conflict", "operationId has different creation parameters")
			}
			var task ScheduledTask
			if err := json.Unmarshal(existing.Body, &task); err != nil {
				return nil, storageError()
			}
			return task, nil
		case !coreent.IsNotFound(err):
			return nil, storageError()
		}
		if err := validateContent(r.Content); err != nil {
			return nil, err
		}
		at := time.Now().UTC()
		next, err := r.Schedule.Next(at, at)
		if err != nil {
			return nil, err
		}
		task := Record{Schedule: r.Schedule, Content: r.Content, Status: Active, NextRunAt: next.UTC().Format(model.UTCTimestamp), Revision: 1, CreatedAt: at.Format(model.UTCTimestamp), UpdatedAt: at.Format(model.UTCTimestamp), Anchor: at}
		if b.Role != "operator" {
			id, err := d.CurrentIssueID(ctx, tx, b)
			if err != nil {
				return nil, err
			}
			task.Owner = &ScheduledTaskOwner{Type: "issue", ID: id}
		}
		body, err := json.Marshal(task.ScheduledTask)
		if err != nil {
			return nil, storageError()
		}
		create := tasks.Create().SetCreatedAt(task.CreatedAt).SetScheduleAnchor(task.CreatedAt).SetBody(body).SetCreationKey(key).SetCreationDigest(digest)
		if task.Owner != nil {
			create.SetOwnerType(entscheduledtask.OwnerTypeIssue).SetOwnerID(task.Owner.ID)
		}
		row, err := create.Save(ctx)
		if err != nil {
			return nil, storageError()
		}
		stored, err := tasks.Query().Where(entscheduledtask.IDEQ(row.ID)).Select(entscheduledtask.FieldBusinessID).Only(ctx)
		if err != nil || stored.BusinessID == "" {
			return nil, storageError()
		}
		task.Seq, task.ID = row.ID, stored.BusinessID
		return task.ScheduledTask, task.SaveRevision(ctx, tx, tasks, d.SaveRevision)
	}
}

func UpdateMutation(r UpdateScheduledTaskRequest, d MutationDependencies) Mutation {
	return func(ctx context.Context, tx *sql.Tx, b Binding) (any, error) {
		tasks := storage.EntClientForTx(tx).ScheduledTask
		task, err := readForChange(ctx, tasks, b, r.ScheduledTaskRevision, d.CheckRevision)
		if err != nil {
			return nil, err
		}
		if task.Status == Completed {
			return nil, model.Problem("failed_precondition", "completed ScheduledTask cannot be updated")
		}
		if err := task.Apply(r.ScheduledTaskChanges, time.Now().UTC()); err != nil {
			return nil, err
		}
		return task.ScheduledTask, task.SaveRevision(ctx, tx, tasks, d.SaveRevision)
	}
}

func DeleteMutation(r ScheduledTaskRevision, d MutationDependencies) Mutation {
	return func(ctx context.Context, tx *sql.Tx, b Binding) (any, error) {
		tasks := storage.EntClientForTx(tx).ScheduledTask
		task, err := readForChange(ctx, tasks, b, r, d.CheckRevision)
		if err != nil {
			return nil, err
		}
		task.End(time.Now().UTC())
		task.Revision++
		task.DeletedAt = &task.UpdatedAt
		return map[string]string{"scheduledTaskId": task.ID}, task.SaveRevision(ctx, tx, tasks, d.SaveRevision)
	}
}

func readForChange(ctx context.Context, tasks *coreent.ScheduledTaskClient, b Binding, r ScheduledTaskRevision, checkRevision func(string, int, int) error) (Record, error) {
	if r.ScheduledTaskID == "" {
		return Record{}, model.Problem("invalid_argument", "scheduledTaskId is required")
	}
	filters := []predicate.ScheduledTask{entscheduledtask.BusinessIDEQ(r.ScheduledTaskID), entscheduledtask.DeletedAtIsNil()}
	if b.Role == "operator" {
		filters = append(filters, entscheduledtask.OwnerTypeIsNil())
	} else {
		filters = append(filters, entscheduledtask.OwnerTypeEQ(entscheduledtask.OwnerTypeIssue), entscheduledtask.OwnerIDEQ(b.OwnerID))
	}
	task, err := Read(ctx, tasks, filters...)
	if err != nil {
		return task, err
	}
	return task, checkRevision(task.ID, r.ExpectedRevision, task.Revision)
}

func Exists(ctx context.Context, entities *coreent.Client, id string) (bool, error) {
	exists, err := entities.ScheduledTask.Query().Where(entscheduledtask.BusinessIDEQ(id)).Exist(ctx)
	if err != nil {
		return false, storageError()
	}
	return exists, nil
}

func validateContent(content []events.ContentBlock) error {
	if err := (runtime.Input{Content: content}).Validate(); err != nil {
		return model.Problem("invalid_argument", err.Error())
	}
	return nil
}
