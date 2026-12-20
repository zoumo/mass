package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"

	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	entticket "github.com/zoumo/mass/superagent/core/internal/ent/ticket"
	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
)

func loadTicketBinding(ctx context.Context, tx *sql.Tx, id string) (SessionBinding, error) {
	return readBinding(ctx, storage.EntClientForTx(tx).SessionBinding, sessionbinding.BusinessIDEQ(id), sessionbinding.RoleEQ("ticket"))
}

func boundTicket(ctx context.Context, tx *sql.Tx, b SessionBinding) (Ticket, error) {
	var ticket Ticket
	if b.Role != "ticket" || b.OwnerID != b.TicketID {
		return ticket, model.Problem("forbidden", "SessionBinding does not own a Ticket")
	}
	return readTicket(ctx, tx, b.OwnerID, entticket.IssueIDEQ(b.IssueID))
}

func ticketForBinding(ctx context.Context, tx *sql.Tx, b SessionBinding) (Ticket, error) {
	ticket, err := boundTicket(ctx, tx, b)
	if err != nil {
		return ticket, err
	}
	if b.State == "revoked" || ticket.CurrentSessionBindingID != b.ID || terminal(ticket.Status) {
		return ticket, model.Problem("stale_binding", "Ticket Session no longer owns the current Ticket")
	}
	return ticket, nil
}

func currentBoundTicket(ctx context.Context, tx *sql.Tx, b SessionBinding) (Ticket, SessionBinding, error) {
	stored, err := loadTicketBinding(ctx, tx, b.ID)
	if err != nil {
		return Ticket{}, stored, err
	}
	if !sameBinding(stored, b) || stored.StartEventID != b.StartEventID {
		return Ticket{}, stored, model.Problem("stale_binding", "Ticket Session scope changed")
	}
	ticket, err := ticketForBinding(ctx, tx, stored)
	return ticket, stored, err
}

func (s *Store) queryBoundTicket(ctx context.Context, b SessionBinding, tool string, raw []byte) (any, error) {
	if b.Role != "ticket" {
		return nil, model.Problem("forbidden", "only Ticket Session can read its bound Ticket")
	}
	var query struct {
		MessageID string `json:"messageId"`
	}
	if tool == "get_ticket" {
		if err := decodeStrict(raw, &struct{}{}); err != nil {
			return nil, err
		}
	} else {
		if err := decodeStrict(raw, &query); err != nil {
			return nil, err
		}
		if query.MessageID == "" {
			return nil, model.Problem("invalid_argument", "messageId is required")
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	ticket, _, err := currentBoundTicket(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	if tool == "get_ticket" {
		return WorkReceipt{Ticket: ticket}, nil
	}
	if err := checkTicketGrant(ctx, tx, ticket, query.MessageID); err != nil {
		return nil, err
	}
	messages := storage.EntClientForTx(tx).TriggerMessage
	message, err := readTriggerMessage(ctx, messages.Query().Where(triggermessage.BusinessIDEQ(query.MessageID)))
	if err != nil {
		return nil, err
	}
	view, err := message.MarshalAgentPromptJSON()
	return json.RawMessage(view), err
}
