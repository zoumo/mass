package core

import (
	"context"
	"database/sql"
	"errors"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	scheduledtaskpkg "github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
)

const (
	scheduledTaskSource       = "core:scheduled-task"
	scheduledTaskThreadPrefix = "core%3Ascheduled-task:"
)

type dueScheduledTask struct {
	id       string
	revision int
	runAt    string
}

// Read the JSON revision without loading task bodies. Match the due index
// predicate and order so the scan visits tasks in next-run and sequence order.
func dueScheduledTasks(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, cutoff time.Time,
) ([]dueScheduledTask, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,body->>'$.revision',next_run_at FROM scheduled_tasks
 WHERE status='active' AND deleted_at IS NULL AND next_run_at<=? ORDER BY next_run_at,seq`, cutoff.UTC().Format(utcTimestamp))
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	var result []dueScheduledTask
	for rows.Next() {
		var task dueScheduledTask
		if err := rows.Scan(&task.id, &task.revision, &task.runAt); err != nil {
			return nil, storageError()
		}
		result = append(result, task)
	}
	if rows.Err() != nil {
		return nil, storageError()
	}
	return result, nil
}

func recoverScheduledTasks(ctx context.Context, tx *sql.Tx, startedAt time.Time) error {
	missed, err := dueScheduledTasks(ctx, tx, startedAt.Add(-time.Nanosecond))
	if err != nil {
		return err
	}
	tasks := storage.EntClientForTx(tx).ScheduledTask
	for _, candidate := range missed {
		task, err := readScheduledTask(ctx, tasks, scheduledtask.BusinessIDEQ(candidate.id))
		if err != nil {
			return err
		}
		if err := task.advance(ctx, tasks, startedAt.Add(-time.Nanosecond), startedAt); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) scanScheduledTasks(ctx context.Context) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.fireDueScheduledTasks(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
			slog.Warn("ScheduledTask scan failed", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (s *Store) fireDueScheduledTasks(ctx context.Context, cutoff time.Time) error {
	candidates, err := dueScheduledTasks(ctx, s.db, cutoff)
	if err != nil {
		return err
	}
	var result error
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			break
		}
		result = errors.Join(result, s.fireScheduledTask(ctx, candidate))
	}
	return result
}

func (s *Store) fireScheduledTask(ctx context.Context, candidate dueScheduledTask) (retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	tasks := storage.EntClientForTx(tx).ScheduledTask
	task, err := readScheduledTask(ctx, tasks, scheduledtask.BusinessIDEQ(candidate.id), scheduledtask.DeletedAtIsNil())
	if errorCode(err) == "not_found" {
		return nil
	}
	if err != nil {
		return err
	}
	at := time.Now().UTC()
	if task.Status != scheduledTaskActive || task.Revision != candidate.revision ||
		task.NextRunAt != candidate.runAt || task.NextRunAt > at.Format(utcTimestamp) {
		return nil
	}
	ctx, finish := s.startScheduledTaskTrigger(ctx, tx, task, "scheduled_task.fire")
	defer func() { finish(operationOutcome(retErr, "fired")) }()
	sourceMessageID := task.ID + "/scheduled/" + strconv.Itoa(task.Revision) + "/" + task.NextRunAt
	if _, err := admitScheduledTaskMessage(ctx, tx, task, sourceMessageID, "scheduled", task.NextRunAt); err != nil {
		return err
	}
	// A slow scan produces one message for the claimed time and skips elapsed slots.
	advanceAt := time.Now().UTC()
	if advanceAt.Before(at) {
		advanceAt = at
	}
	if err := task.advance(ctx, tasks, advanceAt, advanceAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return storageError()
	}
	return nil
}

func (t *scheduledTaskRecord) advance(ctx context.Context, tasks *coreent.ScheduledTaskClient, after, at time.Time) error {
	if t.Schedule.Type == "once" {
		t.end(at)
	} else {
		next, err := t.Schedule.Next(t.anchor, after)
		switch {
		case errors.Is(err, scheduledtaskpkg.ErrScheduleExhausted):
			t.end(at)
		case err != nil:
			return err
		default:
			t.NextRunAt, t.UpdatedAt = next.UTC().Format(utcTimestamp), at.UTC().Format(utcTimestamp)
		}
	}
	return t.save(ctx, tasks)
}

func (s *Store) startScheduledTaskTrigger(ctx context.Context, tx *sql.Tx, task scheduledTaskRecord, operation string) (context.Context, func(string)) {
	var links []trace.Link
	if s.telemetry.tracesEnabled {
		links = scheduledTaskRevision.links(ctx, tx, nil, task.ID, task.Revision)
	}
	return s.telemetry.startOperation(ctx, operation, "", trace.WithLinks(links...))
}

func (s *Store) triggerScheduledTask(ctx context.Context, taskID, operationID string) (_ model.Receipt, retErr error) {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(operationID) == "" {
		return model.Receipt{}, model.Problem("invalid_argument", "scheduledTaskId and operationId are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Receipt{}, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	// The configured Bearer represents a single Operator authority across token rotations.
	sourceMessageID := taskID + "/manual/" + creationKey("operator", taskID, operationID)
	messages := storage.EntClientForTx(tx).TriggerMessage
	m, err := readTriggerMessage(ctx, triggerMessageByNativeID(messages, scheduledTaskSource, "", sourceMessageID))
	if err == nil {
		return messageReceipt(m, true), nil
	}
	if errorCode(err) != "not_found" {
		return model.Receipt{}, err
	}
	tasks := storage.EntClientForTx(tx).ScheduledTask
	task, err := readScheduledTask(ctx, tasks, scheduledtask.BusinessIDEQ(taskID), scheduledtask.DeletedAtIsNil())
	if err != nil {
		return model.Receipt{}, err
	}
	if task.Status != scheduledTaskActive {
		return model.Receipt{}, model.Problem("failed_precondition", "only an active ScheduledTask may be triggered")
	}
	ctx, finish := s.startScheduledTaskTrigger(ctx, tx, task, "scheduled_task.trigger")
	defer func() { finish(operationOutcome(retErr, "triggered")) }()
	receipt, err := admitScheduledTaskMessage(ctx, tx, task, sourceMessageID, "manual", "")
	if err != nil {
		return model.Receipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Receipt{}, storageError()
	}
	return receipt, nil
}

func admitScheduledTaskMessage(ctx context.Context, tx *sql.Tx, task scheduledTaskRecord, sourceMessageID, method, scheduledFor string) (model.Receipt, error) {
	source := Source{Source: scheduledTaskSource}
	request := SubmitTriggerMessageRequest{Message: TriggerMessage{
		SourceMessageID: sourceMessageID,
		RoutingPolicy:   "direct", ThreadID: scheduledTaskThreadPrefix + task.ID,
		Content: task.Content,
	}}
	message, canonical, err := request.prepare(source)
	if err != nil {
		return model.Receipt{}, err
	}
	message.scheduled = &scheduledTaskActivation{
		taskID: task.ID, revision: task.Revision, method: method, scheduledFor: scheduledFor,
	}
	if task.Owner != nil {
		message.scheduled.issueID = task.Owner.ID
	}
	return admitTriggerMessage(ctx, tx, source, message, canonical)
}
