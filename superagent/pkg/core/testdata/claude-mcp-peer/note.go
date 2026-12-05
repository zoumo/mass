// The note scenarios use the native peer's working directory. All business
// state changes go through the role's injected MCP connection.
package main

import (
	"crypto/sha256"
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

func transition(reason string, evidence ...string) map[string]any {
	return map[string]any{"action": "complete", "reason": reason, "evidence": evidence}
}

func (s *systemScript) issue() core.Issue {
	return toolResult[core.Issue](s.mcp, "get_issue", map[string]any{})
}

func (s *systemScript) issueCompletion(event, reason string, evidence []string) map[string]any {
	issue := s.issue()
	expect(issue.Status == "active", "Issue %s was already %s", issue.ID, issue.Status)
	return map[string]any{
		"operationId": event + "-complete", "triggerEventId": event,
		"expectedRevision": issue.Revision, "transition": transition(reason, evidence...),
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
		s.sendReply(e.ID, string(data), nil)
		toolResult[core.Issue](s.mcp, "update_issue", s.issueCompletion(e.ID, "Published "+string(data), []string{noteFile}))
		return "publish_and_complete"
	}
	work := toolResult[core.WorkReceipt](s.mcp, "create_ticket", map[string]any{
		"operationId": e.ID, "triggerEventId": e.ID, "title": "Audit the release note",
		"goal": sizeGoal, "template": "review", "start": true,
	})
	expect(work.Ticket.IssueID == issue.ID, "wrong Ticket owner")
	s.expectFailure("update_issue", s.issueCompletion(e.ID, "Published "+value, []string{noteFile}), "failed_precondition")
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
	summary := noteResult(e.Ticket.Requirements, data)
	toolResult[core.Report](s.mcp, "submit_report", map[string]any{
		"operationId": e.ID, "triggerEventId": e.ID, "kind": "ready", "goalRevision": e.Ticket.RequirementsRevision,
		"summary": summary, "evidence": []string{noteFile},
	})
	return "report_note"
}

func (s *systemScript) acceptNoteReport(e systemEvent, ticket core.Ticket, r core.Report) string {
	data, err := os.ReadFile(filepath.Join(s.cwd, noteFile))
	check(err)
	expect(r.Kind == "ready" && r.Summary == noteResult(ticket.Requirements, data), "Report does not match the file")
	args := map[string]any{"operationId": e.ID, "triggerEventId": e.ID, "ticketId": ticket.ID, "expectedRevision": ticket.Revision}
	if ticket.Requirements == sizeGoal {
		args["goal"] = digestGoal
		updated := toolResult[core.WorkReceipt](s.mcp, "update_ticket", args)
		s.expectFailure("update_ticket", map[string]any{
			"operationId": e.ID + "-stale", "triggerEventId": e.ID,
			"ticketId": ticket.ID, "expectedRevision": updated.Ticket.Revision,
			"transition": transition("Check superseded measurement", r.ID),
		}, "failed_precondition")
		toolResult[core.WorkReceipt](s.mcp, "update_ticket", map[string]any{
			"operationId": e.ID + "-continue", "triggerEventId": e.ID,
			"ticketId": ticket.ID, "expectedRevision": updated.Ticket.Revision, "sessionInput": map[string]string{"mode": "continue"},
		})
		return "reject_superseded_report"
	}
	args["transition"] = transition("Verified the workspace digest", r.ID)
	toolResult[core.WorkReceipt](s.mcp, "update_ticket", args)
	reason := fmt.Sprintf("Published %s (%s)", string(data), r.Summary)
	accepted := toolResult[core.Ticket](s.mcp, "get_ticket", map[string]any{"ticketId": ticket.ID, "include": []string{"reports"}})
	expect(len(accepted.Reports) == 2 && accepted.Reports[0].Revision < r.Revision, "expected the superseded Report in Ticket history")
	s.expectFailure("update_issue", s.issueCompletion(e.ID, reason, []string{accepted.Reports[0].ID}), "failed_precondition")
	completion := s.issueCompletion(e.ID, reason, []string{noteFile, r.ID})
	s.sendReply(e.ID, reason, nil)
	toolResult[core.Issue](s.mcp, "update_issue", completion)
	return "accept_and_complete"
}
