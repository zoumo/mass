package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"database/sql"
	"encoding/json"
	"strings"

	entticket "github.com/zoumo/mass/superagent/core/internal/ent/ticket"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func (s *Store) workCommand(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (json.RawMessage, error) {
	if b.Role != "issue" {
		return nil, model.Problem("forbidden", "only Issue can manage its work")
	}
	switch tool {
	case "create_scheduled_task":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r scheduledtask.CreateScheduledTaskRequest) string { return r.OperationID }, func(r scheduledtask.CreateScheduledTaskRequest) workMutation {
			return scheduledTaskMutation(scheduledtask.CreateMutation(r, scheduledTaskMutationDependencies()))
		})
	case "update_scheduled_task":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r scheduledtask.UpdateScheduledTaskRequest) string { return r.OperationID }, func(r scheduledtask.UpdateScheduledTaskRequest) workMutation {
			return scheduledTaskMutation(scheduledtask.UpdateMutation(r, scheduledTaskMutationDependencies()))
		})
	case "delete_scheduled_task":
		return decodeWorkCommand(ctx, s, b, tool, raw, func(r scheduledtask.ScheduledTaskRevision) string { return r.OperationID }, func(r scheduledtask.ScheduledTaskRevision) workMutation {
			return scheduledTaskMutation(scheduledtask.DeleteMutation(r, scheduledTaskMutationDependencies()))
		})
	default:
		return nil, model.Problem("forbidden", "tool is outside current role capability")
	}
}

func decodeWorkCommand[T any](ctx context.Context, s *Store, b sessionpkg.SessionBinding, kind string, raw []byte, operationID func(T) string, apply func(T) workMutation) (json.RawMessage, error) {
	var r T
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	return s.commitWork(ctx, b, kind, operationID(r), apply(r))
}

type workMutation func(context.Context, *sql.Tx, sessionpkg.SessionBinding) (any, error)

func scheduledTaskMutation(mutation scheduledtask.Mutation) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (any, error) {
		return mutation(ctx, tx, scheduledtask.Binding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID})
	}
}

func scheduledTaskMutationDependencies() scheduledtask.MutationDependencies {
	return scheduledtask.MutationDependencies{
		CreationKey:    model.CreationKey,
		CreationDigest: model.CreationDigest,
		CurrentIssueID: func(ctx context.Context, tx *sql.Tx, b scheduledtask.Binding) (string, error) {
			issue, err := currentIssue(ctx, tx, sessionpkg.SessionBinding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID})
			return issue.ID, err
		},
		CheckRevision: checkRevision,
		SaveRevision:  scheduledTaskRevision.save,
	}
}

func (s *Store) commitWork(ctx context.Context, b sessionpkg.SessionBinding, kind, operationID string, apply workMutation) (json.RawMessage, error) {
	return s.commitWorkMutation(ctx, b, kind, operationID, true, apply, nil)
}

func (s *Store) commitScheduledTaskOperator(ctx context.Context, kind, operationID string, apply workMutation) (json.RawMessage, error) {
	return s.commitWorkMutation(ctx, sessionpkg.SessionBinding{Role: "operator"}, kind, operationID, false, apply, nil)
}

func (s *Store) commitWorkMutation(ctx context.Context, b sessionpkg.SessionBinding, kind, operationID string, requireBinding bool, apply workMutation, afterCommit func()) (_ json.RawMessage, retErr error) {
	if operation := workTraceOperation(kind); operation != "" {
		var finish func(string)
		ctx, finish = s.telemetry.startOperation(ctx, operation, b.Role)
		defer func() { finish(operationOutcome(retErr, "committed")) }()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if strings.TrimSpace(operationID) == "" {
		return nil, model.Problem("invalid_argument", "operationId is required")
	}
	if requireBinding {
		if err := checkBinding(ctx, tx, b); err != nil {
			return nil, err
		}
	}
	result, err := apply(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, storageError()
	}
	if afterCommit != nil {
		afterCommit()
	}
	return json.Marshal(result)
}

func workTraceOperation(tool string) string {
	switch tool {
	case "create_ticket":
		return "ticket.create"
	case "send_to_ticket":
		return "ticket.send"
	case "supplement_ticket":
		return "ticket.supplement"
	case "reply_issue":
		return "ticket.reply"
	case "block_ticket", "cancel_ticket", "reopen_ticket":
		return "ticket.update"
	case "retitle_issue", "update_issue_summary", "update_issue_block", "cancel_issue", "reopen_issue":
		return "issue.update"
	case "complete_ticket":
		return "ticket.complete"
	case "complete_issue":
		return "issue.complete"
	case "create_scheduled_task":
		return "scheduled_task.create"
	case "update_scheduled_task":
		return "scheduled_task.update"
	case "delete_scheduled_task":
		return "scheduled_task.delete"
	default:
		return ""
	}
}

func issueRunnable(i issuepkg.Issue) bool {
	return i.Status == "active" || i.Status == "blocked"
}

func currentIssue(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (issuepkg.Issue, error) {
	t, err := issuepkg.Read(ctx, tx, b.OwnerID)
	if err != nil {
		return t, err
	}
	if !issueRunnable(t) {
		return t, model.Problem("failed_precondition", "Issue must be active or blocked")
	}
	return t, nil
}

func issueTicket(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, id string) (ticketpkg.Ticket, error) {
	var ticket ticketpkg.Ticket
	if id == "" {
		return ticket, model.Problem("invalid_argument", "ticketId is required")
	}
	ticket, err := readTicket(ctx, tx, id, entticket.IssueIDEQ(b.OwnerID))
	if err == nil {
		markMCPTicketTarget(ctx, ticket.ID)
	}
	return ticket, err
}

func checkRevision(id string, expected, current int) error {
	if expected < 1 {
		return model.Problem("invalid_argument", "expectedRevision is required")
	}
	if expected != current {
		return &model.Error{Code: "conflict", Message: "revision changed; read current state", Resource: id, CurrentRevision: current}
	}
	return nil
}

func terminal(status string) bool { return ticketpkg.Terminal(status) }
