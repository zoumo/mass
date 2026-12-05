package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
)

// An Issue timeline reads several independent append sequences. Ticket lifecycle
// and blocker resolutions live inside mutable Ticket snapshots and have their
// own action timestamps. Capture both fences in the first read transaction.
type issueActivityCursor struct {
	Issue           string `json:"issue"`
	Filter          string `json:"filter"`
	Cutoff          string `json:"cutoff"`
	Tickets         int64  `json:"tickets"`
	SessionBindings int64  `json:"sessionBindings"`
	InternalEvents  int64  `json:"internalEvents"`
	Version         int    `json:"version"`
	At              string `json:"at"`
	ID              string `json:"id"`
}

const issueMessageEvents = `
 SELECT d.kind, d.created_at, d.event_id, NULL, json_extract(d.sender,'$.kind'),
 json_object('messageId',d.message_id,'title',substr(` + observerMessagePreview + `,1,120),
  'status',d.status,'eventId',d.event_id,'returnedEventId',d.returned_event_id)
 FROM routing_events d LEFT JOIN trigger_messages ON trigger_messages.id=d.message_id
 WHERE d.issue_id=:issue AND d.seq<=:internalEvents`

const issueTicketEvents = `
 SELECT 'ticket_created', i.created_at, i.id AS ref, i.id AS ticket_id, 'issue', '{}'
 FROM owned i
 UNION ALL
 SELECT 'ticket_session_started', x.created_at, x.id, x.owner_id, json_extract(d.sender,'$.kind'),
 json_object('sessionBindingId',x.id,'goalRevision',json_extract(x.body,'$.startGoalRevision'),
  'eventId',d.event_id,'status',d.status)
 FROM owned i JOIN session_bindings x ON x.role='ticket' AND x.owner_id=i.id LEFT JOIN internal_events d ON d.event_id=json_extract(x.body,'$.startEventId')
 WHERE x.seq<=:sessionBindings
 UNION ALL
 SELECT CASE WHEN d.event_id=json_extract(i.body,'$.latestRequirementsEventId') OR d.event_id GLOB 'goal-update_*'
  THEN 'goal_notification' ELSE d.kind END, d.created_at,d.event_id,i.id,json_extract(d.sender,'$.kind'),
 json_object('goalRevision',json_extract(d.refs,'$[0].goal_revision'),'eventId',d.event_id,
  'sessionBindingId',json_extract(d.recipient,'$.session_binding_id'),'status',d.status)
 FROM internal_events d JOIN owned i ON i.id=json_extract(d.refs,'$[0].id')
 WHERE d.rowid<=:internalEvents AND d.kind IN ('ticket_session_update','context_supplement')
  AND json_extract(d.refs,'$[0].kind')='ticket' AND json_extract(d.recipient,'$.kind')='ticket'
 UNION ALL
 SELECT 'report_submitted',report->>'$.createdAt',report->>'$.id',ticket_id,'ticket',
 json_object('reportId',report->>'$.id','sessionBindingId',report->>'$.sessionBindingId',
  'historical',json(report->'$.historical'),'goalRevision',report->>'$.goalRevision',
  'eventId',report->>'$.eventId','summary',substr(report->>'$.summary',1,160))
 FROM report_facts
 UNION ALL
 SELECT 'blocker_resolved',json_extract(b.value,'$.resolution.at'),json_extract(b.value,'$.id'),i.id,'issue',
 json_object('blockerId',json_extract(b.value,'$.id'))
 FROM owned i,json_each(i.body,'$.resolvedBlockers') b
 UNION ALL
 SELECT l.key,coalesce(json_extract(l.value,'$.completedAt'),json_extract(l.value,'$.at')),i.id AS ref,i.id AS ticket_id,'issue',
 json_object('sessionBindingId',json_extract(l.value,'$.sessionBindingId'))
 FROM owned i,json_each(i.body) l WHERE l.type='object' AND l.key IN ('completion','cancellation','reopening')
 UNION ALL
 SELECT 'ticket_snapshot',json_extract(i.body,'$.updatedAt'),i.id AS ref,i.id AS ticket_id,NULL,
 json_object('goalRevision',json_extract(i.body,'$.goalRevision'),'ticketStatus',json_extract(i.body,'$.status'))
 FROM owned i WHERE json_extract(i.body,'$.updatedAt')<>i.created_at AND (
   json_array_length(i.body,'$.blockers')>0 OR json_extract(i.body,'$.goalRevision')>1
   OR (json_extract(i.body,'$.status')='completed' AND json_extract(i.body,'$.completion') IS NULL)
   OR (json_extract(i.body,'$.status')='canceled' AND json_extract(i.body,'$.cancellation') IS NULL))`

func (s *Store) issueActivity(ctx context.Context, q url.Values) (Page, error) {
	p := Page{Items: []json.RawMessage{}}
	issue, filter := q.Get("issueId"), q.Get("filter")
	if filter == "" {
		filter = "all"
	}
	if issue == "" || q.Get("messageId") != "" || q.Get("threadId") != "" || q.Get("ticketId") != "" || (filter != "all" && filter != "message" && filter != "ticket") || (q.Get("order") != "" && q.Get("order") != "newest") {
		return p, problem("invalid_argument", "issue-activity requires an issueId, a valid filter and newest order")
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
	var exists bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM issues WHERE id=?)", issue).Scan(&exists); err != nil {
		return p, storageError()
	}
	if !exists {
		return p, problem("not_found", "Issue not found")
	}
	c := issueActivityCursor{Version: reportTimelineVersion, Issue: issue, Filter: filter, Cutoff: now()}
	if raw := q.Get("cursor"); raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		var read issueActivityCursor
		if err != nil || json.Unmarshal(data, &read) != nil || read.Issue != issue || read.Filter != filter || read.At == "" || read.ID == "" || read.Cutoff == "" {
			return p, problem("invalid_argument", "invalid or mismatched Issue activity cursor")
		}
		if read.Version != reportTimelineVersion {
			return p, problem("invalid_argument", "Issue activity cursor expired; restart from the first page")
		}
		c = read
	} else {
		err = tx.QueryRowContext(ctx, `SELECT
 (SELECT coalesce(max(seq),0) FROM tickets WHERE issue_id=?1),
 (SELECT coalesce(max(seq),0) FROM session_bindings),
 (SELECT coalesce(max(rowid),0) FROM internal_events)`, issue).Scan(&c.Tickets, &c.SessionBindings, &c.InternalEvents)
		if err != nil {
			return p, storageError()
		}
	}
	events := issueTicketEvents
	switch filter {
	case "all":
		events = issueMessageEvents + " UNION ALL " + issueTicketEvents
	case "message":
		events = issueMessageEvents
	}
	const body = `json_patch(json_object('id',event_id,'kind',kind,'at',at,'actor',actor,'ticketId',ticket_id,
  'title',title),extra)`
	projection := body
	if s.hasTraceAssociations {
		projection = `json_set(` + body + `,'$.traceAssociations',json(CASE
 WHEN kind='ticket_created' THEN ` + observerTraceList("tickets", "page.ref") + `
 WHEN kind='ticket_session_started' AND json_extract(extra,'$.eventId') IS NULL THEN ` + observerTraceList("session-bindings", "page.ref") + `
 WHEN kind IN ('completion','cancellation','reopening') THEN ` + ticketLifecycleTraces("page.ticket_id", "page.at") + `
 ELSE ` + observerTraceList("internal-events", "json_extract(page.extra,'$.eventId')") + ` END))`
	}
	query := scopedReportFacts + `owned AS (SELECT id,body,created_at FROM tickets WHERE issue_id=:issue AND seq<=:tickets),
 events(kind,at,ref,ticket_id,actor,extra) AS (` + events + `),
 activity AS (SELECT *,kind||'/'||ref||'/'||at AS event_id FROM events),
 page AS (SELECT activity.*,json_extract(i.body,'$.title') AS title FROM activity LEFT JOIN owned i ON i.id=activity.ticket_id
 WHERE at IS NOT NULL AND at<>'' AND at<=:cutoff AND (:afterAt='' OR (at,event_id)<(:afterAt,:afterID))
 ORDER BY at DESC,event_id DESC LIMIT :limit)
 SELECT event_id,at,` + projection + ` FROM page ORDER BY at DESC,event_id DESC`
	args := []any{sql.Named("issue", issue), sql.Named("tickets", c.Tickets), sql.Named("cutoff", c.Cutoff), sql.Named("afterAt", c.At), sql.Named("afterID", c.ID), sql.Named("limit", limit+1), sql.Named("internalEvents", c.InternalEvents)}
	if filter != "message" {
		args = append(args, sql.Named("sessionBindings", c.SessionBindings))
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
		if err = rows.Scan(&c.ID, &c.At, &raw); err != nil {
			return p, storageError()
		}
		p.Items = append(p.Items, raw)
	}
	if rows.Err() != nil {
		return p, storageError()
	}
	return p, nil
}
