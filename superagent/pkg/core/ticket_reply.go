package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type ReplyIssueRequest struct {
	OperationID string            `json:"operationId,omitempty"`
	Content     StructuredContent `json:"content"`
	Refs        []EventReference  `json:"refs,omitempty"`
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
		t.ID, t.IssueID, ticketSessionStarted, ticketSessionUpdateKind, contextSupplement, messageRefKind, id).Scan(&granted)
	if err != nil {
		return storageError()
	}
	if !granted {
		return problem("not_found", "Trigger Message was not granted to this Ticket")
	}
	return nil
}

func checkReplyRef(ctx context.Context, tx *sql.Tx, t Ticket, ref EventReference) error {
	switch ref.Kind {
	case messageRefKind:
		return checkTicketGrant(ctx, tx, t, ref.ID)
	case "internal_event":
		var found int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM internal_events WHERE event_id=?1 AND
 ((sender_kind='ticket' AND sender_id=?2) OR (receiver_kind='ticket' AND receiver_id=?2))`, ref.ID, t.ID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return problem("not_found", "event is unavailable to this Ticket")
		}
		if err != nil {
			return storageError()
		}
		return nil
	default:
		return problem("invalid_argument", "unsupported Ticket reference")
	}
}

func (s *Store) replyIssue(ctx context.Context, b SessionBinding, raw []byte) (json.RawMessage, error) {
	if b.Role != "ticket" {
		return nil, problem("forbidden", "only Ticket can reply to Issue")
	}
	var r ReplyIssueRequest
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	if err := r.Content.normalize(); err != nil {
		return nil, err
	}
	if r.OperationID == "" {
		r.OperationID = newID("reply")
	}
	return s.commitWork(ctx, b, "reply_issue", r.OperationID, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		t, current, err := currentBoundTicket(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		receipt := ReplyReceipt{EventID: creationKey("evt", b.ID, r.OperationID)}
		digest := creationDigest(r)
		var prior struct {
			Digest string `json:"digest"`
		}
		err = readJSON(ctx, tx, "SELECT internal_info FROM internal_events WHERE event_id=?", &prior, receipt.EventID)
		if err == nil {
			if prior.Digest != digest {
				return nil, problem("conflict", "operationId already used for another reply")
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
		// Admission alone cannot move a reply away from the previous work.
		// With no previous work, the first in-flight request is unambiguous.
		accepted, hasReceipt := s.acceptedTicketInputs.Load(current.ID)
		if hasReceipt || current.WorkObservation == nil {
			var workID, attemptID string
			err := tx.QueryRowContext(ctx, `SELECT event_id, attempts->>'$[#-1].id' FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status='dispatching' AND kind IN (?,?)
 AND attempts->>'$[#-1].bindingId'=? AND attempts->>'$[#-1].sessionId'=? AND attempts->>'$[#-1].sessionUid'=?
 AND (? IS NULL OR attempts->>'$[#-1].id'=?)
 ORDER BY seq DESC LIMIT 1`, t.ID, ticketSessionStarted, ticketSessionUpdateKind,
				current.ID, current.SessionID, current.SessionUID, accepted, accepted).Scan(&workID, &attemptID)
			if err == nil {
				facts["workEventId"], facts["executionEventId"], facts["attemptId"] = workID, workID, attemptID
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if o := current.WorkObservation; o != nil && facts["workEventId"] == "" {
			facts["workEventId"] = o.WorkEventID
			facts["attemptId"] = o.AttemptID
			facts["executionEventId"] = o.ExecutionEventID
			o.ReplyState, o.ReplyEventID = "received", receipt.EventID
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
