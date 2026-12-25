package ticket

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	entticket "github.com/zoumo/mass/superagent/core/internal/ent/ticket"
	"github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func (s *Service) createTicket(ctx context.Context, tx *sql.Tx, parent issue.Issue, b sessionpkg.SessionBinding, request CreateTicketRequest) (Ticket, error) {
	digest := model.CreationDigest(request)
	if err := checkTicketCreation(ctx, tx, parent.ID, b, request.OperationID, digest); err != nil {
		return Ticket{}, err
	}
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
	var number int64
	if err := tx.QueryRowContext(ctx, `UPDATE issues SET ticket_number=ticket_number+1 WHERE id=? RETURNING ticket_number`, parent.ID).Scan(&number); err != nil {
		return Ticket{}, storageError()
	}
	key := model.CreationKey("ticket", b.ID, request.OperationID)
	builder := storage.EntClientForTx(tx).Ticket.Create().SetIssueID(parent.ID).SetNumber(number).SetCreatedAt(at).SetBody([]byte("{}"))
	row, err := builder.SetCreationKey(key).SetCreationDigest(digest).Save(ctx)
	if err != nil {
		return Ticket{}, storageError()
	}
	saved, err := storage.EntClientForTx(tx).Ticket.Query().Where(entticket.IDEQ(row.ID)).Select(entticket.FieldBusinessID).Only(ctx)
	if err != nil || saved.BusinessID == "" {
		return Ticket{}, storageError()
	}
	value.ID = saved.BusinessID
	if s.recordCreation != nil {
		if err := s.recordCreation(ctx, tx, value.ID, 1); err != nil {
			return Ticket{}, err
		}
	}
	s.markTarget(ctx, value.ID)
	return value, nil
}

func checkTicketCreation(ctx context.Context, tx *sql.Tx, issueID string, binding sessionpkg.SessionBinding, operationID, digest string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM session_bindings
 WHERE role='issue' AND owner_id=? AND generation<=? AND (id=? OR retired_at IS NOT NULL)`, issueID, binding.Generation, binding.ID)
	if err != nil {
		return storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var bindingID string
		if err := rows.Scan(&bindingID); err != nil {
			return storageError()
		}
		var priorDigest string
		err := tx.QueryRowContext(ctx, "SELECT creation_digest FROM tickets WHERE creation_key=? AND issue_id=?",
			model.CreationKey("ticket", bindingID, operationID), issueID).Scan(&priorDigest)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return storageError()
		}
		if priorDigest != digest {
			return model.Problem("conflict", "operationId already used for another Ticket creation")
		}
		return model.Problem("failed_precondition", "operationId already created a Ticket; check the current Issue")
	}
	if rows.Err() != nil {
		return storageError()
	}
	return nil
}

func issueTicket(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, id string) (Ticket, error) {
	if id == "" {
		return Ticket{}, model.Problem("invalid_argument", "ticketId is required")
	}
	return ReadInIssue(ctx, tx, b.OwnerID, id)
}
