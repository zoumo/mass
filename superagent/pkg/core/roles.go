package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
)

func decodeStrict(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return problem("invalid_argument", "invalid or unknown JSON fields")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return problem("invalid_argument", "exactly one JSON value is required")
	}
	return nil
}

func (s *Store) authenticateRole(ctx context.Context, header string) (SessionBinding, error) {
	var b SessionBinding
	if !strings.HasPrefix(header, "Bearer ") {
		return b, problem("unauthorized", "role credential is required")
	}
	token := strings.TrimPrefix(header, "Bearer ")
	// Secret lookup stays inside Core; no capability material is included in projections.
	b, err := readBinding(ctx, s.entities.SessionBinding, sessionbinding.TokenEQ(token))
	if errorCode(err) == "not_found" {
		return b, problem("unauthorized", "invalid role credential")
	}
	return b, err
}

func (s *Server) callRoleTool(ctx context.Context, b SessionBinding, tool string, raw []byte) (any, error) {
	var result any
	var err error
	switch tool {
	case "get_trigger_message", "list_trigger_messages", "list_issues", "get_issue", "get_ticket", "list_tickets", "get_report", "get_scheduled_task":
		result, err = s.mcpQuery(ctx, b, tool, raw)
	case "update_issue":
		result, err = s.store.updateMCPIssue(ctx, b, raw)
	case "update_ticket":
		result, err = s.store.updateMCPTicket(ctx, b, raw)
	case "create_ticket", "start_ticket", "create_scheduled_task", "update_scheduled_task", "delete_scheduled_task":
		result, err = s.store.workCommand(ctx, b, tool, raw)
	case "submit_report":
		result, err = s.store.submitTicketReport(ctx, b, raw)
	case "route_trigger_messages", "ignore_trigger_messages":
		var args RouteRequest
		err = decodeStrict(raw, &args)
		if err == nil {
			kind := "route"
			if tool == "ignore_trigger_messages" {
				kind = "ignore"
			}
			result, err = s.store.route(ctx, b, args, kind)
		}
	case "unsubscribe_thread":
		var args struct {
			OperationID string `json:"operationId"`
			ThreadID    string `json:"threadId"`
		}
		if err = decodeStrict(raw, &args); err == nil {
			result, err = s.store.unsubscribeThread(ctx, b, args.OperationID, args.ThreadID)
		}
	case "decline_trigger_message":
		var args DeclineMessageRequest
		err = decodeStrict(raw, &args)
		if err == nil {
			result, err = s.store.DeclineMessage(ctx, b, args)
		}
	case "send_reply":
		var args struct {
			OperationID string            `json:"operationId"`
			MessageID   string            `json:"messageId"`
			Content     StructuredContent `json:"content"`
			BlockerRef  *BlockerRef       `json:"blockerRef,omitempty"`
		}
		err = decodeStrict(raw, &args)
		if err == nil && args.MessageID == "" {
			err = problem("invalid_argument", "messageId is required")
		}
		if err == nil && b.Role != "issue" && args.BlockerRef != nil {
			err = problem("forbidden", "only Issue can attach a blocker")
		}
		if err == nil {
			result, err = s.store.reply(ctx, b, ReplyRequest{OperationID: args.OperationID, MessageID: args.MessageID, Content: args.Content, BlockerRef: args.BlockerRef})
		}
	case "get_internal_event":
		var args struct {
			ID       string `json:"event_id"`
			TicketID string `json:"ticketId"`
		}
		if err = decodeStrict(raw, &args); err == nil {
			if args.ID == "" {
				return nil, problem("invalid_argument", "event_id is required")
			}
			result, err = s.store.queryEvents(ctx, b, args.TicketID, args.ID, "", 1)
		}
	case "list_internal_events":
		var args struct {
			TicketID string `json:"ticketId"`
			Cursor   string `json:"cursor"`
			Limit    *int   `json:"limit"`
		}
		if err = decodeStrict(raw, &args); err == nil {
			limit := 5
			if args.Limit != nil {
				limit = *args.Limit
			}
			if limit < 1 || limit > 200 {
				return nil, problem("invalid_argument", "limit must be between 1 and 200")
			}
			result, err = s.store.queryEvents(ctx, b, args.TicketID, "", args.Cursor, limit)
		}
	default:
		err = problem("forbidden", "tool is outside current role capability")
	}
	return result, err
}

type QueryRequest struct {
	Collection         string `json:"collection"`
	ID                 string `json:"id,omitempty"`
	ThreadID           string `json:"threadId,omitempty"`
	IssueID            string `json:"issueId,omitempty"`
	TicketID           string `json:"ticketId,omitempty"`
	MessageID          string `json:"messageId,omitempty"`
	OwnerType          string `json:"ownerType,omitempty"`
	OwnerID            string `json:"ownerId,omitempty"`
	Source             string `json:"source,omitempty"`
	ScheduledTaskID    string `json:"scheduledTaskId,omitempty"`
	Cursor             string `json:"cursor,omitempty"`
	Limit              int    `json:"limit,omitempty"`
	updatedSince       string
	issueCreatedAtFrom string
	preview            bool
	observerTrace      bool
	newest             bool
	search             string
	status             string
}

func (s *Store) RoleQuery(ctx context.Context, b SessionBinding, q QueryRequest) (any, error) {
	if q.ID != "" {
		if q.Cursor != "" || q.ThreadID != "" || q.IssueID != "" || q.TicketID != "" || q.MessageID != "" || q.OwnerType != "" || q.OwnerID != "" || q.Source != "" || q.ScheduledTaskID != "" || q.Limit != 0 {
			return nil, problem("invalid_argument", "detail query cannot have list parameters")
		}
		return s.getScoped(ctx, q.Collection, q.ID, &b, nil)
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	return s.listScoped(ctx, q, &b, nil)
}

func scopeSQL(kind string, b *SessionBinding) (string, []any, error) {
	if b == nil {
		return "", nil, nil
	}
	if kind == "outbox" && (b.Role == "router" || b.Role == "issue") {
		return " AND EXISTS(SELECT 1" + outboxAuthor + " AND b.role=? AND b.owner_id=?)", []any{b.Role, b.OwnerID}, nil
	}
	if b.Role == "router" {
		switch kind {
		case "messages", "threads", "issues", "routing-events":
			return "", nil, nil
		default:
			return "", nil, problem("forbidden", "Router can query only sources and Issue summaries")
		}
	}
	if b.Role != "issue" {
		return "", nil, problem("forbidden", "unsupported role")
	}
	switch kind {
	case "messages":
		return " AND id IN (SELECT message_id FROM issue_message_history WHERE issue_id=?)", []any{b.OwnerID}, nil
	case "routing-events":
		return " AND issue_id=?", []any{b.OwnerID}, nil
	case "threads":
		return " AND id IN (SELECT thread_id FROM thread_subscriptions WHERE issue_id=? UNION SELECT thread_id FROM trigger_messages JOIN issue_message_history h ON h.message_id=trigger_messages.id WHERE h.issue_id=?)", []any{b.OwnerID, b.OwnerID}, nil
	case "issues":
		return " AND id=?", []any{b.OwnerID}, nil
	case "tickets":
		return " AND issue_id=?", []any{b.OwnerID}, nil
	case "scheduled-tasks":
		return " AND owner_type='issue' AND owner_id=? AND deleted_at IS NULL", []any{b.OwnerID}, nil
	default:
		return "", nil, problem("forbidden", "Issue cannot query outside its own sources and Issue")
	}
}

const routingEventProjection = `json_patch(json_object('event_id',event_id,'kind',kind,'createdAt',created_at,'status',status,'sentAt',sent_at,
 'messageId',message_id,'issueId',issue_id,'returnedEventId',returned_event_id,'sender',json(sender),
 'recipient',json(recipient),'refs',json(refs),'returned',json(CASE WHEN EXISTS(
 SELECT 1 FROM internal_events r WHERE r.kind='route_request' AND ` + returnedEventID + `=routing_events.event_id
 ) THEN 'true' ELSE 'false' END)),json_object('content',json(content),'body',json(body)))`

func projection(kind string, b *SessionBinding) string {
	switch kind {
	case "internal-events":
		return internalEventProjection
	case "routing-events":
		return routingEventProjection
	case "threads":
		base := `json_object('id',id,'source',source,'routingPolicy',coalesce(routing_policy,'router'),'createdAt',created_at,'lastMessageAt',NULLIF(last_message_at,''))`
		if b != nil && b.Role == "issue" {
			return `json_set(` + base + `,'$.subscribed',json(CASE WHEN EXISTS(SELECT 1 FROM thread_subscriptions WHERE thread_id=threads.id AND issue_id=?) THEN 'true' ELSE 'false' END))`
		}
		return `json_set(` + base + `,'$.subscriptions',json((SELECT json_group_array(json(body) ORDER BY seq) FROM thread_subscriptions WHERE thread_id=threads.id)))`
	case "outbox":
		return outboxProjection
	case "messages":
		if b != nil {
			if b.Role == "issue" {
				return "json_patch(" + agentSourceMessageProjection + ",json_object('quotedReply',json(" + quotedReplyForIssue + ")))"
			}
			return `json_set(` + agentSourceMessageProjection + `,
 '$.routing',json(CASE WHEN ` + routingState + ` IS NOT NULL
 THEN ` + agentRouting + ` END),
 '$.relations',json((SELECT json_group_array(json(relation)) FROM (
 SELECT json_object('issueId',issue_id,'action',body->>'$.action','eventId',body->>'$.eventId') AS relation
 FROM routing_relations WHERE message_id=trigger_messages.id ORDER BY seq))))`
		}
		base := "json_set(json_remove(body,'$.replyTarget','$.inReplyToOutboxId'),'$.routing',json(" + observerRouting + "))"
		base = "json_set(" + base + ",'$.relations',json((SELECT json_group_array(json(body)) FROM (SELECT body FROM routing_relations WHERE message_id=trigger_messages.id ORDER BY seq))))"
		return "json_patch(" + base + ",json_object('quotedReply',json(" + recordedReplyProjection + ")))"
	case "issues":
		if b != nil && b.Role == "router" {
			return "json_object('id',id,'title',json_extract(body,'$.title'),'description',json_extract(body,'$.description'),'goal',json_extract(body,'$.goal'),'status',json_extract(body,'$.status'),'revision',json_extract(body,'$.revision'),'createdAt',created_at,'updatedAt',json_extract(body,'$.updatedAt'))"
		}
		return `json_patch(issues.body,COALESCE((SELECT json_object('stop',json_extract(st.body,'$.stop')) FROM session_bindings st
 WHERE st.id=json_extract(issues.body,'$.cancellation.sessionBindingId')),'{}'))`
	case "session-bindings":
		return `CASE WHEN role='issue' THEN json_patch(json_remove(body,'$.issueOwnerResume','$.issueOwnerUnknownRetry','$.issueOwnerRebuild'),
 json_object(
 'issueRebuildStatus',CASE
  WHEN state='blocked'
   AND body->>'$.lastError'='session_native_owner_unknown'
   AND body->>'$.issueOwnerRebuild.sessionId'=body->>'$.sessionId'
   AND body->>'$.issueOwnerRebuild.sessionUid'=body->>'$.sessionUid'
   AND COALESCE(body->>'$.issueOwnerRebuild.replacementSessionBindingId','')=''
  THEN 'rebuilding'
  WHEN state='ready' AND COALESCE(body->>'$.previousSessionBindingId','')<>''
  THEN 'rebuilt' END,
 'issueResumeStatus',CASE WHEN state='blocked'
  AND body->>'$.lastError' IN ('session_native_owner_unknown','session_resume_failed','session_resume_outcome_unknown')
  AND body->>'$.issueOwnerUnknownRetry.sessionId'=body->>'$.sessionId'
  AND body->>'$.issueOwnerUnknownRetry.sessionUid'=body->>'$.sessionUid'
 THEN COALESCE(CASE body->>'$.issueOwnerUnknownRetry.classification'
  WHEN 'attempting' THEN 'attempting' WHEN 'waiting_online' THEN 'waiting_online'
  WHEN 'temporarily_unavailable' THEN 'temporarily_unavailable' WHEN 'owner_conflict' THEN 'owner_conflict'
  WHEN 'recovery_material_missing' THEN 'recovery_material_missing' WHEN 'outcome_unknown' THEN 'outcome_unknown'
  WHEN 'failed' THEN 'failed' END,
  CASE body->>'$.issueOwnerUnknownRetry.outcome'
   WHEN 'attempted' THEN 'attempting' WHEN 'accepted' THEN 'waiting_online'
   WHEN 'failed' THEN 'failed' WHEN 'outcome_unknown' THEN 'outcome_unknown' END) END))
 WHEN role<>'ticket' THEN body ELSE json_set(body,
 '$.startup',json(` + workNotificationProjection("session_bindings", "startEventId") + `),
 '$.reminderScheduled',json(CASE WHEN json_extract(body,'$.reminderEventId') IS NULL THEN 'false' ELSE 'true' END),
 '$.reminder',json(` + workNotificationProjection("session_bindings", "reminderEventId") + `),
 '$.reminderEligibility',CASE
  WHEN state='revoked' THEN 'session_binding_retired'
  WHEN EXISTS (SELECT 1 FROM tickets i CROSS JOIN json_each(i.body,'$.reports') r
   WHERE i.id=session_bindings.owner_id AND i.body->>'$.currentSessionBindingId'=session_bindings.id
   AND r.value->>'$.sessionBindingId'=session_bindings.id AND r.value->>'$.historical'=0
   AND r.value->>'$.goalRevision'=i.body->>'$.goalRevision') THEN 'report_received'
  WHEN json_extract(body,'$.reminderEventId') IS NOT NULL THEN 'already_scheduled'
  WHEN json_extract(body,'$.workObservation.state') IN ('awaiting_receipt','observing') THEN 'awaiting_correlated_end'
  ELSE 'end_unconfirmed' END) END`
	case "tickets":
		return `json_patch(tickets.body,json_object('latestRequirementsNotification',json_remove(` + workNotificationProjection("tickets", "latestRequirementsEventId") + `,'$.internal_info','$.content')))`
	}
	return "body"
}

const agentSourceMessageProjection = `json_patch(json_object('id',id,'source',source,'threadId',thread_id,
 'content',json(body->'$.content')),CASE WHEN ` + dwsReplyRequired + ` THEN '{"replyRequired":true}' ELSE '{}' END)`

// Projection placeholders precede filter placeholders in both list and detail queries.
func projectionArgs(kind string, b *SessionBinding) []any {
	if (kind == "messages" || kind == "threads") && b != nil && b.Role == "issue" {
		return []any{b.OwnerID}
	}
	return nil
}
