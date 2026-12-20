package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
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
		Ticket *ticketpkg.Ticket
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
	ID          string `json:"event_id"`
	Kind        string
	Refs        []ticketpkg.EventReference
	Routing     struct{ RequestEventID string }
	Ticket      ticketpkg.Ticket
	TicketID    string
	Content     struct{ Data struct{ Text string } }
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
	question delivery.OutboxItem
	ticketID string
}

func expect(ok bool, format string, args ...any) {
	if !ok {
		check(fmt.Errorf(format, args...))
	}
}

type messageView struct {
	model.Message
	QuotedReply *systemQuotedReply
}

type systemQuotedReply struct {
	OutboxID string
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
		decision := toolResult[routing.RouteDecision](s.mcp, "route_trigger_messages", map[string]any{
			"operationId": e.ID, "triggerEventId": e.ID, "messageIds": ids,
			"requestEventIds": map[string]string{message: e.ID}, "reason": "Assign the channel request",
			"targets": []routing.RouteTarget{{Create: &routing.NewIssue{Title: "Channel request", Workspace: s.cwd}, MessageIDs: ids}},
		})
		expect(len(decision.Targets) == 1 && decision.Targets[0].EventIDs[message] != "", "routing did not schedule Issue input")
		return "route_trigger_messages"
	case role == "issue" && e.Kind == "routed_message":
		return s.onIssueMessage(e)
	case role == "issue" && e.Kind == "ticket_reply":
		return s.onTicketReply(e)
	case role == "ticket" && e.Kind == "ticket_session_started":
		expect(e.Ticket.ID == s.mcp.binding.TicketID && e.Content.Data.Text != "", "invalid Ticket start snapshot")
		if e.Content.Data.Text == sizeGoal {
			return s.replyNote(e)
		}
		s.replyIssue(e, "Which region should I check?")
		return "request_input"
	case role == "ticket" && e.Kind == "ticket_session_update":
		if e.Content.Data.Text == digestGoal {
			return s.replyNote(e)
		}
		ticket := toolResult[ticketpkg.WorkReceipt](s.mcp, "get_ticket", map[string]any{}).Ticket
		expect(ticket.ID == e.Ticket.ID && ticket.CurrentSessionBindingID == s.mcp.binding.ID && ticket.Status == "active", "continued Ticket has no current active binding")
		answer := s.message(e.ref("trigger_message"))
		region, ok := strings.CutPrefix(answer.text(), "Use region ")
		expect(ok && region != "", "channel reply %s did not specify a region", answer.ID)
		s.replyIssue(e, "Region checked: "+region)
		return "reply_with_result"
	case role == "ticket" && e.Kind == "reply_reminder":
		// The lifecycle may observe an idle Session before reply delivery.
		return ""
	default:
		check(fmt.Errorf("unexpected %s event %s (%s)", role, e.Kind, e.ID))
		return ""
	}
}

func markdown(text string) model.StructuredContent {
	data, err := json.Marshal(map[string]string{"text": text})
	check(err)
	return model.StructuredContent{Type: "markdown", Data: data}
}
func (s *systemScript) replyIssue(e systemEvent, text string) {
	toolResult[ticketpkg.ReplyReceipt](s.mcp, "reply_issue", map[string]any{"operationId": e.ID, "triggerEventId": e.ID, "content": markdown(text)})
}
func (s *systemScript) onIssueMessage(e systemEvent) string {
	msg := s.message(e.ref("trigger_message"))
	if e.Markdown {
		expect(e.Ticket.ID == "", "routed Message %s contains a Ticket snapshot", msg.ID)
		expect((e.QuotedReply == nil) == (msg.QuotedReply == nil), "event and get_trigger_message disagree about whether Message %s quotes a reply", msg.ID)
		if msg.QuotedReply != nil {
			expect(e.QuotedReply.OutboxID == msg.QuotedReply.OutboxID,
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
		work := toolResult[ticketpkg.WorkReceipt](s.mcp, "create_ticket", map[string]any{
			"operationId": e.ID, "triggerEventId": e.ID, "title": "Check the region", "content": markdown(msg.text()),
			"template": "default", "refs": []ticketpkg.EventReference{{Kind: "trigger_message", ID: msg.ID}},
		})
		expect(work.SessionBinding != nil && work.SessionBinding.StartEventID != "", "Ticket creation did not schedule Ticket input")
		return "create_ticket"
	}
	quote := msg.QuotedReply
	expect(quote.OutboxID == s.question.ID, "unexpected quoted reply")
	ticket := s.issueTicket(s.ticketID)
	continued := toolResult[ticketpkg.WorkReceipt](s.mcp, "send_to_ticket", map[string]any{
		"operationId": e.ID, "triggerEventId": e.ID, "ticketId": ticket.ID, "expectedRevision": ticket.Revision,
		"content": markdown(msg.text()), "refs": []ticketpkg.EventReference{{Kind: "trigger_message", ID: msg.ID}}})
	expect(continued.NotificationEventID != "" && continued.Ticket.CurrentSessionBindingID == ticket.CurrentSessionBindingID,
		"quote resolution did not continue the current Ticket Session")
	return "send_to_ticket"
}

func (s *systemScript) issueTicket(id string) ticketpkg.Ticket {
	return toolResult[ticketpkg.Ticket](s.mcp, "get_ticket", map[string]string{"ticketId": id})
}

func (s *systemScript) onTicketReply(e systemEvent) string {
	ticket := s.issueTicket(e.TicketID)
	text := e.Content.Data.Text
	args := map[string]any{"operationId": e.ID, "triggerEventId": e.ID, "ticketId": ticket.ID, "expectedRevision": ticket.Revision, "content": markdown(text), "refs": []ticketpkg.EventReference{{Kind: "internal_event", ID: e.ID}}}
	if ticket.Title == "Audit the release note" {
		return s.acceptNoteReply(e, args)
	}
	if text == "Which region should I check?" {
		s.ticketID = ticket.ID
		toolResult[ticketpkg.WorkReceipt](s.mcp, "block_ticket", args)
		s.question = s.sendReply(e.ID, text)
		return "ask_channel"
	}
	expect(strings.HasPrefix(text, "Region checked: "), "unexpected reply")
	toolResult[ticketpkg.WorkReceipt](s.mcp, "complete_ticket", args)
	s.sendReply(e.ID, text)
	return "complete_ticket"
}
func (s *systemScript) sendReply(eventID, text string) delivery.OutboxItem {
	return toolResult[delivery.OutboxItem](s.mcp, "reply_trigger_message", delivery.ReplyRequest{OperationID: eventID, MessageID: s.original, Content: markdown(text)})
}
