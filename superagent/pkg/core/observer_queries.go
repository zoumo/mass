package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type CoreStatus struct {
	Status              string         `json:"status" enum:"ready,unavailable"`
	Ingress             string         `json:"ingress"`
	SchemaVersion       int            `json:"schemaVersion"`
	Router              string         `json:"router"`
	IssueStates         map[string]int `json:"issueStates"`
	TicketStates        map[string]int `json:"ticketStates"`
	EventStates         map[string]int `json:"eventStates"`
	OutboxStates        map[string]int `json:"outboxStates"`
	ScheduledTaskStates map[string]int `json:"scheduledTaskStates"`
	UnknownStops        int            `json:"unknownStops"`
}

func (s *Store) observerHealth(ctx context.Context) (CoreStatus, error) {
	health := CoreStatus{Status: "ready", Ingress: "ready", SchemaVersion: schemaVersion}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return health, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT state FROM session_bindings WHERE role='router' AND state<>'revoked'),'not_started'),
 (SELECT count(*) FROM session_bindings WHERE json_extract(body,'$.stop.workState')='unknown')`).
		Scan(&health.Router, &health.UnknownStops)
	if err != nil {
		return health, storageError()
	}
	for _, group := range []struct {
		counts *map[string]int
		query  string
	}{
		{&health.IssueStates, `SELECT json_extract(body,'$.status') AS state,count(*) FROM issues GROUP BY state`},
		{&health.TicketStates, `SELECT json_extract(body,'$.status') AS state,count(*) FROM tickets GROUP BY state`},
		{&health.EventStates, `SELECT delivery_status,count(*) FROM internal_events WHERE requires_delivery GROUP BY delivery_status`},
		{&health.OutboxStates, `SELECT status AS state,count(*) FROM outbox GROUP BY status`},
		{&health.ScheduledTaskStates, `SELECT status,count(*) FROM scheduled_tasks WHERE deleted_at IS NULL GROUP BY status`},
	} {
		*group.counts, err = observerCounts(ctx, tx, group.query)
		if err != nil {
			return health, storageError()
		}
	}
	return health, nil
}

func observerCounts(ctx context.Context, tx *sql.Tx, query string) (map[string]int, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := make(map[string]int)
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, err
		}
		counts[state] = count
	}
	return counts, rows.Err()
}

// Browser lists are previews. Full text and causal evidence are retrieved by ID.
func observerListProjection(kind, full string) string {
	switch kind {
	case "messages":
		return `json_set(json_remove(body,'$.content','$._meta',
 '$.replyTarget','$.inReplyToOutboxId'),
 '$.text', substr(` + observerMessagePreview + `,1,240))`
	case "outbox":
		return `json_set(json_remove(` + full + `,'$.content'), '$.preview',
 substr(COALESCE(json_extract(outbox.content,'$.data.text'),json_extract(outbox.content,'$.data.prompt')),1,240))`
	case "tickets":
		return `json_remove(` + full + `,'$.goal','$.materials','$.reports','$.resolvedBlockers')`
	case "session-bindings":
		return `json_remove(` + full + `,'$.startup.payload','$.startup.receipt','$.startup.content','$.reminder.payload','$.reminder.receipt','$.reminder.content')`
	case "internal-events":
		return `json_set(json_remove(` + full + `,'$.internal_info','$.body','$.content'),'$.goalUpdate',json(CASE WHEN kind='ticket_session_update' AND event_id GLOB 'goal-update_*' THEN 'true' ELSE 'false' END))`
	default:
		return full
	}
}

const observerMessagePreview = `coalesce(
 (SELECT value->>'$.text' FROM json_each(trigger_messages.body,'$.content')
  WHERE value->>'$.type'='text' AND trim(value->>'$.text',char(9,10,13,32))<>''
  ORDER BY key LIMIT 1),
 (SELECT '['||group_concat(DISTINCT value->>'$.type')||']'
  FROM json_each(trigger_messages.body,'$.content')))`

const internalEventProjection = `json_patch(json_object(
 'event_id',event_id,'kind',kind,'createdAt',created_at,'status',delivery_status,'sentAt',sent_at,
 'seq',seq,'requires_delivery',json(CASE WHEN requires_delivery THEN 'true' ELSE 'false' END),
 'sender',json_patch(json_object('kind',sender_kind),json_object('issue_id',CASE WHEN sender_kind='issue' THEN sender_id END,'ticket_id',CASE WHEN sender_kind='ticket' THEN sender_id END)),
 'recipient',json_patch(json_object('kind',receiver_kind),json_object('issue_id',CASE WHEN receiver_kind='issue' THEN receiver_id END,'ticket_id',CASE WHEN receiver_kind='ticket' THEN receiver_id END)),'refs',json(refs),
 'revision',json_extract(refs,'$[0].goal_revision')),
 json_object('content',json(content),'internal_info',json(internal_info)))`

func workNotificationProjection(table, field string) string {
	return "(SELECT " + internalEventProjection + " FROM internal_events WHERE event_id=json_extract(" + table + ".body,'$." + field + "'))"
}

// report.value is an element of the selected Ticket's reports array.
func ticketReportProjection(binding *SessionBinding, trace bool) string {
	report := `json_set(json_remove(report.value,'$.sequence'),'$.current',json(CASE WHEN
 report.value->>'$.historical'=0 AND report.value->>'$.sessionBindingId'=tickets.body->>'$.currentSessionBindingId'
 AND report.value->>'$.goalRevision'=tickets.body->>'$.goalRevision' THEN 'true' ELSE 'false' END))`
	if binding != nil {
		return "json_remove(" + report + ",'$.sessionBindingId')"
	}
	if trace {
		return observerTraceProjection("internal-events", "report.value->>'$.eventId'", report)
	}
	return report
}

func (s *Store) getTicketReport(ctx context.Context, ticketID, reportID string, binding *SessionBinding, trace bool) (json.RawMessage, error) {
	scope, args, err := scopeSQL("tickets", binding)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if binding != nil {
		if err := checkBinding(ctx, tx, *binding); err != nil {
			return nil, err
		}
	}
	project := ticketReportProjection(binding, trace && s.hasTraceAssociations)
	query := "SELECT " + project + ` FROM tickets CROSS JOIN json_each(tickets.body,'$.reports') report
 WHERE tickets.id=? AND report.value->>'$.id'=?` + scope
	var result json.RawMessage
	err = readJSON(ctx, tx, query, &result, append([]any{ticketID, reportID}, args...)...)
	return result, err
}

func (s *Store) ticketSummary(ctx context.Context, id string) (json.RawMessage, error) {
	var body []byte
	// Project from the stored Ticket without expanding its Report or event history.
	err := s.db.QueryRowContext(ctx, `SELECT json_object(
 'id',id,'issueId',issue_id,'title',substr(coalesce(body->>'$.title',''),1,1500),
 'goal',substr(coalesce(body->>'$.goal',''),1,1500),'goalRevision',coalesce(body->>'$.goalRevision',0),
 'currentSessionBindingId',coalesce(body->>'$.currentSessionBindingId',''),
 'status',coalesce(body->>'$.status',''),'updatedAt',coalesce(body->>'$.updatedAt',''),
 'blocked',json(CASE WHEN json_array_length(body,'$.blockers')>0 THEN 'true' ELSE 'false' END),
 'completed',json(CASE WHEN body->>'$.status'='completed' THEN 'true' ELSE 'false' END))
 FROM tickets WHERE id=?`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	return body, nil
}

// ticketSync reads the bounded current facts a visibility mirror needs without
// expanding every Report on the Ticket.
func (s *Store) ticketSync(ctx context.Context, id string, includeSummaries bool) (json.RawMessage, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT json_patch(json_object(
 'id',id,'issueId',issue_id,'title',coalesce(body->>'$.title',''),
 'status',coalesce(body->>'$.status',''),'createdAt',created_at,
 'updatedAt',coalesce(nullif(updated_at,''),body->>'$.updatedAt',''),
 'blockerCount',coalesce(json_array_length(body,'$.blockers'),0),
 'latestReport',json((SELECT CASE WHEN ?2 THEN json_object(
  'kind',coalesce(r.value->>'$.kind',''),
  'createdAt',coalesce(r.value->>'$.createdAt',''),
  'summary',substr(coalesce(r.value->>'$.summary',''),1,1000))
 ELSE json_object(
  'kind',coalesce(r.value->>'$.kind',''),
  'createdAt',coalesce(r.value->>'$.createdAt','')) END
  FROM json_each(body,'$.reports') r
  WHERE r.value->>'$.sessionBindingId'=coalesce(body->>'$.currentSessionBindingId','')
   AND CAST(coalesce(r.value->>'$.goalRevision','0') AS INTEGER)=CAST(coalesce(body->>'$.goalRevision','0') AS INTEGER)
   AND coalesce(json_extract(r.value,'$.historical'),0)=0
  ORDER BY CAST(r.key AS INTEGER) DESC LIMIT 1))),
 CASE WHEN ?2 THEN json_object(
  'goal',substr(coalesce(body->>'$.goal',''),1,1000),
  'blockers',json((SELECT json_group_array(json_object(
   'kind',coalesce(b.value->>'$.kind',''),
   'reason',substr(coalesce(b.value->>'$.reason',''),1,500),
   'dependencyTicketId',coalesce(b.value->>'$.dependencyTicketId','')))
   FROM (SELECT value FROM json_each(body,'$.blockers') LIMIT 5) b)))
 ELSE '{}' END)
 FROM tickets WHERE id=?1`, id, includeSummaries).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	return body, nil
}
