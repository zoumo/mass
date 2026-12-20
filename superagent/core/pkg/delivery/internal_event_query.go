package delivery

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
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

// An explicit empty or null selector must never fall back to the caller.
type eventSelector string

func (s *eventSelector) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
		return model.Problem("invalid_argument", "expected a non-empty string")
	}
	*s = eventSelector(value)
	return nil
}

type eventListArgs struct {
	IssueID  eventSelector `json:"issueId"`
	TicketID eventSelector `json:"ticketId"`
	Cursor   string        `json:"cursor"`
	Limit    int           `json:"limit"`
}

func (s *Service) queryEvents(ctx context.Context, b Binding, id string, args eventListArgs) (any, error) {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}
	if id != "" {
		var seq int64
		var raw []byte
		err = tx.QueryRowContext(ctx, `SELECT `+agentEventColumns+` FROM internal_events WHERE event_id=?`, id).Scan(&seq, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Problem("not_found", "event not found")
		}
		if err != nil {
			return nil, storageError()
		}
		return json.RawMessage(raw), nil
	}
	c := eventCursor{b.Role, b.RecipientID(), math.MaxInt64}
	switch {
	case args.IssueID != "" && args.TicketID != "":
		return nil, model.Problem("invalid_argument", "issueId and ticketId are mutually exclusive")
	case args.IssueID != "":
		c.Kind, c.ID = "issue", string(args.IssueID)
		if _, err := readIssue(ctx, tx, c.ID); err != nil {
			return nil, err
		}
	case args.TicketID != "":
		c.Kind, c.ID = "ticket", string(args.TicketID)
		ticket, err := readTicket(ctx, tx, c.ID)
		if err != nil {
			return nil, err
		}
		if s.hooks.MarkTicketTarget != nil {
			s.hooks.MarkTicketTarget(ctx, ticket.ID)
		}
	}
	limit := args.Limit
	if args.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(args.Cursor)
		var next eventCursor
		if err != nil || json.Unmarshal(raw, &next) != nil || next.Kind != c.Kind || next.ID != c.ID || next.Before < 1 {
			return nil, model.Problem("invalid_argument", "invalid or mismatched cursor")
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

func (s *Service) QueryEvents(ctx context.Context, b Binding, id string, q EventQuery) (any, error) {
	return s.queryEvents(ctx, b, id, eventListArgs{IssueID: eventSelector(q.IssueID), TicketID: eventSelector(q.TicketID), Cursor: q.Cursor, Limit: q.Limit})
}
