package ticket

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const latestDispatch = `SELECT event_id FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND kind IN ('ticket_session_started','ticket_session_update')
 AND delivery_status IN ('sent','dispatching') AND attempts->>'$[#-1].bindingId'=?
 AND attempts->>'$[#-1].sessionId'=? AND attempts->>'$[#-1].sessionUid'=?
 AND seq>=coalesce((SELECT seq FROM internal_events WHERE event_id=?),0)
 ORDER BY seq DESC LIMIT 1`

func (s *Service) replyIssue(ctx context.Context, b sessionpkg.SessionBinding, raw []byte) (json.RawMessage, error) {
	if b.Role != "ticket" {
		return nil, model.Problem("forbidden", "only Ticket can reply to Issue")
	}
	var r ReplyIssueRequest
	if err := DecodeInput(raw, "reply_issue", &r); err != nil {
		return nil, err
	}
	if err := r.Content.Normalize(); err != nil {
		return nil, err
	}
	if r.OperationID == "" {
		r.OperationID = model.NewID("reply")
	}
	return s.commit(ctx, b, "reply_issue", r.OperationID, func(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (any, error) {
		t, current, err := s.CurrentBound(ctx, tx, b)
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
		event := delivery.Event{
			ID: receipt.EventID, Kind: ticketReplyKind, Sender: delivery.Identity{Kind: "ticket", TicketID: t.ID},
			Recipient: delivery.Identity{Kind: "issue", IssueID: t.IssueID}, Content: &r.Content, Refs: deliveryReferences(r.Refs), InternalInfo: info,
		}
		if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
			return nil, err
		}
		// Publish the reply to incremental Ticket readers without changing the work revision.
		item := storage.WorkItem{ID: t.ID, CreatedAt: t.CreatedAt, Revision: t.Revision}
		if err := item.Touch(ctx, tx, "ticket"); err != nil {
			return nil, err
		}
		if current.ReminderEventID != "" {
			if err := delivery.SupersedeEvent(ctx, tx, current.ReminderEventID); err != nil {
				return nil, err
			}
			current.ReminderEventID = ""
		}
		return receipt, s.saveBindingBody(ctx, tx, current)
	})
}
