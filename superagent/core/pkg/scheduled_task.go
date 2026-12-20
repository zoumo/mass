package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	"slices"
	"strings"
	"time"

	"github.com/zoumo/mass/internal/promptwire"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/predicate"
	"github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	scheduledtaskpkg "github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
)

const (
	scheduledTaskActive    = "active"
	scheduledTaskPaused    = "paused"
	scheduledTaskCompleted = "completed"
)

type ScheduledTaskOwner struct {
	Type string `json:"type" enum:"issue"`
	ID   string `json:"id"`
}

type ScheduledTask struct {
	ID        string                                 `json:"id"`
	Owner     *ScheduledTaskOwner                    `json:"owner,omitempty"`
	Schedule  scheduledtaskpkg.ScheduledTaskSchedule `json:"schedule"`
	Content   []events.ContentBlock                  `json:"content"`
	Status    string                                 `json:"status" enum:"active,paused,completed"`
	NextRunAt string                                 `json:"nextRunAt,omitempty" format:"date-time"`
	Revision  int                                    `json:"revision"`
	CreatedAt string                                 `json:"createdAt" format:"date-time"`
	UpdatedAt string                                 `json:"updatedAt" format:"date-time"`
}

type CreateScheduledTaskRequest struct {
	OperationID string                                 `json:"operationId"`
	Schedule    scheduledtaskpkg.ScheduledTaskSchedule `json:"schedule"`
	Content     []events.ContentBlock                  `json:"content" minItems:"1" nullable:"false"`
}

func (r *CreateScheduledTaskRequest) UnmarshalJSON(data []byte) error {
	type request CreateScheduledTaskRequest
	wire := struct {
		*request
		Content promptwire.Blocks `json:"content"`
	}{
		request: (*request)(r),
		Content: r.Content,
	}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	r.Content = wire.Content
	return nil
}

type ScheduledTaskRevision struct {
	OperationID      string `json:"operationId"`
	ScheduledTaskID  string `json:"scheduledTaskId"`
	ExpectedRevision int    `json:"expectedRevision" minimum:"1"`
}

type ScheduledTaskChanges struct {
	Schedule *scheduledtaskpkg.ScheduledTaskSchedule `json:"schedule,omitempty"`
	Content  *[]events.ContentBlock                  `json:"content,omitempty" minItems:"1"`
	Status   *string                                 `json:"status,omitempty" enum:"active,paused"`
}

type UpdateScheduledTaskRequest struct {
	ScheduledTaskRevision
	ScheduledTaskChanges
}

func (r *UpdateScheduledTaskRequest) UnmarshalJSON(data []byte) error {
	changes := scheduledTaskChangesInput{
		ScheduledTaskChanges: &r.ScheduledTaskChanges,
		Content:              (*promptwire.Blocks)(r.Content),
	}
	wire := struct {
		*ScheduledTaskRevision
		scheduledTaskChangesInput
	}{
		ScheduledTaskRevision:     &r.ScheduledTaskRevision,
		scheduledTaskChangesInput: changes,
	}
	return decodeScheduledTaskUpdate(data, &wire, &wire.scheduledTaskChangesInput)
}

// Validate each content member during decoding, before any subsequent member
// can overwrite it.
type scheduledTaskChangesInput struct {
	*ScheduledTaskChanges
	Content *promptwire.Blocks `json:"content"`
}

var scheduledTaskChangeFields = []string{"schedule", "content", "status"}

func decodeScheduledTaskUpdate(data []byte, request any, changes *scheduledTaskChangesInput) error {
	if err := decodeStrict(data, request); err != nil {
		return err
	}
	// A null JSON member and an omitted member both decode to a nil pointer.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name, raw := range fields {
		if bytes.Equal(raw, []byte("null")) && slices.ContainsFunc(scheduledTaskChangeFields, func(field string) bool {
			return strings.EqualFold(name, field)
		}) {
			return model.Problem("invalid_argument", name+" must not be null")
		}
	}
	changes.ScheduledTaskChanges.Content = (*[]events.ContentBlock)(changes.Content)
	return nil
}

type scheduledTaskRecord struct {
	ScheduledTask
	seq       int64
	anchor    time.Time
	deletedAt *string
}

func queryScheduledTask(ctx context.Context, query *coreent.ScheduledTaskSelect) (*coreent.ScheduledTask, error) {
	row, err := query.Only(ctx)
	if coreent.IsNotFound(err) {
		return nil, model.Problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	return row, nil
}

func readScheduledTask(ctx context.Context, tasks *coreent.ScheduledTaskClient, filters ...predicate.ScheduledTask) (scheduledTaskRecord, error) {
	var task scheduledTaskRecord
	row, err := queryScheduledTask(ctx, tasks.Query().Where(filters...).
		Select(scheduledtask.FieldBody, scheduledtask.FieldScheduleAnchor))
	if err != nil {
		return task, err
	}
	if err := json.Unmarshal(row.Body, &task.ScheduledTask); err != nil {
		return task, storageError()
	}
	task.anchor, err = time.Parse(utcTimestamp, row.ScheduleAnchor)
	if err != nil {
		return task, storageError()
	}
	task.seq = row.ID
	return task, nil
}

func (t *scheduledTaskRecord) save(ctx context.Context, tasks *coreent.ScheduledTaskClient) error {
	body, err := json.Marshal(t.ScheduledTask)
	if err != nil {
		return storageError()
	}
	updated, err := tasks.Update().Where(scheduledtask.IDEQ(t.seq)).
		SetScheduleAnchor(t.anchor.Format(utcTimestamp)).SetBody(body).SetNillableDeletedAt(t.deletedAt).Save(ctx)
	if err != nil || updated != 1 {
		return storageError()
	}
	return nil
}

func (t *scheduledTaskRecord) saveRevision(ctx context.Context, tx *sql.Tx, tasks *coreent.ScheduledTaskClient) error {
	if err := t.save(ctx, tasks); err != nil {
		return err
	}
	return scheduledTaskRevision.save(ctx, tx, t.ID, t.Revision)
}

func validateScheduledContent(content []events.ContentBlock) error {
	if err := (runtime.Input{Content: content}).Validate(); err != nil {
		return model.Problem("invalid_argument", err.Error())
	}
	return nil
}

func createScheduledTask(r CreateScheduledTaskRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		scope := b.ID
		if b.Role == "operator" {
			scope = b.Role
		}
		key := creationKey("scheduled-task", scope, r.OperationID)
		digest := creationDigest(r)
		tasks := storage.EntClientForTx(tx).ScheduledTask
		existing, err := tasks.Query().Where(scheduledtask.CreationKeyEQ(key)).
			Select(scheduledtask.FieldCreationDigest, scheduledtask.FieldBody).Only(ctx)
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
		if err := validateScheduledContent(r.Content); err != nil {
			return nil, err
		}
		at := time.Now().UTC()
		next, err := r.Schedule.Next(at, at)
		if err != nil {
			return nil, err
		}
		task := scheduledTaskRecord{
			Schedule: r.Schedule, Content: r.Content, Status: scheduledTaskActive,
			NextRunAt: next.UTC().Format(utcTimestamp), Revision: 1,
			CreatedAt: at.Format(utcTimestamp), UpdatedAt: at.Format(utcTimestamp),
			anchor: at,
		}
		if b.Role != "operator" {
			issue, err := currentIssue(ctx, tx, b)
			if err != nil {
				return nil, err
			}
			task.Owner = &ScheduledTaskOwner{Type: "issue", ID: issue.ID}
		}
		body, err := json.Marshal(task.ScheduledTask)
		if err != nil {
			return nil, storageError()
		}
		create := tasks.Create().SetCreatedAt(task.CreatedAt).
			SetScheduleAnchor(task.CreatedAt).SetBody(body).SetCreationKey(key).SetCreationDigest(digest)
		if task.Owner != nil {
			create.SetOwnerType(scheduledtask.OwnerTypeIssue).SetOwnerID(task.Owner.ID)
		}
		row, err := create.Save(ctx)
		if err != nil {
			return nil, storageError()
		}
		// Ent gets the SQLite sequence from INSERT. Read the generated public ID
		// before persisting it in the task body and saving its revision trace.
		stored, err := tasks.Query().Where(scheduledtask.IDEQ(row.ID)).Select(scheduledtask.FieldBusinessID).Only(ctx)
		if err != nil || stored.BusinessID == "" {
			return nil, storageError()
		}
		task.seq, task.ID = row.ID, stored.BusinessID
		return task.ScheduledTask, task.saveRevision(ctx, tx, tasks)
	}
}

func scheduledTaskForChange(ctx context.Context, tasks *coreent.ScheduledTaskClient, b SessionBinding, r ScheduledTaskRevision) (scheduledTaskRecord, error) {
	if r.ScheduledTaskID == "" {
		return scheduledTaskRecord{}, model.Problem("invalid_argument", "scheduledTaskId is required")
	}
	filters := []predicate.ScheduledTask{scheduledtask.BusinessIDEQ(r.ScheduledTaskID), scheduledtask.DeletedAtIsNil()}
	if b.Role == "operator" {
		filters = append(filters, scheduledtask.OwnerTypeIsNil())
	} else {
		filters = append(filters, scheduledtask.OwnerTypeEQ(scheduledtask.OwnerTypeIssue), scheduledtask.OwnerIDEQ(b.OwnerID))
	}
	task, err := readScheduledTask(ctx, tasks, filters...)
	if err != nil {
		return task, err
	}
	return task, checkRevision(task.ID, r.ExpectedRevision, task.Revision)
}

func updateScheduledTask(r UpdateScheduledTaskRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		tasks := storage.EntClientForTx(tx).ScheduledTask
		task, err := scheduledTaskForChange(ctx, tasks, b, r.ScheduledTaskRevision)
		if err != nil {
			return nil, err
		}
		if task.Status == scheduledTaskCompleted {
			return nil, model.Problem("failed_precondition", "completed ScheduledTask cannot be updated")
		}
		if err := task.apply(r.ScheduledTaskChanges, time.Now().UTC()); err != nil {
			return nil, err
		}
		return task.ScheduledTask, task.saveRevision(ctx, tx, tasks)
	}
}

func (t *scheduledTaskRecord) apply(changes ScheduledTaskChanges, at time.Time) error {
	if changes.Schedule == nil && changes.Content == nil && changes.Status == nil {
		return model.Problem("invalid_argument", "provide a schedule, content or status change")
	}
	previousStatus := t.Status
	if changes.Status != nil {
		switch *changes.Status {
		case scheduledTaskActive, scheduledTaskPaused:
			t.Status = *changes.Status
		default:
			return model.Problem("invalid_argument", "status must be active or paused")
		}
	}
	if changes.Content != nil {
		if err := validateScheduledContent(*changes.Content); err != nil {
			return err
		}
		t.Content = *changes.Content
	}
	if changes.Schedule != nil {
		t.Schedule, t.anchor = *changes.Schedule, at
	}
	if changes.Schedule != nil || previousStatus != t.Status && t.Status == scheduledTaskActive {
		next, err := t.Schedule.Next(t.anchor, at)
		if err != nil {
			return err
		}
		if previousStatus == scheduledTaskPaused && changes.Schedule == nil && t.Schedule.Type == "once" && next.Before(at) {
			t.Status = scheduledTaskCompleted
		}
		t.NextRunAt = next.UTC().Format(utcTimestamp)
	}
	if t.Status != scheduledTaskActive {
		t.NextRunAt = ""
	}
	t.Revision++
	t.UpdatedAt = at.Format(utcTimestamp)
	return nil
}

func deleteScheduledTask(r ScheduledTaskRevision) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		tasks := storage.EntClientForTx(tx).ScheduledTask
		task, err := scheduledTaskForChange(ctx, tasks, b, r)
		if err != nil {
			return nil, err
		}
		task.end(time.Now().UTC())
		task.Revision++
		task.deletedAt = &task.UpdatedAt
		return map[string]string{"scheduledTaskId": task.ID}, task.saveRevision(ctx, tx, tasks)
	}
}

func (t *scheduledTaskRecord) end(at time.Time) {
	t.Status, t.NextRunAt, t.UpdatedAt = scheduledTaskCompleted, "", at.UTC().Format(utcTimestamp)
}

func (s *Store) scheduledTaskExists(ctx context.Context, id string) (bool, error) {
	exists, err := s.entities.ScheduledTask.Query().Where(scheduledtask.BusinessIDEQ(id)).Exist(ctx)
	if err != nil {
		return false, storageError()
	}
	return exists, nil
}
