package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
)

// Expansion choices belong to delivery. Public reads retain order and duplicates.
const publicEventRefs = `(SELECT json_group_array(json_object('kind',value->>'$.kind','id',value->>'$.id'))
 FROM json_each(refs))`

// Project only collaboration facts. Neither query reads internal_info.
const agentEventColumns = `seq,json_object('seq',seq,'event_id',event_id,'kind',kind,'created_at',created_at,
 'sender_kind',sender_kind,'sender_id',sender_id,'receiver_kind',receiver_kind,'receiver_id',receiver_id,
 'content',json(content),'refs',` + publicEventRefs + `,'requires_delivery',json(CASE WHEN requires_delivery THEN 'true' ELSE 'false' END),
 'delivery_status',delivery_status,'sent_at',sent_at)`

// Bound each index walk before merging. UNION removes a self-addressed event
// before the extra row is used to decide whether a continuation exists.
const participantEventsSQL = `SELECT ` + agentEventColumns + ` FROM internal_events WHERE seq IN (
 SELECT seq FROM (SELECT seq FROM internal_events WHERE sender_kind=?1 AND sender_id=?2 AND seq<?3 ORDER BY seq DESC LIMIT ?4)
 UNION
 SELECT seq FROM (SELECT seq FROM internal_events WHERE receiver_kind=?1 AND receiver_id=?2 AND seq<?3 ORDER BY seq DESC LIMIT ?4)
) ORDER BY seq DESC LIMIT ?4`

type eventPage struct {
	Events     []json.RawMessage `json:"events"`
	NextCursor string            `json:"nextCursor,omitempty"`
}

type eventCursor struct {
	Kind   string
	ID     string
	Before int64
}

func (s *Store) queryEvents(ctx context.Context, b SessionBinding, ticketID, id, token string, limit int) (any, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}
	c := eventCursor{b.Role, b.eventRecipientID(), math.MaxInt64}
	if ticketID != "" {
		if b.Role != "issue" {
			return nil, problem("forbidden", "only Issue may select a Ticket")
		}
		if _, err := issueTicket(ctx, tx, b, ticketID); err != nil {
			return nil, err
		}
		c.Kind, c.ID = "ticket", ticketID
	}
	if id != "" {
		var seq int64
		var raw []byte
		err = tx.QueryRowContext(ctx, `SELECT `+agentEventColumns+` FROM internal_events WHERE event_id=?3 AND
 ((sender_kind=?1 AND sender_id=?2) OR (receiver_kind=?1 AND receiver_id=?2))`, c.Kind, c.ID, id).Scan(&seq, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, problem("not_found", "event is unavailable to this role")
		}
		if err != nil {
			return nil, storageError()
		}
		if s.telemetry.tracesEnabled {
			addTraceLinks(ctx, internalEnqueue.links(ctx, tx, nil, id, 0))
		}
		return json.RawMessage(raw), nil
	}
	if token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		var next eventCursor
		if err != nil || decodeStrict(raw, &next) != nil || next.Kind != c.Kind || next.ID != c.ID || next.Before < 1 {
			return nil, problem("invalid_argument", "invalid or mismatched cursor")
		}
		c = next
	}
	rows, err := tx.QueryContext(ctx, participantEventsSQL, c.Kind, c.ID, c.Before, limit+1)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	page := eventPage{Events: []json.RawMessage{}}
	for rows.Next() {
		if len(page.Events) == limit {
			raw, err := json.Marshal(c)
			if err != nil {
				return nil, storageError()
			}
			page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		var raw []byte
		if err := rows.Scan(&c.Before, &raw); err != nil {
			return nil, storageError()
		}
		page.Events = append(page.Events, json.RawMessage(raw))
	}
	if rows.Err() != nil {
		return nil, storageError()
	}
	return page, nil
}
