package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	entticket "github.com/zoumo/mass/superagent/core/internal/ent/ticket"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type Ticket struct {
	ID                      string                   `json:"id"`
	IssueID                 string                   `json:"issueId"`
	Title                   string                   `json:"title"`
	Workspace               string                   `json:"workspace"`
	Template                string                   `json:"template"`
	ExecutionProfile        ExecutionProfile         `json:"executionProfile"`
	StatusContent           *model.StructuredContent `json:"statusContent,omitempty"`
	Status                  string                   `json:"status"`
	Revision                int                      `json:"revision"`
	CurrentSessionBindingID string                   `json:"currentSessionBindingId,omitempty"`
	CreatedAt               string                   `json:"createdAt"`
	UpdatedAt               string                   `json:"updatedAt"`
}

func (i Ticket) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": i.ID, "title": i.Title, "revision": i.Revision, "status": i.Status})
}

type CreateTicketRequest struct {
	OperationID string                   `json:"operationId"`
	Title       string                   `json:"title"`
	Workspace   string                   `json:"workspace,omitempty"`
	Template    string                   `json:"template"`
	Content     *model.StructuredContent `json:"content,omitempty"`
	Refs        []EventReference         `json:"refs,omitempty"`
}

type WorkReceipt struct {
	Ticket              Ticket          `json:"ticket"`
	SessionBinding      *SessionBinding `json:"sessionBinding,omitempty"`
	NotificationEventID string          `json:"notificationEventId,omitempty"`
}

func (s *Store) workCommand(ctx context.Context, b SessionBinding, tool string, raw []byte) (json.RawMessage, error) {
	if b.Role != "issue" {
		return nil, model.Problem("forbidden", "only Issue can manage its work")
	}
	switch tool {
	case "create_ticket", "send_to_ticket", "supplement_ticket", "block_ticket", "complete_ticket", "cancel_ticket", "reopen_ticket":
		return s.ticketCommand(ctx, b, tool, raw)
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

func decodeWorkCommand[T any](ctx context.Context, s *Store, b SessionBinding, kind string, raw []byte, operationID func(T) string, apply func(T) workMutation) (json.RawMessage, error) {
	var r T
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	return s.commitWork(ctx, b, kind, operationID(r), apply(r))
}

type workMutation func(context.Context, *sql.Tx, SessionBinding) (any, error)

func scheduledTaskMutation(mutation scheduledtask.Mutation) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		return mutation(ctx, tx, scheduledtask.Binding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID})
	}
}

func scheduledTaskMutationDependencies() scheduledtask.MutationDependencies {
	return scheduledtask.MutationDependencies{
		CreationKey:    model.CreationKey,
		CreationDigest: model.CreationDigest,
		CurrentIssueID: func(ctx context.Context, tx *sql.Tx, b scheduledtask.Binding) (string, error) {
			issue, err := currentIssue(ctx, tx, SessionBinding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID})
			return issue.ID, err
		},
		CheckRevision: checkRevision,
		SaveRevision:  scheduledTaskRevision.save,
	}
}

func (s *Store) commitWork(ctx context.Context, b SessionBinding, kind, operationID string, apply workMutation) (json.RawMessage, error) {
	return s.commitWorkMutation(ctx, b, kind, operationID, true, apply, nil)
}

func (s *Store) commitScheduledTaskOperator(ctx context.Context, kind, operationID string, apply workMutation) (json.RawMessage, error) {
	return s.commitWorkMutation(ctx, SessionBinding{Role: "operator"}, kind, operationID, false, apply, nil)
}

func (s *Store) commitWorkMutation(ctx context.Context, b SessionBinding, kind, operationID string, requireBinding bool, apply workMutation, afterCommit func()) (_ json.RawMessage, retErr error) {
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

func currentIssue(ctx context.Context, tx *sql.Tx, b SessionBinding) (issuepkg.Issue, error) {
	t, err := issuepkg.Read(ctx, tx, b.OwnerID)
	if err != nil {
		return t, err
	}
	if !issueRunnable(t) {
		return t, model.Problem("failed_precondition", "Issue must be active or blocked")
	}
	return t, nil
}

func issueTicket(ctx context.Context, tx *sql.Tx, b SessionBinding, id string) (Ticket, error) {
	var ticket Ticket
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

func terminal(status string) bool {
	return status == "completed" || status == "canceled"
}

func (s *Store) createTicket(ctx context.Context, tx *sql.Tx, t issuepkg.Issue, b SessionBinding, r CreateTicketRequest) (Ticket, error) {
	key := model.CreationKey("ticket", b.ID, r.OperationID)
	digest := model.CreationDigest(r)
	tickets := storage.EntClientForTx(tx).Ticket
	workspace := r.Workspace
	if workspace == "" {
		workspace = t.Workspace
	}
	if strings.TrimSpace(r.Title) == "" {
		return Ticket{}, model.Problem("invalid_argument", "title is required")
	}
	if !filepath.IsAbs(workspace) {
		return Ticket{}, model.Problem("invalid_argument", "workspace must be an absolute path")
	}
	profile, err := s.config.Sessions.Ticket.ticketProfile(r.Template)
	if err != nil {
		return Ticket{}, err
	}
	at := model.Now()
	ticket := Ticket{
		IssueID: t.ID, Title: r.Title, Workspace: filepath.Clean(workspace),
		Template: r.Template, ExecutionProfile: profile, Status: "pending", Revision: 1, CreatedAt: at, UpdatedAt: at,
	}
	if err := checkWorkspace(ticket.Workspace); err != nil {
		return Ticket{}, err
	}
	// Allocate and return the per-Issue number in one SQLite statement.
	var number int64
	if err := tx.QueryRowContext(ctx, `UPDATE issues SET ticket_number=ticket_number+1
 WHERE id=? RETURNING ticket_number`, t.ID).Scan(&number); err != nil {
		return Ticket{}, storageError()
	}
	row, err := tickets.Create().SetIssueID(t.ID).SetNumber(number).SetCreatedAt(at).SetBody([]byte("{}")).
		SetCreationKey(key).SetCreationDigest(digest).Save(ctx)
	if err != nil {
		return Ticket{}, storageError()
	}
	stored, err := tickets.Query().Where(entticket.IDEQ(row.ID)).Select(entticket.FieldBusinessID).Only(ctx)
	if err != nil || stored.BusinessID == "" {
		return Ticket{}, storageError()
	}
	ticket.ID = stored.BusinessID
	if err := ticketCreation.save(ctx, tx, ticket.ID, 1); err != nil {
		return Ticket{}, err
	}
	markMCPTicketTarget(ctx, ticket.ID)
	return ticket, nil
}

func checkWorkspace(path string) error {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return model.Problem("invalid_argument", "workspace must be an existing directory")
	}
	return nil
}

func saveTicket(ctx context.Context, tx *sql.Tx, ticket *Ticket) error {
	at, err := nextUpdatedAt(ctx, tx, ticket.CreatedAt)
	if err != nil {
		return err
	}
	ticket.UpdatedAt = at
	stored := *ticket
	stored.CurrentSessionBindingID = ""
	body, err := json.Marshal(stored)
	if err != nil {
		return storageError()
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tickets SET body=?,updated_at=? WHERE id=?", body, at, ticket.ID); err != nil {
		return storageError()
	}
	return nil
}
