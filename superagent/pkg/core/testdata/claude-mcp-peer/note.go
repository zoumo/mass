// The note scenarios use the native peer's working directory. All business
// state changes go through the role's injected MCP connection.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/superagent/pkg/core"
)

const (
	noteFile   = "release-note.txt"
	sizeGoal   = "Measure the release note in bytes"
	digestGoal = "Verify the release note SHA-256"
)

func (s *systemScript) issue() core.Issue {
	return toolResult[core.Issue](s.mcp, "get_issue", map[string]any{})
}

func (s *systemScript) issueCompletion(event, reason string) map[string]any {
	issue := s.issue()
	data, err := json.Marshal(map[string]string{"text": reason})
	check(err)
	expect(issue.Status == "active", "Issue %s was already %s", issue.ID, issue.Status)
	return map[string]any{
		"operationId": event + "-complete", "triggerEventId": event,
		"expectedRevision": issue.Revision, "content": core.StructuredContent{Type: "markdown", Data: data}, "refs": []map[string]string{{"kind": "internal_event", "id": event}},
	}
}

func (s *systemScript) publishNote(e systemEvent, value string, audit bool) string {
	issue := s.issue()
	bound, err := os.Stat(issue.Workspace)
	check(err)
	cwd, err := os.Stat(s.cwd)
	check(err)
	expect(os.SameFile(bound, cwd), "Issue process did not start in its bound workspace")
	path := filepath.Join(s.cwd, noteFile)
	check(os.WriteFile(path, []byte(value), 0o600))
	data, err := os.ReadFile(path)
	check(err)
	expect(string(data) == value, "note readback differs")
	if !audit {
		s.sendReply(e.ID, string(data))
		toolResult[core.Issue](s.mcp, "complete_issue", s.issueCompletion(e.ID, "Published "+string(data)))
		return "publish_and_complete"
	}
	work := toolResult[core.WorkReceipt](s.mcp, "create_ticket", map[string]any{
		"operationId": e.ID, "triggerEventId": e.ID, "title": "Audit the release note",
		"content": markdown(sizeGoal), "template": "review",
	})
	expect(work.Ticket.IssueID == issue.ID, "wrong Ticket owner")
	s.expectFailure("complete_issue", s.issueCompletion(e.ID, "Published "+value), "failed_precondition")
	return "publish_and_delegate"
}

func (s *systemScript) expectFailure(tool string, args map[string]any, code string) {
	var reply struct {
		IsError           bool
		StructuredContent struct{ Error core.Error }
	}
	s.mcp.request("tools/call", map[string]any{"name": tool, "arguments": args}, &reply)
	expect(reply.IsError && reply.StructuredContent.Error.Code == code, "%s expected %s, got %+v", tool, code, reply)
}

func noteResult(goal string, data []byte) string {
	if goal == sizeGoal {
		return fmt.Sprintf("%d bytes", len(data))
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func (s *systemScript) reportNote(e systemEvent) string {
	data, err := os.ReadFile(filepath.Join(s.cwd, noteFile))
	check(err)
	s.replyIssue(e, noteResult(e.Content.Data.Text, data))
	return "report_note"
}
func (s *systemScript) acceptNoteReply(e systemEvent, args map[string]any) string {
	data, err := os.ReadFile(filepath.Join(s.cwd, noteFile))
	check(err)
	if e.Content.Data.Text == noteResult(sizeGoal, data) {
		args["content"] = markdown(digestGoal)
		toolResult[core.WorkReceipt](s.mcp, "send_to_ticket", args)
		return "request_digest"
	}
	expect(e.Content.Data.Text == noteResult(digestGoal, data), "digest mismatch")
	toolResult[core.WorkReceipt](s.mcp, "complete_ticket", args)
	reason := fmt.Sprintf("Published %s (%s)", string(data), e.Content.Data.Text)
	s.sendReply(e.ID, reason)
	toolResult[core.Issue](s.mcp, "complete_issue", s.issueCompletion(e.ID, reason))
	return "accept_and_complete"
}
