package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// The same event kinds drive the conversation sidebar and timeline.
const conversationKind = `CASE
 WHEN kind='routed_message' THEN CASE sender_kind WHEN 'router' THEN 'router_routed' ELSE 'thread_direct' END
 WHEN kind IN ('ticket_session_started','ticket_session_update','context_supplement') AND receiver_kind='ticket' THEN 'ticket_session_dispatch'
 WHEN kind IN ('ticket_created','ticket_reply') THEN kind END`

const conversationIssues = `WITH recent AS (
 SELECT CASE WHEN sender_kind='issue' THEN sender_id ELSE receiver_id END AS issue_id,max(created_at) AS last_message_at
 FROM internal_events WHERE seq<=:internalEvents AND (sender_kind='issue' OR receiver_kind='issue')
 AND (` + conversationKind + `) IS NOT NULL AND kind<>'ticket_created' GROUP BY issue_id),
 ranked AS (
  SELECT t.id,t.title,t.status,t.created_at,r.last_message_at,
   CASE WHEN r.last_message_at IS NULL THEN '0'||t.created_at ELSE '1'||r.last_message_at END AS sort_at
  FROM work_items t LEFT JOIN recent r ON r.issue_id=t.id WHERE t.type='issue' AND t.seq<=:issues
   AND (:search='' OR instr(lower(t.title),:search)>0 OR instr(lower(t.id),:search)>0)
 )
 SELECT json_patch(json_object('id',id,'title',title,
  'status',status,'createdAt',created_at),json_object('lastMessageAt',last_message_at)),sort_at,id
 FROM ranked WHERE (:afterAt='' OR (sort_at,id)<(:afterAt,:afterID))
 ORDER BY sort_at DESC,id DESC LIMIT :limit`

type activityCursor struct {
	Issue          string
	Search         string
	Filter         string
	View           string
	Issues         int64
	InternalEvents int64
	At             string
	ID             string
}

// Match each side before merging so a self-addressed transition appears once.
// Only enrich the requested page with Ticket titles, message text and traces.
const activityPage = `WITH events AS NOT MATERIALIZED (
 SELECT seq,event_id,kind,created_at,sender_kind,sender_id,receiver_kind,receiver_id,refs,
 content,delivery_status,attempts,internal_info,CASE WHEN :view='conversation' THEN ` + conversationKind + ` ELSE kind END AS activity_kind,
 CASE WHEN sender_kind='ticket' THEN sender_id WHEN receiver_kind='ticket' THEN receiver_id
 WHEN kind='ticket_execution_unconfirmed' AND refs->>'$[0].kind'='ticket' THEN refs->>'$[0].id' END AS ticket_id,
 CASE WHEN kind IN ('routed_message','route_request') THEN refs->>'$[0].id' END AS message_id
 FROM internal_events WHERE seq<:before
 AND CASE WHEN :view='conversation' THEN activity_kind IS NOT NULL AND (:filter='all' OR activity_kind=:filter)
 ELSE :filter='all' OR (:filter='message' AND message_id IS NOT NULL) OR (:filter='ticket' AND ticket_id IS NOT NULL) END
 AND (:event='' OR activity_kind||'/'||event_id=:event)
), page AS (
 SELECT * FROM (SELECT * FROM events WHERE sender_kind='issue' AND sender_id=:issue ORDER BY seq DESC LIMIT :limit)
 UNION
 SELECT * FROM (SELECT * FROM events WHERE receiver_kind='issue' AND receiver_id=:issue ORDER BY seq DESC LIMIT :limit)
 UNION
 SELECT * FROM (SELECT e.* FROM work_items owned JOIN events e ON e.receiver_kind='ticket' AND e.receiver_id=owned.id
 WHERE :view='' AND owned.type='ticket' AND owned.parent_id=:issue AND e.sender_kind='core' AND e.delivery_status IS NULL
 AND e.internal_info->>'$.source'='board' ORDER BY e.seq DESC LIMIT :limit)
 ORDER BY seq DESC LIMIT :limit)
 SELECT d.seq,json_patch(json_object(
 'id',d.activity_kind||'/'||d.event_id,'seq',d.seq,'eventId',d.event_id,'kind',d.activity_kind,'at',d.created_at,
 'issueId',:issue,'sender_kind',d.sender_kind,'sender_id',d.sender_id,'receiver_kind',d.receiver_kind,'receiver_id',d.receiver_id,
 'refs',` + publicEventRefs + `),
 json_object('ticketId',d.ticket_id,'messageId',d.message_id,'threadId',trigger_messages.thread_id,
 'title',coalesce(t.title,substr(` + observerMessagePreview + `,1,120)),
 'summary',substr(coalesce(d.content->>'$.data.text',d.content->>'$.data.prompt',` + observerMessagePreview + `),1,240),
 'content',json(d.content),'status',d.delivery_status,
 'dispatchKind',CASE WHEN d.activity_kind='ticket_session_dispatch' THEN d.kind END,
 'returnedEventId',CASE WHEN d.kind='route_request' THEN d.refs->>'$[1].id' END,
 'sessionBindingId',CASE WHEN d.kind='ticket_reply' THEN d.internal_info->>'$.sessionBindingId'
 WHEN d.receiver_kind='ticket' THEN coalesce(d.attempts->>'$[#-1].bindingId',
 CASE WHEN d.kind='ticket_session_started' THEN coalesce(d.internal_info->>'$.result.sessionBinding.id',(SELECT id FROM session_bindings
 WHERE role='ticket' AND owner_id=d.receiver_id AND body->>'$.startEventId'=d.event_id)) END) END,
 'traceAssociations',`

const activityFrom = `)) FROM page d
 LEFT JOIN work_items t ON t.type='ticket' AND t.id=d.ticket_id AND t.parent_id=:issue
 LEFT JOIN trigger_messages ON trigger_messages.id=d.message_id ORDER BY d.seq DESC`

func (s *Store) issueActivity(ctx context.Context, q url.Values) (model.Page, error) {
	p := model.Page{Items: []json.RawMessage{}}
	c := activityCursor{Issue: q.Get("issueId"), Search: strings.ToLower(strings.TrimSpace(q.Get("search"))), Filter: q.Get("filter"), View: q.Get("view")}
	if c.Filter == "" {
		c.Filter = "all"
	}
	event, token := q.Get("eventId"), q.Get("cursor")
	valid := c.Filter == "all"
	switch c.View {
	case "conversation":
		valid = valid || c.Filter == "router_routed" || c.Filter == "thread_direct" || c.Filter == "ticket_created" || c.Filter == "ticket_session_dispatch" || c.Filter == "ticket_reply"
	case "":
		valid = valid || c.Filter == "message" || c.Filter == "ticket"
	default:
		valid = false
	}
	if !valid || (q.Get("order") != "" && q.Get("order") != "newest") || (event != "" && (token != "" || c.Filter != "all")) {
		return p, model.Problem("invalid_argument", "invalid activity scope or filter")
	}
	limit := 20
	if raw := q.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			return p, model.Problem("invalid_argument", "limit must be between 1 and 200")
		}
	}
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if token != "" {
		data, err := base64.RawURLEncoding.DecodeString(token)
		var next activityCursor
		if err != nil || decodeStrict(data, &next) != nil || next.Issue != c.Issue || next.Search != c.Search || next.View != c.View || next.Filter != c.Filter || (c.Issue != "" && next.InternalEvents < 1) || (c.Issue == "" && (next.At == "" || next.ID == "")) {
			return p, model.Problem("invalid_argument", "invalid or mismatched activity cursor")
		}
		c = next
	}
	args := []any{sql.Named("limit", limit+1)}
	query := conversationIssues
	if c.Issue == "" {
		if token == "" {
			err = tx.QueryRowContext(ctx, `SELECT (SELECT coalesce(max(seq),0) FROM work_items WHERE type='issue'),(SELECT coalesce(max(seq),0) FROM internal_events)`).Scan(&c.Issues, &c.InternalEvents)
			if err != nil {
				return p, storageError()
			}
		}
		args = append(args, sql.Named("issues", c.Issues), sql.Named("internalEvents", c.InternalEvents), sql.Named("search", c.Search), sql.Named("afterAt", c.At), sql.Named("afterID", c.ID))
	} else {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM work_items WHERE type='issue' AND id=?)", c.Issue).Scan(&exists); err != nil {
			return p, storageError()
		}
		if !exists {
			return p, model.Problem("not_found", "Issue not found")
		}
		if token == "" {
			c.InternalEvents = math.MaxInt64
		}
		traces := "NULL"
		if s.hasTraceAssociations() {
			traces = observerTraceList("internal-events", "d.event_id")
		}
		query = activityPage + traces + activityFrom
		args = append(args, sql.Named("issue", c.Issue), sql.Named("before", c.InternalEvents), sql.Named("filter", c.Filter), sql.Named("view", c.View), sql.Named("event", event))
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return p, storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(p.Items) == limit {
			data, err := json.Marshal(c)
			if err != nil {
				return p, storageError()
			}
			p.NextCursor = base64.RawURLEncoding.EncodeToString(data)
			break
		}
		var raw []byte
		if c.Issue == "" {
			err = rows.Scan(&raw, &c.At, &c.ID)
		} else {
			err = rows.Scan(&c.InternalEvents, &raw)
		}
		if err != nil {
			return p, storageError()
		}
		p.Items = append(p.Items, raw)
	}
	if err := rows.Err(); err != nil {
		return p, storageError()
	}
	if event != "" && len(p.Items) == 0 {
		return p, model.Problem("not_found", "Issue activity event not found")
	}
	return p, nil
}
