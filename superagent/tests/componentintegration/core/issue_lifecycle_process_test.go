package core_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestIssueLifecycleSummaryEvidenceAndTerminalReply(t *testing.T) {
	t.Parallel()
	f, _ := corefixture.EventFixture(t, corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	input := corefixture.TriggerInput("consultation")
	source := corefixture.SubmitTriggerInput(t, p, f, input)
	route := corefixture.NewRoute("consultation", []string{source.MessageID}, f.Dir)
	decision := mcpWork[core.RouteDecision](t, router, "route_messages", route)
	id := decision.Targets[0].IssueID
	binding := corefixture.WaitBinding(t, p, "issue", id, "ready")
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", id)
	issue := startRoleMCP(t, f, binding)
	read := func() core.Issue { return mcpWork[core.Issue](t, issue, "get_issue", struct{}{}) }
	require.Equal(t, route.Targets[0].Create.Title, read().Title)
	tools := string(issue.call("tools/list", struct{}{})["result"])
	require.NotContains(t, tools, `"update_issue"`)
	for _, name := range []string{"retitle_issue", "update_issue_summary", "complete_issue", "cancel_issue", "reopen_issue"} {
		require.Contains(t, tools, name)
	}
	renamed := mcpWork[core.Issue](t, issue, "retitle_issue", map[string]any{"operationId": "title", "expectedRevision": 1, "title": "Review"})
	require.Equal(t, "Review", renamed.Title)
	summary := map[string]any{"operationId": "choices", "expectedRevision": renamed.Revision}
	mcpWorkError(t, issue, "update_issue_summary", "invalid_argument", summary)
	summary["summary"] = core.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"Pick","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}`)}
	choices := mcpWork[core.Issue](t, issue, "update_issue_summary", summary)
	require.Equal(t, summary["summary"], *read().Summary)
	replacement := corefixture.MarkdownReply("Chosen")
	update := map[string]any{"operationId": "replace", "expectedRevision": choices.Revision, "summary": replacement}
	replaced := mcpWork[core.Issue](t, issue, "update_issue_summary", update)
	require.Equal(t, replacement, *read().Summary)
	visible := mcpWork[core.Issue](t, router, "get_issue", map[string]string{"issueId": id})
	require.Equal(t, replacement, *visible.Summary)
	require.Empty(t, visible.SessionBindingID)
	clear := map[string]any{"operationId": "clear", "expectedRevision": replaced.Revision, "summary": nil}
	cleared := mcpWork[core.Issue](t, issue, "update_issue_summary", clear)
	require.Nil(t, read().Summary)
	complete := corefixture.CompleteIssue("done", cleared.Revision, source.MessageID)
	invalid := corefixture.CompleteIssue("bad", cleared.Revision, "missing")
	mcpWorkError(t, issue, "complete_issue", "not_found", invalid)
	delete(invalid, "refs")
	mcpWorkError(t, issue, "complete_issue", "invalid_argument", invalid)
	done := mcpWork[core.Issue](t, issue, "complete_issue", complete)
	require.Equal(t, "completed", done.Status)
	require.Equal(t, done, read())
	require.Equal(t, complete["content"], *done.StatusContent)
	p.Stop(t, false)
	p = f.Start()
	issue = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", id, "ready"))
	require.Equal(t, done, mcpWork[core.Issue](t, issue, "complete_issue", complete))
	mcpWorkError(t, issue, "retitle_issue", "failed_precondition", map[string]any{"operationId": "late", "expectedRevision": done.Revision, "title": "Late"})
	follow := corefixture.TriggerInput("follow-up")
	follow.Message.ThreadID = input.Message.ThreadID
	received := corefixture.SubmitTriggerInput(t, p, f, follow)
	corefixture.WaitDelivered(t, p, received.MessageID, "issue", id)
	reply := mcpWork[core.OutboxItem](t, issue, "send_reply", core.ReplyRequest{OperationID: "answer", MessageID: received.MessageID, Content: corefixture.MarkdownReply("Answered")})
	require.Equal(t, received.MessageID, reply.MessageID)
	require.Equal(t, done, read())
	opened := mcpWork[core.Issue](t, issue, "reopen_issue", corefixture.ReopenIssue("resume", done.Revision))
	require.Nil(t, opened.StatusContent)
	require.Equal(t, "active", opened.Status)
	require.Greater(t, opened.LifecycleGeneration, done.LifecycleGeneration)
	require.Equal(t, done, mcpWork[core.Issue](t, issue, "complete_issue", complete))
	require.Equal(t, opened, read())
	history := mcpWork[struct {
		Events []struct {
			Kind    string
			Content *core.StructuredContent
			Refs    []map[string]string
		}
	}](t, issue, "list_internal_events", map[string]int{"limit": 20})
	count := 0
	for _, event := range history.Events {
		if event.Kind == "issue_completed" {
			count++
			require.Equal(t, done.StatusContent, event.Content)
			require.Equal(t, complete["refs"], event.Refs)
		}
	}
	require.Equal(t, 1, count)
}

func TestExecutionTemplateClaudeRoleTools(t *testing.T) {
	endpoint, _, native, _, workspace, project := startClaudeBindingPeer(t)
	require.NoError(t, os.MkdirAll(project, 0o700))
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("role-tools"))
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("roles", []string{source.MessageID}, workspace))
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", issue.OwnerID)
	request := corefixture.TicketInput(workspace, "role-tools")
	request.Content = corefixture.WorkContent("Run the checks and record exact output.")
	ticket := corefixture.RoleWork[core.WorkReceipt](t, p, corefixture.RoleToken(t, f, issue), "create_ticket", request)
	corefixture.WaitWorkEvent(t, p, ticket.SessionBinding.StartEventID, "sent")
	raw, err := os.ReadFile(filepath.Join(native, "mcp.jsonl"))
	require.NoError(t, err)
	observed := map[string][]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Method     string
			Binding    struct{ Role string }
			Disallowed []string
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.Method == "opened" {
			observed[row.Binding.Role] = row.Disallowed
		}
	}
	for _, role := range []string{"router", "issue", "ticket"} {
		require.Contains(t, observed, role)
		for _, tool := range []string{"Agent", "Task", "Workflow"} {
			if role == "issue" {
				require.Contains(t, observed[role], tool)
			} else {
				require.NotContains(t, observed[role], tool)
			}
		}
	}
}
