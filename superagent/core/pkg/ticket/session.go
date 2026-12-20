package ticket

import (
	"context"
	"database/sql"
	"encoding/json"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// QueryBound reads the current Ticket owned by a Ticket Session or a granted
// Trigger Message without exposing storage details to the MCP adapter.
func (s *Service) QueryBound(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (any, error) {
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
	tx, err := s.persistence.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	value, _, err := s.CurrentBound(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	if tool == "get_ticket" {
		return WorkReceipt{Ticket: value}, nil
	}
	if err := checkTicketGrant(ctx, tx, value, query.MessageID); err != nil {
		return nil, err
	}
	message, err := ReadTriggerMessage(ctx, tx, query.MessageID)
	if err != nil {
		return nil, err
	}
	view, err := message.MarshalAgentPromptJSON()
	return json.RawMessage(view), err
}

func checkTicketGrant(ctx context.Context, tx *sql.Tx, t Ticket, id string) error {
	var granted bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM internal_events e, json_each(e.refs) ref
 WHERE e.receiver_kind='ticket' AND e.receiver_id=? AND e.sender_kind='issue' AND e.sender_id=?
 AND e.kind IN (?,?,?) AND ref.value->>'$.kind'=? AND ref.value->>'$.id'=?)`,
		t.ID, t.IssueID, delivery.TicketSessionStartedKind, delivery.TicketSessionUpdateKind, delivery.ContextSupplementKind, delivery.MessageRefKind, id).Scan(&granted)
	if err != nil {
		return storageError()
	}
	if !granted {
		return model.Problem("not_found", "Trigger Message was not granted to this Ticket")
	}
	return nil
}

func checkReplyRef(ctx context.Context, tx *sql.Tx, t Ticket, ref EventReference) error {
	switch ref.Kind {
	case delivery.MessageRefKind:
		return checkTicketGrant(ctx, tx, t, ref.ID)
	case "internal_event":
		return delivery.CheckEventRef(ctx, tx, ref.ID)
	default:
		return model.Problem("invalid_argument", "unsupported Ticket reference")
	}
}
