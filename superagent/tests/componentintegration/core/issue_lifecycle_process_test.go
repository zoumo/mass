package core_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func issueBlockArgs(id string, revision int, reason any) map[string]any {
	return map[string]any{"operationId": id, "expectedRevision": revision, "reason": reason}
}

func TestIssueBlockPersistsUntilExplicitClear(t *testing.T) {
	t.Parallel()
	f, _ := corefixture.EventFixture(t, corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	binding, _ := workBoundaryIssue(t, f, p)
	issue := startRoleMCP(t, f, binding)
	read := func() issuepkg.Issue { return mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}) }
	original := mcpWork[issuepkg.Issue](t, issue, "update_issue_summary", map[string]any{"operationId": "summary", "expectedRevision": 1, "summary": corefixture.MarkdownReply("Design reviewed")})
	const tool = "update_issue_block"
	for _, field := range []string{"operationId", "expectedRevision", "reason"} {
		incomplete := issueBlockArgs("missing", original.Revision, nil)
		delete(incomplete, field)
		mcpWorkError(t, issue, tool, "invalid_argument", incomplete)
	}
	for _, bad := range []any{"", map[string]any{}, corefixture.MarkdownReply("  ")} {
		mcpWorkError(t, issue, tool, "invalid_argument", issueBlockArgs("bad", original.Revision, bad))
	}
	require.Equal(t, original, read())
	reason := corefixture.MarkdownReply("Confirm design and implementation")
	request := issueBlockArgs("wait", original.Revision, reason)
	db := issueRecoveryDB(t, f)
	_, err := db.ExecContext(t.Context(), `CREATE TRIGGER reject_block BEFORE INSERT ON internal_events WHEN NEW.kind='issue_blocked' BEGIN SELECT RAISE(ABORT,'block'); END`)
	require.NoError(t, err)
	mcpWorkError(t, issue, tool, "unavailable", request)
	require.Equal(t, original, read())
	require.Empty(t, corefixture.WorkEvents(t, p, "issue_blocked"))
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_block")
	require.NoError(t, err)
	blocked := mcpWork[issuepkg.Issue](t, issue, tool, request)
	require.Equal(t, "blocked", blocked.Status)
	require.Equal(t, reason, *blocked.StatusContent)
	require.Equal(t, original.Revision+1, blocked.Revision)
	require.Greater(t, blocked.UpdatedAt, original.UpdatedAt)
	require.Equal(t, original.SessionBindingID, blocked.SessionBindingID)
	mcpWorkError(t, issue, tool, "conflict", issueBlockArgs("wait", original.Revision, nil))
	mcpWorkError(t, issue, tool, "conflict", issueBlockArgs("stale", original.Revision, nil))
	for _, id := range []string{"extra-context", "design-approved"} {
		received := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput(id))
		corefixture.WaitDelivered(t, p, received.MessageID, "issue", binding.OwnerID)
		require.Equal(t, blocked, read())
	}
	remaining := corefixture.MarkdownReply("Confirm implementation")
	revised := mcpWork[issuepkg.Issue](t, issue, tool, issueBlockArgs("narrow", blocked.Revision, remaining))
	require.Equal(t, "blocked", revised.Status)
	require.Equal(t, remaining, *revised.StatusContent)
	p.Stop(t, false)
	p = f.Start()
	issue = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", binding.OwnerID, "ready"))
	require.Equal(t, revised, read())
	confirmed := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("implementation-approved"))
	corefixture.WaitDelivered(t, p, confirmed.MessageID, "issue", binding.OwnerID)
	require.Equal(t, blocked, mcpWork[issuepkg.Issue](t, issue, tool, request))
	require.Equal(t, revised, read())
	current := revised
	for _, id := range []string{"clear", "clear-again"} {
		cleared := mcpWork[issuepkg.Issue](t, issue, tool, issueBlockArgs(id, current.Revision, nil))
		require.Equal(t, "active", cleared.Status)
		require.Nil(t, cleared.StatusContent)
		require.Equal(t, current.Revision+1, cleared.Revision)
		require.Equal(t, original.Summary, cleared.Summary)
		current = cleared
	}
	require.Equal(t, blocked, mcpWork[issuepkg.Issue](t, issue, tool, request))
	require.Equal(t, current, read())
	history := internalRows(t, f, "kind IN ('issue_blocked','issue_unblocked')")
	require.Len(t, history, 4)
	for i, want := range []string{"issue_blocked", "issue_blocked", "issue_unblocked", "issue_unblocked"} {
		require.Equal(t, want, history[i].Kind)
		require.Empty(t, history[i].Status)
	}
	for i, want := range []model.StructuredContent{reason, remaining} {
		var content model.StructuredContent
		require.NoError(t, json.Unmarshal(history[i].Content, &content))
		require.Equal(t, want, content)
	}
	t.Logf("%s blocked r%d, restored revised reason r%d, active r%d", binding.OwnerID, blocked.Revision, revised.Revision, current.Revision)
}

func TestIssueBlockConcurrentDecisions(t *testing.T) {
	t.Parallel()
	f, _ := corefixture.EventFixture(t, corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	_, token := workBoundaryIssue(t, f, p)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, id := range []string{"design", "implementation"} {
		wg.Go(func() {
			codes[i], _ = corefixture.RequestMCPTool(t, p.Endpoint, "update_issue_block", token, issueBlockArgs(id, 1, corefixture.MarkdownReply(id)))
		})
	}
	wg.Wait()
	require.ElementsMatch(t, []int{200, 409}, codes)
	current := corefixture.RoleWork[issuepkg.Issue](t, p, token, "get_issue", struct{}{})
	require.Equal(t, 2, current.Revision)
	require.Equal(t, "blocked", current.Status)
	require.Len(t, corefixture.WorkEvents(t, p, "issue_blocked"), 1)
}

func TestIssueLifecycleSummaryEvidenceAndTerminalReply(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	input := corefixture.TriggerInput("consultation")
	source := corefixture.SubmitTriggerInput(t, p, f, input)
	route := corefixture.NewRoute("consultation", f.Dir, source)
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", route)
	id := decision.Targets[0].IssueID
	binding := corefixture.WaitBinding(t, p, "issue", id, "ready")
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", id)
	issue := startRoleMCP(t, f, binding)
	read := func() issuepkg.Issue { return mcpWork[issuepkg.Issue](t, issue, "get_issue", struct{}{}) }
	require.Equal(t, route.Targets[0].Create.Title, read().Title)
	tools := string(issue.call("tools/list", struct{}{})["result"])
	require.NotContains(t, tools, `"update_issue"`)
	for _, name := range []string{"retitle_issue", "update_issue_summary", "update_issue_block", "complete_issue", "cancel_issue", "reopen_issue"} {
		require.Contains(t, tools, name)
	}
	renamed := mcpWork[issuepkg.Issue](t, issue, "retitle_issue", map[string]any{"operationId": "title", "expectedRevision": 1, "title": "Review"})
	require.Equal(t, "Review", renamed.Title)
	summary := map[string]any{"operationId": "choices", "expectedRevision": renamed.Revision}
	mcpWorkError(t, issue, "update_issue_summary", "invalid_argument", summary)
	summary["summary"] = model.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"Pick","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}`)}
	choices := mcpWork[issuepkg.Issue](t, issue, "update_issue_summary", summary)
	require.Equal(t, summary["summary"], *read().Summary)
	replacement := corefixture.MarkdownReply("Chosen")
	update := map[string]any{"operationId": "replace", "expectedRevision": choices.Revision, "summary": replacement}
	replaced := mcpWork[issuepkg.Issue](t, issue, "update_issue_summary", update)
	require.Equal(t, replacement, *read().Summary)
	visible := mcpWork[issuepkg.Issue](t, router, "get_issue", map[string]string{"issueId": id})
	require.Equal(t, replacement, *visible.Summary)
	require.Empty(t, visible.SessionBindingID)
	clearSummary := map[string]any{"operationId": "clear", "expectedRevision": replaced.Revision, "summary": nil}
	cleared := mcpWork[issuepkg.Issue](t, issue, "update_issue_summary", clearSummary)
	require.Nil(t, read().Summary)
	blocked := mcpWork[issuepkg.Issue](t, issue, "update_issue_block", issueBlockArgs("wait", cleared.Revision, corefixture.MarkdownReply("Confirm scope")))
	complete := corefixture.CompleteIssue("done", blocked.Revision, source.MessageID)
	invalid := corefixture.CompleteIssue("bad", blocked.Revision, "missing")
	mcpWorkError(t, issue, "complete_issue", "not_found", invalid)
	delete(invalid, "refs")
	mcpWorkError(t, issue, "complete_issue", "invalid_argument", invalid)
	done := mcpWork[issuepkg.Issue](t, issue, "complete_issue", complete)
	require.Equal(t, "completed", done.Status)
	require.Equal(t, complete["content"], *done.StatusContent)
	waitIssueArchive(t, boundary, p, binding)
	p.Stop(t, false)
	p = f.Start()
	mcpWorkError(t, issue, "complete_issue", "stale_binding", complete)
	follow := corefixture.TriggerInput("follow-up")
	follow.Message.ThreadID = input.Message.ThreadID
	received := corefixture.SubmitTriggerInput(t, p, f, follow)
	corefixture.WaitDelivered(t, p, received.MessageID, "issue", id)
	reply := mcpWork[delivery.OutboxItem](t, issue, "reply_trigger_message", delivery.ReplyRequest{OperationID: "answer", MessageID: received.MessageID, Content: corefixture.MarkdownReply("Answered")})
	require.Equal(t, received.MessageID, reply.MessageID)
	require.Equal(t, done, read())
	for _, reason := range []any{nil, replacement} {
		mcpWorkError(t, issue, "update_issue_block", "failed_precondition", issueBlockArgs("late-block", done.Revision, reason))
	}
	require.Equal(t, done, mcpWork[issuepkg.Issue](t, issue, "complete_issue", complete))
	mcpWorkError(t, issue, "retitle_issue", "failed_precondition", map[string]any{"operationId": "late", "expectedRevision": done.Revision, "title": "Late"})
	opened := mcpWork[issuepkg.Issue](t, issue, "reopen_issue", corefixture.ReopenIssue("resume", done.Revision))
	require.Nil(t, opened.StatusContent)
	require.Equal(t, "active", opened.Status)
	require.Greater(t, opened.Revision, done.Revision)
	require.Equal(t, done, mcpWork[issuepkg.Issue](t, issue, "complete_issue", complete))
	require.Equal(t, opened, read())
	history := mcpWork[struct {
		Events []struct {
			Kind    string
			Content *model.StructuredContent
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
	defer logClaudeFixtureRouteFailure(t, f.Data, native, source.EventID)
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("roles", workspace, source))
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", issue.OwnerID)
	request := corefixture.TicketInput(workspace, "role-tools")
	request.Content = corefixture.WorkContent("Run the checks and record exact output.")
	ticket := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, corefixture.RoleToken(t, f, issue), "create_ticket", request)
	corefixture.WaitWorkEvent(t, p, ticket.SessionBinding.StartEventID, "sent")
	// The native MCP client calls its first tool after Core publishes readiness.
	// The work receipt can arrive before the client records that call.
	observed := map[string][]string{}
	require.Eventually(t, func() bool {
		for _, row := range readClaudeOpens(native) {
			observed[row.Binding.Role] = row.Disallowed
		}
		return len(observed) == 3
	}, 5*time.Second, 25*time.Millisecond)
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

type claudeOpen struct {
	Method           string
	NativePID        int
	Binding          struct{ ID, Role string }
	Tool             string
	Resumed          bool
	Disallowed       []string
	CredentialSHA256 string
}

func readClaudeOpens(dir string) []claudeOpen {
	raw, err := os.ReadFile(filepath.Join(dir, "mcp.jsonl"))
	if err != nil {
		return nil
	}
	var opened []claudeOpen
	for line := range strings.SplitSeq(string(raw), "\n") {
		var row claudeOpen
		if json.Unmarshal([]byte(line), &row) == nil && row.Method == "opened" {
			opened = append(opened, row)
		}
	}
	return opened
}
