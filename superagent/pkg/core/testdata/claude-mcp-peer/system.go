package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/superagent/pkg/core"
)

// The system peer receives ordinary Claude user frames and acts only on the
// event batch handed to it by the Driver. Its trace contains no credentials.
func runSystemPeer(mcp *roleMCP, dir string) {
	sessionID := uuid.NewString()
	for _, arg := range os.Args[1:] {
		if id, ok := strings.CutPrefix(arg, "--session-id="); ok {
			sessionID = id
		}
	}
	cwd, err := os.Getwd()
	check(err)
	pid := os.Getpid()
	trace, err := os.Create(filepath.Join(dir, fmt.Sprintf("%d.jsonl", pid)))
	check(err)
	defer trace.Close()
	record := json.NewEncoder(trace)
	log := func(eventID, step string) {
		check(record.Encode(map[string]any{
			"pid": pid, "sessionId": sessionID, "bindingId": mcp.binding.ID, "role": mcp.binding.Role,
			"mcpUrl": mcp.server.URL, "eventId": eventID, "step": step,
		}))
	}
	log("", "opened")
	send := json.NewEncoder(os.Stdout)
	state := func(value string) {
		check(send.Encode(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": value}))
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 512*1024)
	script := systemScript{mcp: mcp, cwd: cwd}
	for scanner.Scan() {
		var frame map[string]any
		check(json.Unmarshal(scanner.Bytes(), &frame))
		if frame["type"] == "control_request" {
			reply, handled := clipeer.ClaimReply(frame, sessionID)
			if !handled {
				reply, handled = clipeer.StatusReply(frame, sessionID, cwd)
			}
			subtype, _ := frame["request"].(map[string]any)["subtype"].(string)
			if !handled {
				reply = clipeer.StartupReply(subtype, frame["request_id"])
			}
			check(send.Encode(reply))
			if subtype == "initialize" {
				check(send.Encode(map[string]string{"type": "system", "subtype": "init", "session_id": sessionID, "cwd": cwd}))
				state("idle")
			}
			continue
		}
		expect(frame["type"] == "user", "unexpected Claude frame type %v", frame["type"])
		content := frame["message"].(map[string]any)["content"]
		header, scalar := content.(string)
		if !scalar {
			header = content.([]any)[0].(map[string]any)["text"].(string)
		}
		var batch struct{ Events []systemEvent }
		check(json.Unmarshal([]byte(header), &batch))
		expect(len(batch.Events) != 0, "empty internal event batch")
		if mcp.binding.ID == "" {
			mcp.initialize()
			expect(mcp.binding.ID != "", "MCP did not identify the SessionBinding")
		}
		state("running")
		for _, event := range batch.Events {
			log(event.ID, "received")
			if step := script.handle(event); step != "" {
				log(event.ID, step)
			}
		}
		check(send.Encode(map[string]any{
			"type": "result", "subtype": "success", "session_id": sessionID, "uuid": uuid.NewString(), "user_message_uuid": frame["uuid"],
		}))
		state("idle")
	}
	check(scanner.Err())
}

type systemEvent struct {
	ID   string `json:"event_id"`
	Kind string
	Refs []struct {
		Kind, ID     string
		IssueID      string `json:"issue_id"`
		GoalRevision int    `json:"goal_revision"`
	}
	Routing   struct{ Round int }
	Issue     core.Issue
	Report    *core.Report
	Truncated bool
}

func (e systemEvent) ref(kind string) string {
	expect(len(e.Refs) == 1 && e.Refs[0].Kind == kind && e.Refs[0].ID != "", "%s has no single %s reference", e.Kind, kind)
	return e.Refs[0].ID
}

type systemScript struct {
	mcp      *roleMCP
	cwd      string
	original string
	question core.OutboxItem
}

func expect(ok bool, format string, args ...any) {
	if !ok {
		check(fmt.Errorf(format, args...))
	}
}

type messageView struct {
	core.Message
	QuotedReply *struct {
		OutboxID   string
		BlockerRef *core.BlockerRef
	}
}

func (s *systemScript) message(id string) messageView {
	return toolResult[messageView](s.mcp, "get_message", map[string]string{"messageId": id})
}

func (m messageView) text() string {
	expect(len(m.Content) == 1 && m.Content[0].Text != nil, "message %s has no single text block", m.ID)
	return m.Content[0].Text.Text
}

func (s *systemScript) handle(e systemEvent) string {
	role := s.mcp.binding.Role
	switch {
	case role == "router" && e.Kind == "route_request":
		message := e.ref("trigger_message")
		expect(e.Routing.Round > 0, "route event %s lacks a routing round", e.ID)
		ids := []string{message}
		decision := toolResult[core.RouteDecision](s.mcp, "route_messages", map[string]any{
			"operationId": e.ID, "triggerEventId": e.ID, "messageIds": ids,
			"rounds": map[string]int{message: e.Routing.Round}, "kind": "route", "reason": "Assign the channel request",
			"targets": []core.RouteTarget{{Create: &core.NewTopic{Title: "Region check", Workspace: s.cwd}, MessageIDs: ids}},
		})
		expect(len(decision.Targets) == 1 && decision.Targets[0].EventIDs[message] != "", "routing did not schedule Topic input")
		return "route_messages"
	case role == "topic" && e.Kind == "routed_message":
		return s.onTopicMessage(e)
	case role == "topic" && e.Kind == "report_submitted":
		return s.onTopicReport(e)
	case role == "issue" && e.Kind == "issue_session_started":
		expect(e.Issue.ID == s.mcp.binding.IssueID && e.Issue.RequirementsRevision > 0, "invalid Issue start snapshot")
		report := s.report(e, "blocked", "A region is required", []string{"Which region should I check?"}, nil)
		expect(report.SessionBindingID == s.mcp.binding.ID, "blocked Report has wrong binding")
		return "submit_blocked_report"
	case role == "issue" && e.Kind == "issue_session_update":
		issue := toolResult[core.WorkReceipt](s.mcp, "get_issue", map[string]any{}).Issue
		expect(issue.ID == e.Issue.ID && issue.CurrentSessionBindingID == s.mcp.binding.ID && issue.Status == "active", "continued Issue has no current active binding")
		expect(len(issue.ResolvedBlockers) == 1 && issue.ResolvedBlockers[0].Resolution != nil, "continued Issue lacks its resolved blocker")
		answer := s.message(issue.ResolvedBlockers[0].Resolution.MessageID)
		region, ok := strings.CutPrefix(answer.text(), "Use region ")
		expect(ok && region != "", "channel reply %s did not specify a region", answer.ID)
		report := s.report(e, "ready", "Region checked: "+region, nil, []string{answer.ID})
		expect(report.SessionBindingID == s.mcp.binding.ID, "ready Report has wrong binding")
		return "submit_ready_report"
	case role == "issue" && e.Kind == "report_reminder":
		// The lifecycle may observe an idle Session before the Report dispatch.
		return ""
	default:
		check(fmt.Errorf("unexpected %s event %s (%s)", role, e.Kind, e.ID))
		return ""
	}
}

func (s *systemScript) report(e systemEvent, kind, summary string, questions, evidence []string) core.Report {
	request := struct {
		core.ReportRequest
		TriggerEventID string `json:"triggerEventId"`
	}{
		ReportRequest: core.ReportRequest{
			OperationID: e.ID, Kind: kind, Summary: summary,
			Questions: questions, Evidence: evidence, GoalRevision: e.Issue.RequirementsRevision,
		},
		TriggerEventID: e.ID,
	}
	if kind == "ready" {
		// Exercise ref-only delivery to this peer's Topic.
		request.Details = strings.Repeat("Verified the region.\n", 500)
	}
	return toolResult[core.Report](s.mcp, "submit_report", request)
}

func (s *systemScript) onTopicMessage(e systemEvent) string {
	msg := s.message(e.ref("trigger_message"))
	if msg.QuotedReply == nil {
		expect(s.original == "", "unexpected unquoted channel Message %s", msg.ID)
		work := toolResult[core.WorkReceipt](s.mcp, "create_issue", map[string]any{
			"operationId": e.ID, "triggerEventId": e.ID, "title": "Check the region", "goal": msg.text(),
			"template": "default", "start": true, "materials": []core.Material{{MessageID: msg.ID}},
		})
		expect(work.SessionBinding != nil && work.SessionBinding.StartEventID != "", "Issue creation did not schedule Issue input")
		s.original = msg.ID
		return "create_issue"
	}
	quote := msg.QuotedReply
	expect(quote.OutboxID == s.question.ID && quote.BlockerRef != nil && *quote.BlockerRef == *s.question.BlockerRef,
		"channel reply %s did not quote the pending question", msg.ID)
	issue := s.topicIssue(quote.BlockerRef.IssueID)
	continued := toolResult[core.WorkReceipt](s.mcp, "update_issue", map[string]any{
		"operationId": e.ID, "triggerEventId": e.ID, "issueId": issue.ID, "expectedRevision": issue.Revision,
		"blockers": map[string]any{
			"resolve":         []core.BlockerResolution{{BlockerID: quote.BlockerRef.BlockerID, Reason: msg.text(), MessageID: msg.ID}},
			"unblockedStatus": "active",
		},
		"materials":    map[string]any{"add": []core.Material{{MessageID: msg.ID}}},
		"sessionInput": map[string]string{"mode": "continue"},
	})
	expect(continued.NotificationEventID != "" && continued.Issue.CurrentSessionBindingID == issue.CurrentSessionBindingID,
		"quote resolution did not continue the current Issue Session")
	return "resolve_blocker"
}

func (s *systemScript) topicIssue(id string) core.Issue {
	return toolResult[core.Issue](s.mcp, "get_issue", map[string]string{"issueId": id})
}

func (s *systemScript) onTopicReport(e systemEvent) string {
	id := e.ref("report")
	ref := e.Refs[0]
	report := toolResult[struct {
		core.Report
		Current bool
	}](s.mcp, "get_report", map[string]string{"issueId": ref.IssueID, "reportId": id})
	expect(report.ID == id && report.IssueID == ref.IssueID && report.Revision == ref.GoalRevision, "Report does not match event %s", e.ID)
	issue := s.topicIssue(ref.IssueID)
	expect(report.Current && report.Revision == issue.RequirementsRevision, "Report %s is not current", report.ID)
	args := map[string]any{"operationId": e.ID, "triggerEventId": e.ID, "issueId": issue.ID, "expectedRevision": issue.Revision}
	switch report.Kind {
	case "blocked":
		expect(!e.Truncated && e.Report != nil && e.Report.ID == id && e.Issue.ID == ref.IssueID, "blocked Report was not inlined")
		expect(len(report.Questions) == 1, "blocked Report %s lacks a single question", report.ID)
		question := report.Questions[0]
		args["blockers"] = map[string]any{"add": []core.BlockerInput{{Kind: "human", Reason: question}}}
		work := toolResult[core.WorkReceipt](s.mcp, "update_issue", args)
		expect(work.Issue.Status == "blocked" && len(work.Issue.Blockers) == 1, "blocked Report did not result in an open blocker")
		s.question = s.sendReply(e.ID, question, &core.BlockerRef{IssueID: issue.ID, BlockerID: work.Issue.Blockers[0].ID})
		return "ask_channel"
	case "ready":
		expect(e.Truncated && e.Issue.ID == "" && e.Report == nil && len(report.Details) > 8192, "ready Report did not exercise ref-only delivery")
		expect(len(report.Evidence) == 1 && len(issue.ResolvedBlockers) == 1 && issue.ResolvedBlockers[0].Resolution != nil &&
			issue.ResolvedBlockers[0].Resolution.MessageID == report.Evidence[0], "Report %s lacks the channel reply as evidence", report.ID)
		args["transition"] = map[string]any{"action": "complete", "reason": "Verified the channel answer", "evidence": []string{report.ID}}
		work := toolResult[core.WorkReceipt](s.mcp, "update_issue", args)
		expect(work.Issue.Status == "completed", "Issue %s did not complete", issue.ID)
		s.sendReply(e.ID, report.Summary, nil)
		return "complete_issue"
	default:
		check(fmt.Errorf("unexpected Report kind %q", report.Kind))
		return ""
	}
}

func (s *systemScript) sendReply(eventID, text string, blocker *core.BlockerRef) core.OutboxItem {
	markdown, err := json.Marshal(map[string]string{"text": text})
	check(err)
	return toolResult[core.OutboxItem](s.mcp, "send_reply", core.ReplyRequest{
		OperationID: eventID, MessageID: s.original, Content: core.StructuredContent{Type: "markdown", Data: markdown}, BlockerRef: blocker,
	})
}
