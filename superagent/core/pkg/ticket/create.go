package ticket

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func (s *Service) createTicket(ctx context.Context, tx *sql.Tx, parent issue.Issue, b sessionpkg.SessionBinding, request CreateTicketRequest) (Ticket, error) {
	if s.ticketProfile == nil {
		return Ticket{}, model.Problem("unavailable", "Ticket template contract is not configured")
	}
	workspace := request.Workspace
	if workspace == "" {
		workspace = parent.Workspace
	}
	workspace, err := CleanWorkspace(workspace)
	if err != nil {
		return Ticket{}, err
	}
	if strings.TrimSpace(request.Title) == "" {
		return Ticket{}, model.Problem("invalid_argument", "title is required")
	}
	profile, err := s.ticketProfile(request.Template)
	if err != nil {
		return Ticket{}, err
	}
	at := model.Now()
	value := Ticket{
		IssueID:          parent.ID,
		Title:            request.Title,
		Workspace:        filepath.Clean(workspace),
		Template:         request.Template,
		ExecutionProfile: profile,
		Status:           "pending",
		Revision:         1,
		CreatedAt:        at,
		UpdatedAt:        at,
	}
	item := storage.WorkItem{ParentID: value.IssueID, Title: value.Title, Workspace: value.Workspace,
		Status: value.Status, Revision: value.Revision, CreatedAt: value.CreatedAt}
	rawProfile, err := json.Marshal(profile)
	if err != nil {
		return Ticket{}, storageError()
	}
	key := model.CreationKey("ticket", b.ID, request.OperationID)
	value.ID, value.UpdatedAt, err = item.Insert(ctx, tx, "ticket", key, request.Template, string(rawProfile))
	if err != nil {
		return Ticket{}, err
	}
	if s.recordCreation != nil {
		if err := s.recordCreation(ctx, tx, value.ID, 1); err != nil {
			return Ticket{}, err
		}
	}
	s.markTarget(ctx, value.ID)
	return value, nil
}

func priorTicketCreation(ctx context.Context, tx *sql.Tx, issueID string, binding sessionpkg.SessionBinding, operationID string) (*ticketDecision, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM session_bindings
 WHERE role='issue' AND owner_id=? AND generation<=? AND (id=? OR retired_at IS NOT NULL)`, issueID, binding.Generation, binding.ID)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var bindingID string
		if err := rows.Scan(&bindingID); err != nil {
			return nil, storageError()
		}
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT e.internal_info FROM work_items w LEFT JOIN internal_events e
 ON e.receiver_kind='ticket' AND e.receiver_id=w.id AND e.event_id=? AND e.sender_kind='issue' AND e.sender_id=w.parent_id
 WHERE w.type='ticket' AND w.creation_key=? AND w.parent_id=?`,
			model.CreationKey("evt", bindingID, operationID), model.CreationKey("ticket", bindingID, operationID),
			issueID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err == nil && raw == nil {
			return nil, model.Problem("failed_precondition", "operationId already created a Ticket; the original creation receipt is unavailable")
		}
		var prior ticketDecision
		if err != nil || json.Unmarshal(raw, &prior) != nil {
			return nil, storageError()
		}
		return &prior, nil
	}
	if rows.Err() != nil {
		return nil, storageError()
	}
	return nil, nil
}

func issueTicket(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, id string) (Ticket, error) {
	if id == "" {
		return Ticket{}, model.Problem("invalid_argument", "ticketId is required")
	}
	return ReadInIssue(ctx, tx, b.OwnerID, id)
}
