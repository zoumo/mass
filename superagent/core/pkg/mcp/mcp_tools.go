package mcp

import (
	"reflect"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	scheduledtask "github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

// MCP input schemas are standalone. Inline content block references so the tool
// can reuse the Trigger Message schema without carrying OpenAPI components.
type mcpSchemaRegistry struct{ huma.Registry }

func (r mcpSchemaRegistry) Schema(t reflect.Type, _ bool, hint string) *huma.Schema {
	return r.Registry.Schema(t, false, hint)
}

func RoleTools(role string) []mcp.Tool {
	text := StringSchema()
	revision := map[string]any{"type": "integer", "minimum": 1}
	limit := map[string]any{"type": "integer", "minimum": 1, "maximum": 200}
	array := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	enum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	include := func(values ...string) map[string]any {
		return map[string]any{"type": "array", "items": enum(values...), "uniqueItems": true}
	}
	toolSchema := func(name string, props map[string]any, required ...string) map[string]any {
		if model.TraceRoleTool(name) {
			props[model.TriggerEventArg] = map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": model.TriggerEventDescription}
		}
		return ObjectSchema(props, required...)
	}
	tool := func(name, description string, props map[string]any, required ...string) mcp.Tool {
		return mcp.Tool{Name: name, Description: description, InputSchema: toolSchema(name, props, required...)}
	}
	evidence := array(ObjectSchema(map[string]any{"kind": enum("trigger_message", "internal_event"), "id": text}, "kind", "id"))
	evidence["minItems"] = 1
	refs := array(map[string]any{"oneOf": []any{
		ObjectSchema(map[string]any{"kind": enum(delivery.MessageRefKind), "id": text, "inline": map[string]any{"type": "boolean", "description": "Set true only when the recipient needs the original text or attachments now. Otherwise grant a reference for on-demand get_trigger_message."}}, "kind", "id"),
		ObjectSchema(map[string]any{"kind": enum("internal_event"), "id": text}, "kind", "id"),
	}})
	refs["minItems"] = 1
	ticketTool := func(name, description string, required ...string) mcp.Tool {
		refsSchema := evidence
		if ticketpkg.CanInlineRefs(name) {
			refsSchema = refs
		}
		return tool(name, description, map[string]any{"operationId": text, "ticketId": text, "expectedRevision": revision, "content": model.StructuredContentInputSchema(), "refs": refsSchema}, append([]string{"operationId", "ticketId", "expectedRevision"}, required...)...)
	}
	getEvent := map[string]any{
		"event_id": map[string]any{"type": "string", "minLength": 1, "description": "ID of an event, including across Session generations. Replacement Issue and Ticket Sessions can only read events sent or received by their own role and object."},
		"ticketId": map[string]any{"type": "string", "minLength": 1, "description": "Legacy parameter. Omit it. A replacement Ticket can only name its own Ticket; a replacement Issue must omit it."},
	}
	listEvents := toolSchema("list_internal_events", map[string]any{
		"issueId":  map[string]any{"type": "string", "minLength": 1, "description": "Optional Issue participant. A replacement Session may only name its own role and object."},
		"ticketId": map[string]any{"type": "string", "minLength": 1, "description": "Optional Ticket participant. A replacement Session may only name its own role and object."},
		"cursor":   map[string]any{"type": "string", "minLength": 1, "description": "Pass the previous page's nextCursor unchanged for the same participant."},
		"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "default": 5},
	})
	listEvents["not"] = map[string]any{"required": []string{"issueId", "ticketId"}}
	tools := []mcp.Tool{
		tool("get_internal_event", "Read an internal event by event_id across Session generations. Replacement Issue and Ticket Sessions are scoped to their own participant.", getEvent, "event_id"),
		{Name: "list_internal_events", Description: "Read sent and received events across Session generations. Omit selectors for your own participant; replacement Issue and Ticket Sessions cannot select another participant. Newest first (default 5). Pass nextCursor as cursor for the same participant.", InputSchema: listEvents},
	}
	if role == "issue" || role == "ticket" {
		urls := array(text)
		urls["minItems"] = 1
		tools = append(tools, tool("register_pull_requests", "Subscribe the owning Issue to PR URLs. Reuse operationId for retries. Use a new operationId to resubscribe.", map[string]any{"operationId": text, "urls": urls}, "operationId", "urls"))
	}
	if role == "ticket" {
		return append(tools,
			tool("get_ticket", "Read your bound Ticket and current status.", nil),
			tool("get_trigger_message", "Read an original Trigger Message granted by your Issue.", map[string]any{"messageId": text}, "messageId"),
			tool("reply_issue", "Share progress, results or requests for help with your Issue. Reuse operationId on retry.", map[string]any{"operationId": text, "content": model.StructuredContentInputSchema(), "refs": refs}, "content"),
		)
	}
	messageIncludes := []string{"thread", "replies"}
	if role == "router" {
		messageIncludes = append(messageIncludes, "routing")
	}
	replyArgs := map[string]any{"operationId": text, "messageId": text, "content": model.StructuredContentInputSchema()}
	tools = append(tools,
		tool("get_trigger_message", "Read a scoped Message and its full content blocks. Request only the expansions you need. Router can request the current request event ID and routing state.", map[string]any{"messageId": text, "include": include(messageIncludes...)}, "messageId"),
		tool("list_trigger_messages", "Read visible Message history. Keep the same filters when using a cursor.", map[string]any{"threadId": text, "cursor": text, "limit": limit}),
		tool("reply_trigger_message", "Queue a structured reply to a specific Message. Use a new operationId for each reply and reuse it on retry.", replyArgs, "operationId", "messageId", "content"),
	)
	if role == "router" {
		ids := map[string]any{"type": "array", "items": text, "minItems": 1, "uniqueItems": true}
		target := ObjectSchema(map[string]any{"messageIds": ids, "issueId": text, "create": ObjectSchema(map[string]any{"title": text, "workspace": text}, "title", "workspace")}, "messageIds")
		target["oneOf"] = []map[string]any{{"required": []string{"issueId"}}, {"required": []string{"create"}}}
		targets := array(target)
		targets["minItems"] = 1
		requests := map[string]any{"type": "object", "additionalProperties": text, "minProperties": 1}
		return append(tools,
			tool("get_issue", "Read an Issue by ID to decide where to route a message.", map[string]any{"issueId": text}, "issueId"),
			tool("list_issues", "Find candidate Issue summaries by title or ID.", map[string]any{"query": text, "cursor": text, "limit": limit}),
			tool("route_trigger_messages", "Map each Message ID to its current route_request event_id. Select one or more new targets for each Message.", map[string]any{"operationId": text, "messageIds": ids, "requestEventIds": requests, "reason": text, "targets": targets}, "operationId", "messageIds", "requestEventIds", "reason", "targets"),
			tool("ignore_trigger_messages", "Resolve current routing requests without assigning additional Issues.", map[string]any{"operationId": text, "messageIds": ids, "requestEventIds": requests, "reason": text}, "operationId", "messageIds", "requestEventIds", "reason"))
	}
	registry := mcpSchemaRegistry{huma.NewMapRegistry("", huma.DefaultSchemaNamer)}
	scheduledContent := map[string]any{"type": "array", "items": (TriggerContentSchema{}).Schema(registry), "minItems": 1}
	schedule := scheduledtask.ScheduleSchema()
	nullableContent := map[string]any{"anyOf": []any{model.StructuredContentInputSchema(), map[string]any{"type": "null"}}}
	return append(tools,
		tool("get_issue", "Read your bound Issue. Expand templates, scheduled tasks, or PR associations when needed.", map[string]any{"include": include("executionTemplates", "scheduledTasks", "pullRequests")}),
		tool("retitle_issue", "Replace the title of your bound Issue.", map[string]any{"operationId": text, "expectedRevision": revision, "title": text}, "operationId", "expectedRevision", "title"),
		tool("update_issue_summary", "Replace the entire summary. Pass null to clear it.", map[string]any{"operationId": text, "expectedRevision": revision, "summary": nullableContent}, "operationId", "expectedRevision", "summary"),
		tool("update_issue_block", "Set or replace the reason your Issue is blocked without pausing work. Pass null to clear it.", map[string]any{"operationId": text, "expectedRevision": revision, "reason": nullableContent}, "operationId", "expectedRevision", "reason"),
		tool("complete_issue", "Send the final reply first. Record your conclusion, complete unfinished Tickets and archive related Sessions when idle. Cite Trigger Messages in your history or any existing internal event as evidence.", map[string]any{"operationId": text, "expectedRevision": revision, "content": model.StructuredContentInputSchema(), "refs": evidence}, "operationId", "expectedRevision", "content", "refs"),
		tool("cancel_issue", "Record a reason, cancel unfinished Tickets and stop related work.", map[string]any{"operationId": text, "expectedRevision": revision, "content": model.StructuredContentInputSchema()}, "operationId", "expectedRevision", "content"),
		tool("reopen_issue", "Resume a terminal Issue and clear its current conclusion.", map[string]any{"operationId": text, "expectedRevision": revision}, "operationId", "expectedRevision"),
		tool("create_ticket", "Choose a template and title. Include content to start now, or omit it to leave the Ticket pending.", map[string]any{"operationId": text, "title": text, "template": text, "workspace": text, "content": model.StructuredContentInputSchema(), "refs": refs}, "operationId", "title", "template"),
		tool("get_ticket", "Read a Ticket in your Issue.", map[string]any{"ticketId": text}, "ticketId"),
		tool("list_tickets", "List Tickets in your Issue, optionally filtered by status.", map[string]any{"status": enum("pending", "active", "blocked", "completed", "canceled"), "cursor": text, "limit": limit}),
		ticketTool("send_to_ticket", "Start, resume or steer work. Grant original messages via refs.", "content"),
		ticketTool("supplement_ticket", "Provide context without starting work or requesting a reply.", "content"),
		ticketTool("block_ticket", "Pause work and record the reason.", "content"),
		ticketTool("complete_ticket", "Accept work with a conclusion and evidence, including replies from Tickets across Issues.", "content", "refs"),
		ticketTool("cancel_ticket", "Cancel work and record the reason.", "content"),
		ticketTool("reopen_ticket", "Return a terminal Ticket to pending. Include content to start work immediately."),
		tool("unsubscribe_thread", "Stop following a Thread for this Issue.", map[string]any{"operationId": text, "threadId": text}, "operationId", "threadId"),
		tool("decline_trigger_message", "Decline a routed Message that belongs elsewhere. Copy event_id and give a reason so Router can reconsider it.", map[string]any{"event_id": text, "reason": text}, "event_id", "reason"),
		tool("create_scheduled_task", "Schedule a Trigger Message for your active or blocked Issue. The task continues after completion or cancellation. Use a one-time, fixed interval, daily, weekly, monthly, or cron schedule. Reuse operationId on retry.", map[string]any{"operationId": text, "schedule": schedule, "content": scheduledContent}, "operationId", "schedule", "content"),
		tool("get_scheduled_task", "Read the definition and current state of a scheduled task in your Issue.", map[string]any{"scheduledTaskId": text}, "scheduledTaskId"),
		tool("update_scheduled_task", "Change the schedule, content, or state of a scheduled task at its current revision. Set status to paused or active. Supply at least one change.", map[string]any{"operationId": text, "scheduledTaskId": text, "expectedRevision": revision, "schedule": schedule, "content": scheduledContent, "status": enum("active", "paused")}, "operationId", "scheduledTaskId", "expectedRevision"),
		tool("delete_scheduled_task", "Delete a scheduled task in your Issue at its current revision.", map[string]any{"operationId": text, "scheduledTaskId": text, "expectedRevision": revision}, "operationId", "scheduledTaskId", "expectedRevision"),
	)
}

type TriggerContentSchema struct{}

func (TriggerContentSchema) Schema(registry huma.Registry) *huma.Schema {
	return registry.Schema(reflect.TypeFor[events.ContentBlock](), false, "")
}
