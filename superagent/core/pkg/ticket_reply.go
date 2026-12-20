package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type ReplyIssueRequest struct {
	OperationID string                  `json:"operationId,omitempty"`
	Content     model.StructuredContent `json:"content"`
	Refs        []EventReference        `json:"refs,omitempty"`
}

type ReplyReceipt struct {
	EventID string `json:"event_id"`
}

// Only work and context sent by the owning Issue grant message access.
// The grant belongs to the Ticket across Session replacements.
func checkTicketGrant(ctx context.Context, tx *sql.Tx, t Ticket, id string) error {
	var granted bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM internal_events e, json_each(e.refs) ref
 WHERE e.receiver_kind='ticket' AND e.receiver_id=? AND e.sender_kind='issue' AND e.sender_id=?
 AND e.kind IN (?,?,?) AND ref.value->>'$.kind'=? AND ref.value->>'$.id'=?)`,
		t.ID, t.IssueID, ticketSessionStarted, ticketSessionUpdateKind, contextSupplement, delivery.MessageRefKind, id).Scan(&granted)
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
		return checkInternalEventRef(ctx, tx, ref.ID)
	default:
		return model.Problem("invalid_argument", "unsupported Ticket reference")
	}
}

func (s *Store) replyIssue(ctx context.Context, b SessionBinding, raw []byte) (json.RawMessage, error) {
	if b.Role != "ticket" {
		return nil, model.Problem("forbidden", "only Ticket can reply to Issue")
	}
	var r ReplyIssueRequest
	if err := decodeTicketInput(raw, "reply_issue", &r); err != nil {
		return nil, err
	}
	if err := r.Content.Normalize(); err != nil {
		return nil, err
	}
	if r.OperationID == "" {
		r.OperationID = model.NewID("reply")
	}
	return s.commitWork(ctx, b, "reply_issue", r.OperationID, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		t, current, err := currentBoundTicket(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		receipt := ReplyReceipt{EventID: model.CreationKey("evt", b.ID, r.OperationID)}
		digest := model.CreationDigest(r)
		var prior struct {
			Digest string `json:"digest"`
		}
		err = readJSON(ctx, tx, "SELECT internal_info FROM internal_events WHERE event_id=?", &prior, receipt.EventID)
		if err == nil {
			if prior.Digest != digest {
				return nil, model.Problem("conflict", "operationId already used for another reply")
			}
			return receipt, nil
		}
		if errorCode(err) != "not_found" {
			return nil, err
		}
		for _, ref := range r.Refs {
			if err := checkReplyRef(ctx, tx, t, ref); err != nil {
				return nil, err
			}
		}
		facts := map[string]string{"digest": digest, "sessionBindingId": current.ID}
		var dispatchID string
		err = tx.QueryRowContext(ctx, latestDispatch, current.OwnerID, current.ID, current.SessionID, current.SessionUID, current.StartEventID).Scan(&dispatchID)
		if err == nil {
			facts["dispatchEventId"] = dispatchID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		info, err := json.Marshal(facts)
		if err != nil {
			return nil, err
		}
		event := internalEvent{
			ID: receipt.EventID, Kind: ticketReplyKind, Sender: eventIdentity{Kind: "ticket", TicketID: t.ID},
			Recipient: eventIdentity{Kind: "issue", IssueID: t.IssueID}, Content: &r.Content, Refs: r.Refs, InternalInfo: info,
		}
		if err := enqueueInternalEvent(ctx, tx, event); err != nil {
			return nil, err
		}
		// Publish the reply to incremental Ticket readers without changing the work revision.
		if err := saveTicket(ctx, tx, &t); err != nil {
			return nil, err
		}
		if current.ReminderEventID != "" {
			if err := supersedeInternalEvent(ctx, tx, current.ReminderEventID); err != nil {
				return nil, err
			}
			current.ReminderEventID = ""
		}
		return receipt, saveBindingBody(ctx, tx, current)
	})
}
