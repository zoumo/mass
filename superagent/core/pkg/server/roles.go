package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func decodeStrict(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return model.Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return model.Problem("invalid_argument", "exactly one JSON value is required")
	}
	return nil
}

func (s *Store) authenticateRole(ctx context.Context, header string) (sessionpkg.SessionBinding, error) {
	var b sessionpkg.SessionBinding
	if !strings.HasPrefix(header, "Bearer ") {
		return b, model.Problem("unauthorized", "role credential is required")
	}
	token := strings.TrimPrefix(header, "Bearer ")
	// Secret lookup stays inside Core; no capability material is included in projections.
	b, err := readBinding(ctx, s.entClient().SessionBinding, sessionbinding.TokenEQ(token))
	if errorCode(err) == "not_found" {
		return b, model.Problem("unauthorized", "invalid role credential")
	}
	return b, err
}

// A manual MASS archive does not update the Core binding. Check the actual
// Session at tool admission without waking it or trusting client-supplied IDs.
func (s *Server) checkRoleSession(ctx context.Context, b sessionpkg.SessionBinding) error {
	if b.State != "ready" || b.SessionID == "" || b.SessionUID == "" {
		return model.Problem("stale_binding", "binding is not ready")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := s.massClient()
	if err != nil {
		return model.Problem("unavailable", "cannot connect to massd")
	}
	defer func() { _ = c.Close() }()
	var session resource.Session
	if err := c.GetSession(ctx, bindingSessionRef(b), &session); err != nil {
		return model.Problem("unavailable", "cannot verify role Session")
	}
	if session.Spec.Archived || !previewSessionMatches(session, b) {
		return model.Problem("stale_binding", "role Session is archived or its identity changed")
	}
	return nil
}

func (s *Server) callRoleTool(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (any, error) {
	if err := s.store.checkRoleBindingCurrent(ctx, b); err != nil {
		return nil, err
	}
	if err := s.checkRoleSession(ctx, b); err != nil {
		return nil, err
	}
	var result any
	var err error
	switch tool {
	case "get_trigger_message", "list_trigger_messages", "list_issues", "get_issue", "get_ticket", "list_tickets", "get_scheduled_task":
		result, err = s.mcpQuery(ctx, b, tool, raw)
	case "retitle_issue", "update_issue_summary", "update_issue_block", "complete_issue", "cancel_issue", "reopen_issue":
		result, err = s.store.issue.Mutate(ctx, issueBinding(b), tool, raw)
	case "create_ticket", "send_to_ticket", "supplement_ticket", "block_ticket", "complete_ticket", "cancel_ticket", "reopen_ticket", "create_scheduled_task", "update_scheduled_task", "delete_scheduled_task":
		if tool == "create_ticket" || tool == "send_to_ticket" || tool == "supplement_ticket" || tool == "block_ticket" || tool == "complete_ticket" || tool == "cancel_ticket" || tool == "reopen_ticket" {
			receipt, commandErr := s.store.ticket.Command(ctx, ticketBindingFromCore(b), tool, raw)
			if commandErr == nil {
				result, err = publicWorkReceipt(receipt)
			} else {
				err = commandErr
			}
		} else {
			result, err = s.store.workCommand(ctx, b, tool, raw)
		}
	case "register_pull_requests":
		result, err = s.store.issue.RegisterPullRequests(ctx, issueBinding(b), raw)
	case "reply_issue":
		result, err = s.store.ticket.Reply(ctx, ticketBindingFromCore(b), raw)
	case "route_trigger_messages", "ignore_trigger_messages":
		var args routing.RouteRequest
		err = decodeStrict(raw, &args)
		if err == nil {
			kind := "route"
			if tool == "ignore_trigger_messages" {
				kind = "ignore"
			}
			result, err = s.store.routingService.Decide(ctx, deliveryBinding(b), args, kind)
		}
	case "unsubscribe_thread":
		var args struct {
			ThreadID string `json:"threadId"`
		}
		if err = decodeStrict(raw, &args); err == nil {
			result, err = s.store.routingService.UnsubscribeThread(ctx, deliveryBinding(b), args.ThreadID)
		}
	case "decline_trigger_message":
		var args routing.DeclineMessageRequest
		err = decodeStrict(raw, &args)
		if err == nil {
			result, err = s.store.routingService.DeclineMessage(ctx, deliveryBinding(b), args)
		}
	case "reply_trigger_message":
		var args delivery.ReplyRequest
		if err = decodeStrict(raw, &args); err == nil {
			result, err = s.store.delivery.Reply(ctx, deliveryBinding(b), args)
		}
	case "get_internal_event":
		var args struct {
			ID       string `json:"event_id"`
			TicketID string `json:"ticketId"`
		}
		if err = decodeStrict(raw, &args); err == nil {
			if args.ID == "" {
				return nil, model.Problem("invalid_argument", "event_id is required")
			}
			result, err = s.store.queryEvents(ctx, b, args.ID, eventListArgs{TicketID: eventSelector(args.TicketID)})
		}
	case "list_internal_events":
		args := eventListArgs{Limit: 5}
		if err = decodeStrict(raw, &args); err == nil {
			if args.Limit < 1 || args.Limit > 200 {
				return nil, model.Problem("invalid_argument", "limit must be between 1 and 200")
			}
			result, err = s.store.queryEvents(ctx, b, "", args)
		}
	default:
		err = model.Problem("forbidden", "tool is outside current role capability")
	}
	return result, err
}

func publicWorkReceipt(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if binding := fields["sessionBinding"]; binding != nil {
		exposed, err := publicBindingJSON(binding)
		if err != nil {
			return nil, err
		}
		fields["sessionBinding"] = exposed
	}
	return json.Marshal(fields)
}

type QueryRequest struct {
	Collection         string `json:"collection"`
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

func scopeSQL(kind string, b *sessionpkg.SessionBinding) (string, []any, error) {
	if b == nil {
		return "", nil, nil
	}
	if kind == "outbox" && (b.Role == "router" || b.Role == "issue") {
		return " AND author_kind=? AND author_id=?", []any{b.Role, participant(b.Role, b.OwnerID).id()}, nil
	}
	if b.Role == "router" {
		switch kind {
		case "messages", "threads", "issues":
			return "", nil, nil
		default:
			return "", nil, model.Problem("forbidden", "Router can query only sources and Issue summaries")
		}
	}
	if b.Role != "issue" {
		return "", nil, model.Problem("forbidden", "unsupported role")
	}
	switch kind {
	case "messages":
		return " AND id IN (SELECT message_id FROM issue_message_history WHERE issue_id=?)", []any{b.OwnerID}, nil
	case "threads":
		return " AND id IN (SELECT thread_id FROM thread_subscriptions WHERE issue_id=? UNION SELECT thread_id FROM trigger_messages JOIN issue_message_history h ON h.message_id=trigger_messages.id WHERE h.issue_id=?)", []any{b.OwnerID, b.OwnerID}, nil
	case "issues":
		return " AND id=?", []any{b.OwnerID}, nil
	case "tickets":
		return " AND parent_id=?", []any{b.OwnerID}, nil
	case "scheduled-tasks":
		return " AND owner_type='issue' AND owner_id=? AND deleted_at IS NULL", []any{b.OwnerID}, nil
	default:
		return "", nil, model.Problem("forbidden", "Issue cannot query outside its own sources and Issue")
	}
}

const routingEventProjection = `json_patch(json_object('event_id',event_id,'kind',kind,'createdAt',created_at,'status',status,'sentAt',sent_at,
 'messageId',message_id,'issueId',issue_id,'returnedEventId',returned_event_id,'sender',json(sender),
 'recipient',json(recipient),'refs',json(refs),'returned',json(CASE WHEN EXISTS(
 SELECT 1 FROM internal_events r WHERE r.kind='route_request' AND ` + routing.ReturnedEventIDExpression + `=routing_events.event_id
 ) THEN 'true' ELSE 'false' END)),json_object('content',json(content),'internal_info',json(internal_info)))`

func projection(kind string, b *sessionpkg.SessionBinding) string {
	switch kind {
	case "internal-events":
		return internalEventProjection
	case "threads":
		base := `json_object('id',id,'source',source,'routingPolicy',coalesce(routing_policy,'router'),'createdAt',created_at,'lastMessageAt',NULLIF(last_message_at,''))`
		if b != nil && b.Role == "issue" {
			return `json_set(` + base + `,'$.subscribed',json(CASE WHEN EXISTS(SELECT 1 FROM thread_subscriptions WHERE thread_id=threads.id AND issue_id=?) THEN 'true' ELSE 'false' END))`
		}
		return `json_set(` + base + `,'$.subscriptions',json((SELECT json_group_array(json(body) ORDER BY seq) FROM thread_subscriptions WHERE thread_id=threads.id)))`
	case "outbox":
		if b == nil {
			return "json_set(" + outboxProjection + ",'$.authorKind',author_kind,'$.authorId',author_id)"
		}
		return outboxProjection
	case "messages":
		if b != nil {
			if b.Role == "issue" {
				return agentSourceMessageProjection
			}
			return `json_set(` + agentSourceMessageProjection + `,
 '$.routing',json(CASE WHEN ` + routing.RoutingStateColumn + ` IS NOT NULL
 THEN ` + routing.AgentRoutingProjection + ` END),
 '$.relations',json((SELECT json_group_array(json(relation)) FROM (
 SELECT json_object('issueId',issue_id,'action',body->>'$.action','eventId',body->>'$.eventId') AS relation
 FROM routing_relations WHERE message_id=trigger_messages.id ORDER BY seq))))`
		}
		base := "json_set(json_remove(body,'$.replyTarget','$.inReplyToOutboxId'),'$.routing',json(" + observerRouting + "))"
		base = "json_set(" + base + ",'$.relations',json((SELECT json_group_array(json(body)) FROM (SELECT body FROM routing_relations WHERE message_id=trigger_messages.id ORDER BY seq))))"
		return "json_patch(" + base + ",json_object('quotedReply',json(" + recordedReplyProjection + ")))"
	case "issues":
		if b != nil && b.Role == "router" {
			return `json_set(` + issuepkg.SummaryProjection + `,'$.summary',json(summary),'$.statusContent',json(status_content))`
		}
		return issuepkg.Projection
	case "session-bindings":
		return `CASE WHEN role<>'ticket' THEN json_remove(body,'$.recovery.resume.code','$.recovery.resume.reason') ELSE json_set(body,
 '$.startup',json(` + workNotificationProjection("session_bindings", "startEventId") + `),
 '$.reminderScheduled',json(CASE WHEN json_extract(body,'$.reminderEventId') IS NULL THEN 'false' ELSE 'true' END),
 '$.reminder',json(` + workNotificationProjection("session_bindings", "reminderEventId") + `),
 '$.reminderEligibility',CASE
  WHEN state='revoked' THEN 'session_binding_retired'
  WHEN json_extract(body,'$.reminderEventId') IS NOT NULL THEN 'already_scheduled'
  WHEN EXISTS (SELECT 1 FROM internal_events reply WHERE reply.kind='ticket_reply'
   AND reply.sender_kind='ticket' AND reply.sender_id=session_bindings.owner_id
   AND reply.internal_info->>'$.sessionBindingId'=session_bindings.id
   AND reply.internal_info->>'$.dispatchEventId'=(SELECT request.event_id FROM internal_events request
   WHERE request.receiver_kind='ticket' AND request.receiver_id=session_bindings.owner_id
   AND request.kind IN ('ticket_session_started','ticket_session_update') ORDER BY request.seq DESC LIMIT 1))
   THEN 'reply_received'
  ELSE 'awaiting_idle' END) END`
	case "tickets":
		return ticketProjection
	}
	return "body"
}

const agentSourceMessageProjection = `json_patch(json_object('id',id,'source',source,'threadId',thread_id,
 'content',json(body->'$.content')),json_object('quotedReply',json(` + recordedReplyProjection + `)))`

// Projection placeholders precede filter placeholders in both list and detail queries.
func projectionArgs(kind string, b *sessionpkg.SessionBinding) []any {
	if kind == "threads" && b != nil && b.Role == "issue" {
		return []any{b.OwnerID}
	}
	return nil
}
