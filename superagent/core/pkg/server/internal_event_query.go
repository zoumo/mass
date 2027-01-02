package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

// Expansion choices belong to delivery. Public reads retain order and duplicates.
const publicEventRefs = `(SELECT json_group_array(json_object('kind',value->>'$.kind','id',value->>'$.id'))
 FROM json_each(refs))`

// Project only collaboration facts, without trusted diagnostics or summaries.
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
	Cursor   eventSelector `json:"cursor"`
	Limit    int           `json:"limit"`
}

func (s *Store) queryEvents(ctx context.Context, b sessionpkg.SessionBinding, id string, args eventListArgs) (any, error) {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if errorCode(err) == "not_found" || err == nil &&
		(!sameBinding(current, b) || current.Generation != b.Generation || current.State != "ready" ||
			current.RetiredAt != "" || current.HandoffPending || current.ReplacementStarted || current.StartEventID != b.StartEventID) {
		return nil, model.Problem("stale_binding", "binding is no longer current")
	}
	if err != nil {
		return nil, err
	}
	switch current.Role {
	case "issue":
		issue, err := issuepkg.Read(ctx, tx, current.OwnerID)
		if err != nil {
			return nil, err
		}
		if issue.SessionBindingID != current.ID {
			return nil, model.Problem("stale_binding", "Issue binding changed")
		}
	case "ticket":
		if _, err := s.ticketForBinding(ctx, tx, current); err != nil {
			return nil, err
		}
	}
	participant := eventCursor{current.Role, current.EventRecipientID(), math.MaxInt64}
	replacement := current.PreviousSessionBindingID != "" && (current.Role == "issue" || current.Role == "ticket")
	if id != "" {
		query := `SELECT ` + agentEventColumns + ` FROM internal_events WHERE event_id=?`
		params := []any{id}
		if replacement {
			if args.TicketID != "" && (participant.Kind != "ticket" || string(args.TicketID) != participant.ID) {
				return nil, model.Problem("not_found", "event not found")
			}
			query += ` AND ((sender_kind=?2 AND sender_id=?3) OR (receiver_kind=?2 AND receiver_id=?3))`
			params = append(params, participant.Kind, participant.ID)
		}
		var seq int64
		var raw []byte
		err = tx.QueryRowContext(ctx, query, params...).Scan(&seq, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Problem("not_found", "event not found")
		}
		if err != nil {
			return nil, storageError()
		}
		if replacement && id == handoffEventID(current) {
			var summary sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT internal_info->>'$.replacementSummary' FROM internal_events
 WHERE event_id=? AND kind=? AND receiver_kind=? AND receiver_id=?`,
				id, sessionHandoffKind, participant.Kind, participant.ID).Scan(&summary); err != nil {
				return nil, storageError()
			}
			if !summary.Valid || !fitsReplacementPrompt(summary.String) {
				return nil, model.Problem("unavailable", "replacement summary is not ready")
			}
			var event map[string]json.RawMessage
			if err := json.Unmarshal(raw, &event); err != nil {
				return nil, storageError()
			}
			content, err := json.Marshal(ticketpkg.Markdown(summary.String))
			if err != nil {
				return nil, storageError()
			}
			event["content"] = content
			return event, nil
		}
		if s.telemetry.tracesEnabled {
			addTraceLinks(ctx, internalEnqueue.links(ctx, tx, nil, id, 0))
		}
		return json.RawMessage(raw), nil
	}
	c := participant
	switch {
	case args.IssueID != "" && args.TicketID != "":
		return nil, model.Problem("invalid_argument", "issueId and ticketId are mutually exclusive")
	case args.IssueID != "":
		c.Kind, c.ID = "issue", string(args.IssueID)
	case args.TicketID != "":
		c.Kind, c.ID = "ticket", string(args.TicketID)
	}
	if replacement && c != participant {
		return nil, model.Problem("invalid_argument", "replacement binding can only select its own participant")
	}
	if args.IssueID != "" {
		if _, err := issuepkg.Read(ctx, tx, c.ID); err != nil {
			return nil, err
		}
	}
	if args.TicketID != "" {
		ticket, err := readTicket(ctx, tx, c.ID)
		if err != nil {
			return nil, err
		}
		markMCPTicketTarget(ctx, ticket.ID)
	}
	limit := args.Limit
	if args.Cursor != "" {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(string(args.Cursor))
		var next eventCursor
		if err != nil || base64.RawURLEncoding.EncodeToString(raw) != string(args.Cursor) ||
			decodeStrict(raw, &next) != nil || next.Kind != c.Kind || next.ID != c.ID || next.Before < 1 || next.Before == math.MaxInt64 {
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
