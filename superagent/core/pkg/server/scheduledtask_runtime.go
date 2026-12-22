package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	entscheduledtask "github.com/zoumo/mass/superagent/core/internal/ent/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	scheduledtask "github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const (
	scheduledTaskSource = "core:scheduled-task"
)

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
	var firstErr error
	scanErr := scheduledtask.ScanDue(ctx, s.database(), cutoff, func(candidate scheduledtask.DueTask) error {
		// Keep scanning past failed tasks, retaining only the first failure for this tick.
		if err := s.fireScheduledTask(ctx, candidate); err != nil && firstErr == nil {
			firstErr = err
		}
		return nil
	})
	return errors.Join(firstErr, scanErr)
}

func (s *Store) fireScheduledTask(ctx context.Context, candidate scheduledtask.DueTask) (retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	tasks := storage.EntClientForTx(tx).ScheduledTask
	task, err := scheduledtask.Read(ctx, tasks, entscheduledtask.BusinessIDEQ(candidate.ID), entscheduledtask.DeletedAtIsNil())
	if errorCode(err) == "not_found" {
		return nil
	}
	if err != nil {
		return err
	}
	at := time.Now().UTC()
	if task.Status != scheduledtask.Active || task.Revision != candidate.Revision ||
		task.NextRunAt != candidate.RunAt || task.NextRunAt > at.Format(model.UTCTimestamp) {
		return nil
	}
	ctx, finish := s.startScheduledTaskTrigger(ctx, tx, task, "scheduled_task.fire")
	defer func() { finish(operationOutcome(retErr, "fired")) }()
	sourceMessageID := task.ID + "/scheduled/" + strconv.Itoa(task.Revision) + "/" + task.NextRunAt
	if _, err := s.admitScheduledTaskMessage(ctx, tx, task, sourceMessageID, "scheduled", task.NextRunAt); err != nil {
		return err
	}
	// A slow scan produces one message for the claimed time and skips elapsed slots.
	advanceAt := time.Now().UTC()
	if advanceAt.Before(at) {
		advanceAt = at
	}
	if err := task.Advance(ctx, tasks, advanceAt, advanceAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return storageError()
	}
	return nil
}

func (s *Store) startScheduledTaskTrigger(ctx context.Context, tx *sql.Tx, task scheduledtask.Record, operation string) (context.Context, func(string)) {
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
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return model.Receipt{}, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	// The configured Bearer represents a single Operator authority across token rotations.
	sourceMessageID := taskID + "/manual/" + model.CreationKey("operator", taskID, operationID)
	messages := storage.EntClientForTx(tx).TriggerMessage
	m, err := readTriggerMessage(ctx, triggerMessageByNativeID(messages, scheduledTaskSource, "", sourceMessageID))
	if err == nil {
		return routing.MessageReceipt(m, true), nil
	}
	if errorCode(err) != "not_found" {
		return model.Receipt{}, err
	}
	tasks := storage.EntClientForTx(tx).ScheduledTask
	task, err := scheduledtask.Read(ctx, tasks, entscheduledtask.BusinessIDEQ(taskID), entscheduledtask.DeletedAtIsNil())
	if err != nil {
		return model.Receipt{}, err
	}
	if task.Status != scheduledtask.Active {
		return model.Receipt{}, model.Problem("failed_precondition", "only an active ScheduledTask may be triggered")
	}
	ctx, finish := s.startScheduledTaskTrigger(ctx, tx, task, "scheduled_task.trigger")
	defer func() { finish(operationOutcome(retErr, "triggered")) }()
	receipt, err := s.admitScheduledTaskMessage(ctx, tx, task, sourceMessageID, "manual", "")
	if err != nil {
		return model.Receipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Receipt{}, storageError()
	}
	return receipt, nil
}

func (s *Store) admitScheduledTaskMessage(ctx context.Context, tx *sql.Tx, task scheduledtask.Record, sourceMessageID, method, scheduledFor string) (model.Receipt, error) {
	source := delivery.Source{Source: scheduledTaskSource}
	request := model.SubmitTriggerMessageRequest{Message: model.TriggerMessage{
		SourceMessageID: sourceMessageID,
		RoutingPolicy:   "direct", ThreadID: routing.ScheduledTaskThreadPrefix + task.ID,
		Content: task.Content,
	}}
	message, canonical, err := request.Prepare(source.Source, source.AccountID)
	if err != nil {
		return model.Receipt{}, err
	}
	message.Scheduled = &model.ScheduledTaskActivation{
		TaskID: task.ID, Revision: task.Revision, Method: method, ScheduledFor: scheduledFor,
	}
	if task.Owner != nil {
		message.Scheduled.IssueID = task.Owner.ID
	}
	return s.routingService.Admit(ctx, tx, source, message, canonical)
}
