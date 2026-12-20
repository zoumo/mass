package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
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
	health := CoreStatus{Status: "ready", Ingress: "ready", SchemaVersion: storage.SchemaVersion}
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return health, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT state FROM session_bindings WHERE role='router' AND state<>'revoked'),'not_started'),
 (SELECT count(*) FROM session_bindings WHERE json_extract(body,'$.stop.status')='unknown')`).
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
	case "session-bindings":
		return `json_remove(` + full + `,'$.startup.payload','$.startup.receipt','$.startup.content','$.reminder.payload','$.reminder.receipt','$.reminder.content')`
	case "internal-events":
		return `json_remove(` + full + `,'$.internal_info','$.content')`
	case "routing-events":
		return `json_remove(` + full + `,'$.internal_info')`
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
 'recipient',json_patch(json_object('kind',receiver_kind),json_object('issue_id',CASE WHEN receiver_kind='issue' THEN receiver_id END,'ticket_id',CASE WHEN receiver_kind='ticket' THEN receiver_id END)),'refs',` + publicEventRefs + `),
 json_object('content',json(content),'sessionBindingId',CASE
 WHEN kind='ticket_reply' THEN internal_info->>'$.sessionBindingId'
 WHEN receiver_kind='ticket' THEN coalesce(attempts->>'$[#-1].bindingId',
 CASE WHEN kind='ticket_session_started' THEN internal_info->>'$.result.sessionBinding.id' END) END))`

func workNotificationProjection(table, field string) string {
	return "(SELECT " + internalEventProjection + " FROM internal_events WHERE event_id=json_extract(" + table + ".body,'$." + field + "'))"
}

func (s *Store) ticketSummary(ctx context.Context, id string) (json.RawMessage, error) {
	var body []byte
	err := s.database().QueryRowContext(ctx, `SELECT json_patch(json_object(
 'id',id,'issueId',issue_id,'title',substr(coalesce(body->>'$.title',''),1,1500),
 'currentSessionBindingId',coalesce(`+ticketBindingID+`,''),
 'status',coalesce(body->>'$.status',''),'updatedAt',coalesce(body->>'$.updatedAt',''),
 'blocked',json(CASE WHEN body->>'$.status'='blocked' THEN 'true' ELSE 'false' END),
 'completed',json(CASE WHEN body->>'$.status'='completed' THEN 'true' ELSE 'false' END)),json_object('statusContent',json(body->'$.statusContent')))
 FROM tickets WHERE id=?`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.Problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	return body, nil
}

func (s *Store) ticketSync(ctx context.Context, id string, includeSummaries bool) (json.RawMessage, error) {
	var body []byte
	err := s.database().QueryRowContext(ctx, `SELECT json_patch(json_object(
 'id',id,'issueId',issue_id,'title',coalesce(body->>'$.title',''),
 'status',coalesce(body->>'$.status',''),'createdAt',created_at,
 'updatedAt',coalesce(nullif(updated_at,''),body->>'$.updatedAt','')),
 json_object('statusContent',json(CASE WHEN ?2 THEN body->'$.statusContent' END)))
 FROM tickets WHERE id=?1`, id, includeSummaries).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.Problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	return body, nil
}
