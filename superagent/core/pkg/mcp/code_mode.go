package mcp

import (
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// CodeModePath is the stateless Streamable HTTP MCP endpoint for global Code Mode access.
	CodeModePath = "/apis/mcp/code-mode"

	// Caller identity _meta keys recognized by Code Mode MCP, in precedence order.
	CodexThreadMetaKey             = "threadId"
	AntigravityConversationMetaKey = "antigravity.google/conversation_id"
	OpenCodeSessionMetaKey         = "ai.opencode/sessionID"
	ClaudeSessionMetaKey           = "mass.dev/claudeSessionId"

	// Phase 1 Code Mode tool names.
	CodeModeToolSearch   = "search_tools"
	CodeModeToolDescribe = "describe"
	CodeModeToolExecute  = "execute"
)

// SessionMetaKeys returns the recognized caller native session identity _meta keys in precedence order.
func SessionMetaKeys() []string {
	return []string{
		CodexThreadMetaKey,
		AntigravityConversationMetaKey,
		OpenCodeSessionMetaKey,
		ClaudeSessionMetaKey,
	}
}

// CodeModeTools returns the Phase 1 Code Mode MCP tool definitions.
func CodeModeTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:        CodeModeToolSearch,
			Description: "List or search Superagent Core role tools available to this session. Returns compact tool summaries (name, summary, category) without input schemas. Omit keyword to list all tools for the bound role.",
			InputSchema: ObjectSchema(map[string]any{
				"keyword": map[string]any{
					"type":        "string",
					"description": "Optional whitespace-separated keywords or aliases to match against tool names, descriptions, categories, and aliases.",
				},
			}),
		},
		{
			Name:        CodeModeToolDescribe,
			Description: "Return the full name, description, and inputSchema for one or more tools available to this session's bound role.",
			InputSchema: ObjectSchema(map[string]any{
				"tools": map[string]any{
					"type":        "array",
					"items":       StringSchema(),
					"minItems":    1,
					"uniqueItems": true,
					"description": "One or more unique tool names returned by search_tools.",
				},
			}, "tools"),
		},
		{
			Name:        CodeModeToolExecute,
			Description: "Execute a Superagent Core role tool available to this session's bound role.",
			InputSchema: ObjectSchema(map[string]any{
				"tool": StringSchema(),
				"arguments": map[string]any{
					"type":        "object",
					"description": "Tool arguments object matching the schema returned by describe. Defaults to {}.",
				},
			}, "tool"),
		},
	}
}

// CodeModeToolSummary is the compact discovery entry returned by search_tools.
type CodeModeToolSummary struct {
	Name     string `json:"name"`
	Summary  string `json:"summary"`
	Category string `json:"category"`
}

// CodeModeToolDescription is the full schema entry returned by describe.
type CodeModeToolDescription struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema any    `json:"inputSchema"`
}

type roleToolCatalogEntry struct {
	summary  string
	category string
	aliases  []string
}

var roleToolCatalog = map[string]roleToolCatalogEntry{
	"get_internal_event": {
		summary:  "Read any internal event by event_id across Issues and Tickets.",
		category: "events",
		aliases:  []string{"event", "events", "history", "log", "internal", "read", "detail"},
	},
	"list_internal_events": {
		summary:  "List sent/received internal events or events for one Issue or Ticket.",
		category: "events",
		aliases:  []string{"event", "events", "history", "log", "list", "internal", "cursor"},
	},
	"register_pull_requests": {
		summary:  "Subscribe the owning Issue to one or more Pull Request URLs.",
		category: "pull_requests",
		aliases:  []string{"pr", "prs", "github", "pull", "pull_request", "subscribe", "review", "url"},
	},
	"get_trigger_message": {
		summary:  "Read a Trigger Message and its content blocks (with optional expansions).",
		category: "messages",
		aliases:  []string{"message", "msg", "trigger", "read", "detail", "content"},
	},
	"list_trigger_messages": {
		summary:  "List visible Trigger Message history with optional thread and cursor filters.",
		category: "messages",
		aliases:  []string{"message", "messages", "msg", "trigger", "history", "list", "thread"},
	},
	"reply_trigger_message": {
		summary:  "Queue a structured reply to a specific Trigger Message.",
		category: "messages",
		aliases:  []string{"reply", "message", "msg", "respond", "send", "comment", "answer", "trigger"},
	},
	"reply_issue": {
		summary:  "Share progress, results, or requests for help with your owning Issue.",
		category: "tickets",
		aliases:  []string{"reply", "issue", "message", "comment", "progress", "result", "report", "help", "send", "respond"},
	},
	"get_issue": {
		summary:  "Read Issue state and optional templates, scheduled tasks, or PR links.",
		category: "issues",
		aliases:  []string{"issue", "read", "detail", "status", "templates", "scheduled", "pr"},
	},
	"list_issues": {
		summary:  "Find candidate Issue summaries by title or ID.",
		category: "issues",
		aliases:  []string{"issue", "issues", "list", "find", "search", "candidate"},
	},
	"retitle_issue": {
		summary:  "Replace the title of your bound Issue.",
		category: "issues",
		aliases:  []string{"issue", "title", "retitle", "rename"},
	},
	"update_issue_summary": {
		summary:  "Replace or clear the summary of your bound Issue.",
		category: "issues",
		aliases:  []string{"issue", "summary", "description", "update", "clear"},
	},
	"update_issue_block": {
		summary:  "Set, replace, or clear the blocked reason for your bound Issue.",
		category: "issues",
		aliases:  []string{"issue", "block", "blocked", "blocker", "reason", "update", "clear"},
	},
	"complete_issue": {
		summary:  "Record final conclusion, complete unfinished Tickets, and close the Issue.",
		category: "issues",
		aliases:  []string{"issue", "complete", "close", "finish", "done", "resolve", "conclusion"},
	},
	"cancel_issue": {
		summary:  "Cancel your bound Issue and stop unfinished Tickets.",
		category: "issues",
		aliases:  []string{"issue", "cancel", "stop", "abort", "close"},
	},
	"reopen_issue": {
		summary:  "Resume a terminal Issue and clear its conclusion.",
		category: "issues",
		aliases:  []string{"issue", "reopen", "resume", "restart"},
	},
	"route_trigger_messages": {
		summary:  "Route Trigger Messages to existing or newly created Issues.",
		category: "routing",
		aliases:  []string{"route", "routing", "assign", "dispatch", "forward", "message", "triage"},
	},
	"ignore_trigger_messages": {
		summary:  "Resolve routing requests without assigning additional Issues.",
		category: "routing",
		aliases:  []string{"route", "routing", "ignore", "skip", "drop", "dismiss", "message"},
	},
	"unsubscribe_thread": {
		summary:  "Stop following a Thread for your bound Issue.",
		category: "routing",
		aliases:  []string{"route", "routing", "unsubscribe", "unfollow", "thread", "stop", "mute"},
	},
	"decline_trigger_message": {
		summary:  "Decline a routed Message so Router can reconsider it.",
		category: "routing",
		aliases:  []string{"route", "routing", "decline", "reject", "return", "reroute", "message"},
	},
	"create_ticket": {
		summary:  "Create a Ticket using a template, optionally starting it immediately.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "create", "spawn", "new", "delegate"},
	},
	"get_ticket": {
		summary:  "Read a Ticket and its current status.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "read", "detail", "status"},
	},
	"list_tickets": {
		summary:  "List Tickets in your Issue, optionally filtered by status.",
		category: "tickets",
		aliases:  []string{"ticket", "tickets", "worker", "subagent", "list", "filter", "status"},
	},
	"send_to_ticket": {
		summary:  "Start, resume, or steer work on a Ticket.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "send", "message", "start", "resume", "steer", "assign", "prompt"},
	},
	"supplement_ticket": {
		summary:  "Provide extra context to a Ticket without starting work or requesting a reply.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "supplement", "context", "info", "note", "update"},
	},
	"block_ticket": {
		summary:  "Pause work on a Ticket and record the reason.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "block", "blocked", "pause", "wait"},
	},
	"complete_ticket": {
		summary:  "Accept a Ticket's work with a conclusion and evidence.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "complete", "finish", "done", "accept", "close"},
	},
	"cancel_ticket": {
		summary:  "Cancel a Ticket and record the reason.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "cancel", "stop", "abort", "close"},
	},
	"reopen_ticket": {
		summary:  "Return a terminal Ticket to pending, optionally starting work immediately.",
		category: "tickets",
		aliases:  []string{"ticket", "worker", "subagent", "reopen", "resume", "restart"},
	},
	"create_scheduled_task": {
		summary:  "Schedule a one-time, interval, calendar, or cron Trigger Message for your Issue.",
		category: "scheduled_tasks",
		aliases:  []string{"schedule", "scheduled", "task", "cron", "timer", "reminder", "recurring", "periodic", "daily", "weekly", "monthly", "interval", "create"},
	},
	"get_scheduled_task": {
		summary:  "Read the definition and state of a scheduled task in your Issue.",
		category: "scheduled_tasks",
		aliases:  []string{"schedule", "scheduled", "task", "cron", "timer", "reminder", "read", "detail", "status"},
	},
	"update_scheduled_task": {
		summary:  "Update a scheduled task's schedule, content, or active/paused status.",
		category: "scheduled_tasks",
		aliases:  []string{"schedule", "scheduled", "task", "cron", "timer", "reminder", "update", "edit", "pause", "resume", "active"},
	},
	"delete_scheduled_task": {
		summary:  "Delete a scheduled task in your Issue at its current revision.",
		category: "scheduled_tasks",
		aliases:  []string{"schedule", "scheduled", "task", "cron", "timer", "reminder", "delete", "remove", "cancel"},
	},
}

// SearchRoleTools returns compact summaries for role tools matching all whitespace-separated tokens in keyword.
// An empty or whitespace-only keyword returns every tool allowed for role.
func SearchRoleTools(role, keyword string) []CodeModeToolSummary {
	tools := RoleTools(role)
	tokens := strings.Fields(strings.ToLower(keyword))
	matches := make([]CodeModeToolSummary, 0, len(tools))
	for _, tool := range tools {
		entry := roleToolCatalog[tool.Name]
		summary := entry.summary
		if summary == "" {
			summary = tool.Description
		}
		category := entry.category
		if category == "" {
			category = "general"
		}
		if len(tokens) > 0 {
			haystack := buildToolSearchHaystack(tool, entry, category)
			matched := true
			for _, token := range tokens {
				if !strings.Contains(haystack, token) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		matches = append(matches, CodeModeToolSummary{
			Name:     tool.Name,
			Summary:  summary,
			Category: category,
		})
	}
	return matches
}

func buildToolSearchHaystack(tool mcp.Tool, entry roleToolCatalogEntry, category string) string {
	parts := make([]string, 0, 6+len(entry.aliases))
	parts = append(parts,
		strings.ToLower(tool.Name),
		strings.ReplaceAll(strings.ToLower(tool.Name), "_", " "),
		strings.ToLower(tool.Description),
		strings.ToLower(entry.summary),
		strings.ToLower(category),
		strings.ReplaceAll(strings.ToLower(category), "_", " "),
	)
	for _, alias := range entry.aliases {
		parts = append(parts, strings.ToLower(alias))
	}
	return strings.Join(parts, " ")
}

// DescribeRoleTools resolves tool names within role's whitelist.
// The second return value is false if any requested tool is outside role.
func DescribeRoleTools(role string, names []string) ([]CodeModeToolDescription, bool) {
	allowed := make(map[string]mcp.Tool)
	for _, tool := range RoleTools(role) {
		allowed[tool.Name] = tool
	}
	result := make([]CodeModeToolDescription, 0, len(names))
	for _, name := range names {
		tool, ok := allowed[name]
		if !ok {
			return nil, false
		}
		result = append(result, CodeModeToolDescription{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		})
	}
	return result, true
}
