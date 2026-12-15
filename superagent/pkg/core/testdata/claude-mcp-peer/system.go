package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/superagent/pkg/core"
)

// The system peer receives ordinary Claude user frames and acts only on the
// event batch handed to it by the Driver. Its trace contains no credentials.
func runSystemPeer(input io.Reader, mcp *roleMCP, dir string) {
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
	scanner := bufio.NewScanner(input)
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
				if subtype == "initialize" {
					reply = clipeer.MCPInitializeReply(frame["request_id"])
				} else {
					reply = clipeer.StartupReply(subtype, frame["request_id"])
				}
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
		if mcp.binding.ID == "" {
			mcp.discover()
			expect(mcp.binding.ID != "", "MCP did not identify the SessionBinding")
		}
		inputs := systemInputs(header)
		state("running")
		for _, event := range inputs {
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

func systemInputs(firstBlock string) []systemEvent {
	header := firstBlock
	markdown := !strings.HasPrefix(firstBlock, "{")
	if markdown {
		_, fenced, ok := strings.Cut(firstBlock, "\n\n```json\n")
		expect(ok, "Markdown input lacks an opening JSON fence")
		header, _, ok = strings.Cut(fenced, "\n```\n")
		expect(ok, "Markdown input lacks a closing JSON fence")
	}
	var batch struct {
		Events []systemEvent
		Ticket *core.Ticket
	}
	check(json.Unmarshal([]byte(header), &batch))
	expect(len(batch.Events) != 0, "empty internal event batch")
	for index := range batch.Events {
		event := &batch.Events[index]
		event.Markdown = markdown
		if markdown && (event.Kind == "ticket_session_started" || event.Kind == "ticket_session_update") {
			expect(event.Ticket.ID == "", "event %s repeats a Ticket snapshot", event.ID)
			if batch.Ticket != nil {
				event.Ticket = *batch.Ticket
			}
		}
	}
	return batch.Events
}

type systemEvent struct {
	ID   string `json:"event_id"`
	Kind string
	Refs []struct {
		Kind, ID     string
		TicketID     string `json:"ticket_id"`
		GoalRevision int    `json:"goal_revision"`
	}
	Routing     struct{ RequestEventID string }
	Ticket      core.Ticket
	Report      *core.Report
	Truncated   bool
	QuotedReply *systemQuotedReply
	Markdown    bool `json:"-"`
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
	QuotedReply *systemQuotedReply
}

type systemQuotedReply struct {
	OutboxID   string
	BlockerRef *core.BlockerRef
}

func (s *systemScript) message(id string) messageView {
	return toolResult[messageView](s.mcp, "get_trigger_message", map[string]string{"messageId": id})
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
		expect(e.Routing.RequestEventID == e.ID, "route event %s has a mismatched request ID", e.ID)
		ids := []string{message}
		decision := toolResult[core.RouteDecision](s.mcp, "route_trigger_messages", map[string]any{
			"operationId": e.ID, "triggerEventId": e.ID, "messageIds": ids,
			"requestEventIds": map[string]string{message: e.ID}, "reason": "Assign the channel request",
			"targets": []core.RouteTarget{{Create: &core.NewIssue{Title: "Channel request", Goal: s.message(message).text(), Workspace: s.cwd}, MessageIDs: ids}},
		})
		expect(len(decision.Targets) == 1 && decision.Targets[0].EventIDs[message] != "", "routing did not schedule Issue input")
		return "route_trigger_messages"
	case role == "issue" && e.Kind == "routed_message":
		return s.onIssueMessage(e)
	case role == "issue" && e.Kind == "report_submitted":
		return s.onIssueReport(e)
	case role == "ticket" && e.Kind == "ticket_session_started":
		expect(e.Ticket.ID == s.mcp.binding.TicketID && e.Ticket.RequirementsRevision > 0, "invalid Ticket start snapshot")
		if e.Ticket.Requirements == sizeGoal {
			return s.reportNote(e)
		}
		report := s.report(e, "blocked", "A region is required", []string{"Which region should I check?"}, nil)
		expect(report.SessionBindingID == s.mcp.binding.ID, "blocked Report has wrong binding")
		return "submit_blocked_report"
	case role == "ticket" && e.Kind == "ticket_session_update":
		if e.Ticket.Requirements == digestGoal {
			return s.reportNote(e)
		}
		ticket := toolResult[core.WorkReceipt](s.mcp, "get_ticket", map[string]any{}).Ticket
		expect(ticket.ID == e.Ticket.ID && ticket.CurrentSessionBindingID == s.mcp.binding.ID && ticket.Status == "active", "continued Ticket has no current active binding")
		expect(len(ticket.ResolvedBlockers) == 1 && ticket.ResolvedBlockers[0].Resolution != nil, "continued Ticket lacks its resolved blocker")
		answer := s.message(ticket.ResolvedBlockers[0].Resolution.MessageID)
		region, ok := strings.CutPrefix(answer.text(), "Use region ")
		expect(ok && region != "", "channel reply %s did not specify a region", answer.ID)
		report := s.report(e, "ready", "Region checked: "+region, nil, []string{answer.ID})
		expect(report.SessionBindingID == s.mcp.binding.ID, "ready Report has wrong binding")
		return "submit_ready_report"
	case role == "ticket" && e.Kind == "report_reminder":
		// The lifecycle may observe an idle Session before the Report dispatch.
		return ""
	default:
		check(fmt.Errorf("unexpected %s event %s (%s)", role, e.Kind, e.ID))
		return ""
	}
}

func (s *systemScript) report(e systemEvent, kind, summary string, questions, evidence []string) core.Report {
	var request struct {
		core.ReportRequest
		TriggerEventID string `json:"triggerEventId"`
	}
	request.TriggerEventID = e.ID
	request.ReportRequest = core.ReportRequest{
		OperationID: e.ID, Kind: kind, Summary: summary, Questions: questions, Evidence: evidence,
		GoalRevision: e.Ticket.RequirementsRevision,
	}
	if kind == "ready" {
		// Exercise ref-only delivery to this peer's Issue.
		request.Details = strings.Repeat("Verified the region.\n", 500)
	}
	return toolResult[core.Report](s.mcp, "submit_report", request)
}

func (s *systemScript) onIssueMessage(e systemEvent) string {
	msg := s.message(e.ref("trigger_message"))
	if e.Markdown {
		expect(e.Ticket.ID == "", "routed Message %s contains a Ticket snapshot", msg.ID)
		expect((e.QuotedReply == nil) == (msg.QuotedReply == nil), "event and get_trigger_message disagree about whether Message %s quotes a reply", msg.ID)
		if msg.QuotedReply != nil {
			expect(e.QuotedReply.OutboxID == msg.QuotedReply.OutboxID &&
				e.QuotedReply.BlockerRef != nil && msg.QuotedReply.BlockerRef != nil && *e.QuotedReply.BlockerRef == *msg.QuotedReply.BlockerRef,
				"event and get_trigger_message disagree about the quoted reply for Message %s", msg.ID)
		}
	}
	if msg.QuotedReply == nil {
		expect(s.original == "", "unexpected unquoted channel Message %s", msg.ID)
		s.original = msg.ID
		if value, ok := strings.CutPrefix(msg.text(), "Publish note: "); ok {
			return s.publishNote(e, value, false)
		}
		if value, ok := strings.CutPrefix(msg.text(), "Publish and audit note: "); ok {
			return s.publishNote(e, value, true)
		}
		work := toolResult[core.WorkReceipt](s.mcp, "create_ticket", map[string]any{
			"operationId": e.ID, "triggerEventId": e.ID, "title": "Check the region", "goal": msg.text(),
			"template": "default", "start": true, "materials": []core.Material{{MessageID: msg.ID}},
		})
		expect(work.SessionBinding != nil && work.SessionBinding.StartEventID != "", "Ticket creation did not schedule Ticket input")
		return "create_ticket"
	}
	quote := msg.QuotedReply
	expect(quote.OutboxID == s.question.ID && quote.BlockerRef != nil && *quote.BlockerRef == *s.question.BlockerRef,
		"channel reply %s did not quote the pending question", msg.ID)
	ticket := s.issueTicket(quote.BlockerRef.TicketID)
	continued := toolResult[core.WorkReceipt](s.mcp, "update_ticket", map[string]any{
		"operationId": e.ID, "triggerEventId": e.ID, "ticketId": ticket.ID, "expectedRevision": ticket.Revision,
		"blockers": map[string]any{
			"resolve":         []core.BlockerResolution{{BlockerID: quote.BlockerRef.BlockerID, Reason: msg.text(), MessageID: msg.ID}},
			"unblockedStatus": "active",
		},
		"materials":    map[string]any{"add": []core.Material{{MessageID: msg.ID}}},
		"sessionInput": map[string]string{"mode": "continue"},
	})
	expect(continued.NotificationEventID != "" && continued.Ticket.CurrentSessionBindingID == ticket.CurrentSessionBindingID,
		"quote resolution did not continue the current Ticket Session")
	return "resolve_blocker"
}

func (s *systemScript) issueTicket(id string) core.Ticket {
	return toolResult[core.Ticket](s.mcp, "get_ticket", map[string]string{"ticketId": id})
}

func (s *systemScript) onIssueReport(e systemEvent) string {
	id := e.ref("report")
	ref := e.Refs[0]
	report := toolResult[struct {
		core.Report
		Current bool
	}](s.mcp, "get_report", map[string]string{"ticketId": ref.TicketID, "reportId": id})
	expect(report.ID == id && report.TicketID == ref.TicketID && report.Revision == ref.GoalRevision, "Report does not match event %s", e.ID)
	ticket := s.issueTicket(ref.TicketID)
	expect(report.Current && report.Revision == ticket.RequirementsRevision, "Report %s is not current", report.ID)
	args := map[string]any{"operationId": e.ID, "triggerEventId": e.ID, "ticketId": ticket.ID, "expectedRevision": ticket.Revision}
	if ticket.Requirements == sizeGoal || ticket.Requirements == digestGoal {
		return s.acceptNoteReport(e, ticket, report.Report)
	}
	switch report.Kind {
	case "blocked":
		expect(!e.Truncated && e.Report != nil && e.Report.ID == id && e.Ticket.ID == ref.TicketID, "blocked Report was not inlined")
		expect(len(report.Questions) == 1, "blocked Report %s lacks a single question", report.ID)
		question := report.Questions[0]
		args["blockers"] = map[string]any{"add": []core.BlockerInput{{Kind: "human", Reason: question}}}
		work := toolResult[core.WorkReceipt](s.mcp, "update_ticket", args)
		expect(work.Ticket.Status == "blocked" && len(work.Ticket.Blockers) == 1, "blocked Report did not result in an open blocker")
		s.question = s.sendReply(e.ID, question, &core.BlockerRef{TicketID: ticket.ID, BlockerID: work.Ticket.Blockers[0].ID})
		return "ask_channel"
	case "ready":
		expect(e.Truncated && e.Ticket.ID == "" && e.Report == nil && len(report.Details) > 8192, "ready Report did not exercise ref-only delivery")
		expect(len(report.Evidence) == 1 && len(ticket.ResolvedBlockers) == 1 && ticket.ResolvedBlockers[0].Resolution != nil &&
			ticket.ResolvedBlockers[0].Resolution.MessageID == report.Evidence[0], "Report %s lacks the channel reply as evidence", report.ID)
		args["transition"] = map[string]any{"action": "complete", "reason": "Verified the channel answer", "evidence": []string{report.ID}}
		work := toolResult[core.WorkReceipt](s.mcp, "update_ticket", args)
		expect(work.Ticket.Status == "completed", "Ticket %s did not complete", ticket.ID)
		s.sendReply(e.ID, report.Summary, nil)
		return "complete_ticket"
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
