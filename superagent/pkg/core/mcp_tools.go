package core

import (
	"reflect"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP input schemas are standalone. Inline content block references so the tool
// can reuse the Trigger Message schema without carrying OpenAPI components.
type mcpSchemaRegistry struct{ huma.Registry }

func (r mcpSchemaRegistry) Schema(t reflect.Type, _ bool, hint string) *huma.Schema {
	return r.Registry.Schema(t, false, hint)
}

func roleTools(role string) []mcp.Tool {
	text := stringSchema()
	revision := map[string]any{"type": "integer", "minimum": 1}
	limit := map[string]any{"type": "integer", "minimum": 1, "maximum": 200}
	array := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	enum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	include := func(values ...string) map[string]any {
		return map[string]any{"type": "array", "items": enum(values...), "uniqueItems": true}
	}
	toolSchema := func(name string, props map[string]any, required ...string) map[string]any {
		if traceRoleTool(name) {
			props[triggerEventArg] = map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": triggerEventDescription}
		}
		return objectSchema(props, required...)
	}
	tool := func(name, description string, props map[string]any, required ...string) mcp.Tool {
		return mcp.Tool{Name: name, Description: description, InputSchema: toolSchema(name, props, required...)}
	}
	material := objectSchema(map[string]any{"label": text, "messageId": text, "uri": text})
	material["oneOf"] = []map[string]any{{"required": []string{"messageId"}}, {"required": []string{"uri"}}}
	materials := array(material)
	prs := objectSchema(map[string]any{"add": map[string]any{"type": "array", "items": text, "minItems": 1, "description": "Final PR URLs used verbatim as Thread IDs. Normalize each URL before calling this tool."}}, "add")
	transition := objectSchema(map[string]any{"action": enum("complete", "cancel", "reopen"), "reason": text, "evidence": map[string]any{"type": "array", "items": text, "minItems": 1}}, "action", "reason")
	transition["if"] = map[string]any{"properties": map[string]any{"action": enum("complete")}}
	transition["then"] = map[string]any{"required": []string{"evidence"}}
	transition["else"] = map[string]any{"not": map[string]any{"required": []string{"evidence"}}}
	ticketUpdate := map[string]any{"operationId": text, "expectedRevision": revision, "title": text, "materials": objectSchema(map[string]any{"add": map[string]any{"type": "array", "items": material, "minItems": 1}}, "add"), "pullRequests": prs}
	getEvent := map[string]any{"event_id": text}
	listEvents := map[string]any{"cursor": text, "limit": limit}
	if role == "issue" {
		getEvent["ticketId"] = text
		listEvents["ticketId"] = text
	}
	tools := []mcp.Tool{
		tool("get_internal_event", "Read one sent or received event in the selected participant's history.", getEvent, "event_id"),
		tool("list_internal_events", "Read sent and received events, newest first (default 5). Keep the same participant when using nextCursor.", listEvents),
	}
	if role == "ticket" {
		return append(tools,
			tool("get_ticket", "Read your bound Ticket, goal revision, materials, and blockers.", nil),
			tool("get_trigger_message", "Read the full content blocks of a Message in your Ticket materials.", map[string]any{"messageId": text}, "messageId"),
			tool("update_ticket", "Update the title, append materials, or register final PR URLs with the Issue that owns your bound Ticket. Use its current revision. Supply at least one change.", ticketUpdate, "operationId", "expectedRevision"),
			tool("submit_report", "Report the result of your Ticket work against the goalRevision you used. A retired SessionBinding can submit a historical Report.", map[string]any{"operationId": text, "kind": enum("progress", "ready", "blocked", "failed"), "summary": text, "goalRevision": revision, "details": text, "evidence": array(text), "questions": array(text)}, "operationId", "kind", "summary", "goalRevision"),
		)
	}
	messageIncludes := []string{"thread", "replies"}
	if role == "router" {
		messageIncludes = append(messageIncludes, "routing")
	}
	replyArgs := map[string]any{"operationId": text, "messageId": text, "content": structuredContentInputSchema()}
	if role == "issue" {
		replyArgs["blockerRef"] = objectSchema(map[string]any{"ticketId": text, "blockerId": text}, "ticketId", "blockerId")
	}
	tools = append(tools,
		tool("get_trigger_message", "Read a scoped Message and its full content blocks. Request only the expansions you need. Router can request the current request event ID and routing state.", map[string]any{"messageId": text, "include": include(messageIncludes...)}, "messageId"),
		tool("list_trigger_messages", "Read visible Message history. Keep the same filters when using a cursor.", map[string]any{"threadId": text, "cursor": text, "limit": limit}),
		tool("send_reply", "Queue a structured reply to a specific Message. Reuse the same operationId on retry.", replyArgs, "operationId", "messageId", "content"),
	)
	if role == "router" {
		ids := map[string]any{"type": "array", "items": text, "minItems": 1, "uniqueItems": true}
		target := objectSchema(map[string]any{"messageIds": ids, "issueId": text, "create": objectSchema(map[string]any{"title": text, "workspace": text}, "title", "workspace")}, "messageIds")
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
	resolve := array(objectSchema(map[string]any{"blockerId": text, "reason": text, "messageId": text}, "blockerId", "reason"))
	blockers := objectSchema(map[string]any{"add": array(objectSchema(map[string]any{"kind": enum("human", "dependency"), "reason": text, "dependencyTicketId": text}, "kind", "reason")), "resolve": resolve, "unblockedStatus": enum("pending", "active")})
	ticketUpdate["ticketId"], ticketUpdate["goal"], ticketUpdate["blockers"] = text, text, blockers
	ticketUpdate["sessionInput"] = objectSchema(map[string]any{"mode": enum(contextSupplement, "continue"), "content": structuredContentInputSchema()}, "mode")
	ticketUpdate["transition"] = transition
	registry := mcpSchemaRegistry{huma.NewMapRegistry("", huma.DefaultSchemaNamer)}
	scheduledContent := map[string]any{"type": "array", "items": (triggerContentSchema{}).Schema(registry), "minItems": 1}
	schedule := scheduledTaskScheduleSchema()
	return append(tools,
		tool("get_issue", "Read your bound Issue. Expand templates, scheduled tasks, or PR associations when needed.", map[string]any{"include": include("executionTemplates", "scheduledTasks", "pullRequests")}),
		tool("retitle_issue", "Replace the title of your active Issue.", map[string]any{"operationId": text, "expectedRevision": revision, "title": text}, "operationId", "expectedRevision", "title"),
		tool("update_issue_summary", "Replace the entire summary. Pass null to clear it.", map[string]any{"operationId": text, "expectedRevision": revision, "summary": map[string]any{"anyOf": []any{structuredContentInputSchema(), map[string]any{"type": "null"}}}}, "operationId", "expectedRevision", "summary"),
		tool("complete_issue", "Record your conclusion after every Ticket is terminal. Cite visible Trigger Messages or internal events as evidence.", map[string]any{"operationId": text, "expectedRevision": revision, "content": structuredContentInputSchema(), "refs": map[string]any{"type": "array", "minItems": 1, "items": objectSchema(map[string]any{"kind": enum("trigger_message", "internal_event"), "id": text}, "kind", "id")}}, "operationId", "expectedRevision", "content", "refs"),
		tool("cancel_issue", "Record a reason, cancel unfinished Tickets and stop related work.", map[string]any{"operationId": text, "expectedRevision": revision, "content": structuredContentInputSchema()}, "operationId", "expectedRevision", "content"),
		tool("reopen_issue", "Resume a terminal Issue and clear its current conclusion.", map[string]any{"operationId": text, "expectedRevision": revision}, "operationId", "expectedRevision"),
		tool("create_ticket", "Delegate an independently verifiable part of your Issue. Set a goal and acceptance criteria. Choose a configured template by name. The Ticket inherits the Issue workspace unless you supply one. Use start=true to prepare its Ticket Session atomically.", map[string]any{"operationId": text, "title": text, "goal": text, "template": text, "workspace": text, "materials": materials, "start": map[string]any{"type": "boolean"}}, "operationId", "title", "goal", "template"),
		tool("get_ticket", "Read a Ticket in your Issue, with optional Reports.", map[string]any{"ticketId": text, "include": include("reports")}, "ticketId"),
		tool("list_tickets", "List Tickets in your Issue, optionally filtered by status.", map[string]any{"status": enum("pending", "active", "blocked", "completed", "canceled"), "cursor": text, "limit": limit}),
		tool("start_ticket", "Start a Ticket Session at its current revision. Resolve open blockers first or in this call. Supply a template name to change its execution profile.", map[string]any{"operationId": text, "ticketId": text, "expectedRevision": revision, "resolve": resolve, "template": text}, "operationId", "ticketId", "expectedRevision"),
		tool("update_ticket", "Update a Ticket in your Issue at its current revision. You may combine Ticket changes with PR registration for its Issue. Use sessionInput to supplement or continue work in the current Ticket Session, or transition for an explicit lifecycle decision. Report IDs used for acceptance must match this Ticket, its current Session, and its current goal.", ticketUpdate, "operationId", "ticketId", "expectedRevision"),
		tool("get_report", "Read the full Report and its evidence for a Ticket in your Issue.", map[string]any{"ticketId": text, "reportId": text}, "ticketId", "reportId"),
		tool("unsubscribe_thread", "Stop following a Thread for this Issue.", map[string]any{"operationId": text, "threadId": text}, "operationId", "threadId"),
		tool("decline_trigger_message", "Decline a routed Message that belongs elsewhere. Copy event_id and give a reason so Router can reconsider it.", map[string]any{"event_id": text, "reason": text}, "event_id", "reason"),
		tool("create_scheduled_task", "Schedule a Trigger Message for your Issue. Use a one-time, fixed interval, daily, weekly, monthly, or cron schedule. Reuse operationId on retry.", map[string]any{"operationId": text, "schedule": schedule, "content": scheduledContent}, "operationId", "schedule", "content"),
		tool("get_scheduled_task", "Read the definition and current state of a scheduled task in your Issue.", map[string]any{"scheduledTaskId": text}, "scheduledTaskId"),
		tool("update_scheduled_task", "Change the schedule, content, or state of a scheduled task at its current revision. Set status to paused or active. Supply at least one change.", map[string]any{"operationId": text, "scheduledTaskId": text, "expectedRevision": revision, "schedule": schedule, "content": scheduledContent, "status": enum("active", "paused")}, "operationId", "scheduledTaskId", "expectedRevision"),
		tool("delete_scheduled_task", "Delete a scheduled task in your Issue at its current revision.", map[string]any{"operationId": text, "scheduledTaskId": text, "expectedRevision": revision}, "operationId", "scheduledTaskId", "expectedRevision"),
	)
}
