package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// Both the sidebar and timeline use these same facts. Scope and sequence
// fences apply before filtering, ranking and pagination.
const conversationEvents = `
 SELECT d.issue_id,
 CASE json_extract(d.sender,'$.kind') WHEN 'router' THEN 'router_routed' ELSE 'thread_direct' END,
 d.created_at,d.event_id,
 json_object('actor',json_extract(d.sender,'$.kind'),'recipient','issue',
  'messageId',d.message_id,'eventId',d.event_id,'threadId',trigger_messages.thread_id,
  'summary',substr(` + observerMessagePreview + `,1,240),'status',d.status)
 FROM routing_events d LEFT JOIN trigger_messages ON trigger_messages.id=d.message_id
 WHERE d.kind='routed_message' AND json_extract(d.recipient,'$.kind')='issue'
  AND json_extract(d.sender,'$.kind') IN ('router','core') AND d.seq<=:internalEvents
  AND (:issue='' OR d.issue_id=:issue)
 UNION ALL
 SELECT i.issue_id,'ticket_created',i.created_at,i.id,
 json_object('actor','issue','ticketId',i.id,'title',json_extract(i.body,'$.title'))
 FROM tickets i WHERE i.seq<=:tickets AND (:issue='' OR i.issue_id=:issue)
 UNION ALL
 SELECT i.issue_id,'ticket_session_dispatch',d.created_at,d.event_id,
 json_object('actor',json_extract(d.sender,'$.kind'),'recipient','ticket','eventId',d.event_id,'ticketId',i.id,
  'sessionBindingId',b.id,'title',json_extract(i.body,'$.title'),
  'summary',substr(coalesce(json_extract(d.content,'$.data.text'),json_extract(d.content,'$.data.prompt'),
    json_extract(d.body,'$.instruction')),1,240),
  'content',json(d.content),
  'status',d.status,
  'dispatchKind',CASE WHEN d.kind='ticket_session_update' AND d.event_id GLOB 'goal-update_*' THEN 'goal_notification' ELSE d.kind END)
 FROM internal_events d
 JOIN session_bindings b ON b.role='ticket' AND b.id=json_extract(d.recipient,'$.session_binding_id')
 JOIN tickets i ON i.id=b.owner_id AND i.id=json_extract(d.refs,'$[0].id')
 WHERE d.kind IN ('ticket_session_started','ticket_session_update','context_supplement')
  AND ((json_extract(d.sender,'$.kind')='issue' AND json_extract(d.sender,'$.issue_id')=i.issue_id)
   OR (json_extract(d.sender,'$.kind')='core' AND d.kind='ticket_session_started'))
  AND json_extract(d.recipient,'$.kind')='ticket' AND json_extract(d.refs,'$[0].kind')='ticket'
  AND d.rowid<=:internalEvents AND i.seq<=:tickets AND (:issue='' OR i.issue_id=:issue)
 UNION ALL
 SELECT issue_id,'report',report->>'$.createdAt',report->>'$.id',
 json_object('actor','ticket','recipient','issue','reportId',report->>'$.id','ticketId',ticket_id,
  'sessionBindingId',report->>'$.sessionBindingId','historical',json(report->'$.historical'),
  'title',title,'reportKind',report->>'$.kind','summary',substr(report->>'$.summary',1,240),
  'eventId',report->>'$.eventId') FROM report_facts`

const conversationFacts = `events(issue_id,kind,at,ref,detail) AS (` + conversationEvents + `),
 facts AS (SELECT *,kind||'/'||ref AS event_id FROM events)`

const conversationPage = scopedReportFacts + conversationFacts + `
 , page AS (SELECT * FROM facts WHERE (:filter='all' OR kind=:filter) AND (:event='' OR event_id=:event)
  AND (:afterAt='' OR (at,event_id)<(:afterAt,:afterID))
 ORDER BY at DESC,event_id DESC LIMIT :limit)`

const (
	conversationBody     = `json_patch(json_object('id',event_id,'kind',kind,'issueId',issue_id,'at',at),detail)`
	conversationTimeline = conversationPage + ` SELECT ` + conversationBody + `,at,event_id FROM page ORDER BY at DESC,event_id DESC`
)

var (
	ticketCreationTracesSQL        = observerTraceList("tickets", "page.ref")
	conversationEventTracesSQL     = observerTraceList("internal-events", "json_extract(page.detail,'$.eventId')")
	conversationTimelineWithTraces = conversationPage + `
 SELECT json_set(` + conversationBody + `,
  '$.traceAssociations',json(CASE WHEN kind='ticket_created' THEN ` + ticketCreationTracesSQL + `
  ELSE ` + conversationEventTracesSQL + ` END)),at,event_id
 FROM page ORDER BY at DESC,event_id DESC`
)

const conversationIssues = allReportFacts + conversationFacts + `,
 recent AS (SELECT issue_id,max(at) AS last_message_at FROM facts WHERE kind<>'ticket_created' GROUP BY issue_id),
 ranked AS (
  SELECT t.id,t.body,t.created_at,r.last_message_at,
   CASE WHEN r.last_message_at IS NULL THEN '0'||t.created_at ELSE '1'||r.last_message_at END AS sort_at
  FROM issues t LEFT JOIN recent r ON r.issue_id=t.id WHERE t.seq<=:issues
   AND (:search='' OR instr(lower(json_extract(t.body,'$.title')),:search)>0 OR instr(lower(t.id),:search)>0)
 )
 SELECT json_patch(json_object('id',id,'title',json_extract(body,'$.title'),
  'status',json_extract(body,'$.status'),'createdAt',created_at),json_object('lastMessageAt',last_message_at)),sort_at,id
 FROM ranked WHERE (:afterAt='' OR (sort_at,id)<(:afterAt,:afterID))
 ORDER BY sort_at DESC,id DESC LIMIT :limit`

type conversationScope struct {
	Issue  string `json:"issue,omitempty"`
	Search string `json:"search,omitempty"`
	Filter string `json:"filter"`
}

type conversationCursor struct {
	conversationScope
	Issues         int64  `json:"issues"`
	Tickets        int64  `json:"tickets"`
	InternalEvents int64  `json:"internalEvents"`
	Version        int    `json:"version"`
	At             string `json:"at"`
	ID             string `json:"id"`
}

func (s *Store) issueConversation(ctx context.Context, q url.Values) (Page, error) {
	p := Page{Items: []json.RawMessage{}}
	scope := conversationScope{Issue: q.Get("issueId"), Search: strings.ToLower(strings.TrimSpace(q.Get("search"))), Filter: q.Get("filter")}
	if scope.Filter == "" {
		scope.Filter = "all"
	}
	event := q.Get("eventId")
	cursorToken := q.Get("cursor")
	switch scope.Filter {
	case "all", "router_routed", "thread_direct", "ticket_created", "ticket_session_dispatch", "report":
	default:
		return p, problem("invalid_argument", "invalid Issue conversation filter")
	}
	if (scope.Issue == "" && (event != "" || scope.Filter != "all")) || (scope.Issue != "" && scope.Search != "") ||
		(event != "" && (cursorToken != "" || scope.Filter != "all")) {
		return p, problem("invalid_argument", "invalid Issue conversation scope or filter")
	}
	limit := 20
	if raw := q.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			return p, problem("invalid_argument", "limit must be between 1 and 200")
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	c := conversationCursor{Version: reportTimelineVersion, conversationScope: scope}
	if cursorToken != "" {
		var next conversationCursor
		data, err := base64.RawURLEncoding.DecodeString(cursorToken)
		if err != nil || json.Unmarshal(data, &next) != nil || next.conversationScope != scope || next.At == "" || next.ID == "" {
			return p, problem("invalid_argument", "invalid or mismatched Issue conversation cursor")
		}
		if next.Version != reportTimelineVersion {
			return p, problem("invalid_argument", "Issue conversation cursor expired; restart from the first page")
		}
		c = next
	} else if err := tx.QueryRowContext(ctx, `SELECT
 (SELECT coalesce(max(seq),0) FROM issues),
 (SELECT coalesce(max(seq),0) FROM tickets),
 (SELECT coalesce(max(rowid),0) FROM internal_events)`).Scan(&c.Issues, &c.Tickets, &c.InternalEvents); err != nil {
		return p, storageError()
	}
	query := conversationIssues
	args := []any{
		sql.Named("issue", scope.Issue), sql.Named("tickets", c.Tickets), sql.Named("internalEvents", c.InternalEvents),
		sql.Named("afterAt", c.At), sql.Named("afterID", c.ID), sql.Named("limit", limit+1),
	}
	if scope.Issue == "" {
		args = append(args, sql.Named("issues", c.Issues), sql.Named("search", scope.Search))
	} else {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM issues WHERE id=?)", scope.Issue).Scan(&exists); err != nil {
			return p, storageError()
		}
		if !exists {
			return p, problem("not_found", "Issue not found")
		}
		query = conversationTimeline
		if s.hasTraceAssociations {
			query = conversationTimelineWithTraces
		}
		args = append(args, sql.Named("filter", scope.Filter), sql.Named("event", event))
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
		if err := rows.Scan(&raw, &c.At, &c.ID); err != nil {
			return p, storageError()
		}
		p.Items = append(p.Items, raw)
	}
	if err := rows.Err(); err != nil {
		return p, storageError()
	}
	if event != "" && len(p.Items) == 0 {
		return p, problem("not_found", "Issue conversation event not found")
	}
	return p, nil
}
