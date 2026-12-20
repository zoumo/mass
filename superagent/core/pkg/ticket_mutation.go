package core

import (
	"context"
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	ticketSessionStarted    = "ticket_session_started"
	ticketSessionUpdateKind = "ticket_session_update"
	ticketReplyKind         = "ticket_reply"
	replyReminderKind       = "reply_reminder"
	uncertainReplyKind      = "ticket_execution_unconfirmed"
)

type TicketRequest struct {
	OperationID      string                   `json:"operationId"`
	TicketID         string                   `json:"ticketId"`
	ExpectedRevision int                      `json:"expectedRevision"`
	Content          *model.StructuredContent `json:"content,omitempty"`
	Refs             []EventReference         `json:"refs,omitempty"`
}

type ticketDecision struct {
	Digest string      `json:"digest"`
	Result WorkReceipt `json:"result"`
}

func ticketEvent(t Ticket, id, kind string, content *model.StructuredContent, refs []EventReference) internalEvent {
	return internalEvent{
		ID: id, Kind: kind, Content: content, Refs: refs,
		Sender: eventIdentity{Kind: "issue", IssueID: t.IssueID}, Recipient: eventIdentity{Kind: "ticket", TicketID: t.ID},
	}
}

func markdownText(text string) *model.StructuredContent {
	data, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		panic(err) // A string-only Markdown payload is always JSON encodable.
	}
	return &model.StructuredContent{Type: "markdown", Data: data}
}

func canInlineRefs(tool string) bool {
	switch tool {
	case "create_ticket", "reopen_ticket", "send_to_ticket", "supplement_ticket", "reply_issue":
		return true
	}
	return false
}

// Decode presence before collapsing false and omission to the same digest and stored JSON.
func decodeTicketInput(raw []byte, tool string, dst any) error {
	decodeRef := jsonv2.UnmarshalFunc(func(data []byte, ref *EventReference) error {
		var input struct {
			Kind   string          `json:"kind"`
			ID     string          `json:"id"`
			Inline json.RawMessage `json:"inline"`
		}
		if err := jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)); err != nil {
			return err
		}
		ref.Kind, ref.ID = input.Kind, input.ID
		if input.Inline != nil {
			if !canInlineRefs(tool) || ref.Kind != delivery.MessageRefKind || string(input.Inline) == "null" {
				return model.Problem("invalid_argument", "invalid inline selection")
			}
			return decodeStrict(input.Inline, &ref.Inline)
		}
		return nil
	})
	if err := jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(decodeRef)); err != nil {
		return model.Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	return nil
}

func (s *Store) ticketCommand(ctx context.Context, b SessionBinding, tool string, raw []byte) (json.RawMessage, error) {
	var create CreateTicketRequest
	var r TicketRequest
	if tool == "create_ticket" {
		if err := decodeTicketInput(raw, tool, &create); err != nil {
			return nil, err
		}
		r.OperationID, r.Content, r.Refs = create.OperationID, create.Content, create.Refs
	} else if err := decodeTicketInput(raw, tool, &r); err != nil {
		return nil, err
	}
	if r.Content != nil {
		if err := r.Content.Normalize(); err != nil {
			return nil, err
		}
	} else if (tool != "create_ticket" && tool != "reopen_ticket") || len(r.Refs) > 0 {
		return nil, model.Problem("invalid_argument", "content is required")
	}
	if tool == "complete_ticket" && len(r.Refs) == 0 {
		return nil, model.Problem("invalid_argument", "completion requires evidence references")
	}
	return s.commitWork(ctx, b, tool, r.OperationID, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		id := model.CreationKey("evt", b.ID, r.OperationID)
		digest := model.CreationDigest([]any{tool, r})
		if tool == "create_ticket" {
			digest = model.CreationDigest(create)
		}
		var prior ticketDecision
		err := readJSON(ctx, tx, "SELECT internal_info FROM internal_events WHERE event_id=?", &prior, id)
		if err == nil {
			if prior.Digest != digest {
				return nil, model.Problem("conflict", "operationId already used for another decision")
			}
			markMCPTicketTarget(ctx, prior.Result.Ticket.ID)
			return prior.Result, nil
		}
		if errorCode(err) != "not_found" {
			return nil, err
		}
		issue, err := currentIssue(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		if issue.SessionBindingID != b.ID {
			return nil, model.Problem("stale_binding", "Issue binding changed")
		}
		for _, ref := range r.Refs {
			if err := issuepkg.CheckEvidence(ctx, tx, issue.ID, issuepkg.EventReference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline}); err != nil {
				return nil, err
			}
		}
		result, event, err := s.applyTicketCommand(ctx, tx, b, issue, id, tool, create, r)
		if err != nil {
			return nil, err
		}
		event.InternalInfo, err = json.Marshal(ticketDecision{Digest: digest, Result: result})
		if err != nil {
			return nil, err
		}
		return result, enqueueInternalEvent(ctx, tx, event)
	})
}

func (s *Store) applyTicketCommand(ctx context.Context, tx *sql.Tx, b SessionBinding, issue issuepkg.Issue, id, tool string, create CreateTicketRequest, r TicketRequest) (WorkReceipt, internalEvent, error) {
	var t Ticket
	var err error
	var event internalEvent
	var result WorkReceipt
	if tool == "create_ticket" {
		t, err = s.createTicket(ctx, tx, issue, b, create)
	} else {
		t, err = issueTicket(ctx, tx, b, r.TicketID)
		if err == nil {
			err = checkRevision(t.ID, r.ExpectedRevision, t.Revision)
		}
	}
	if err != nil {
		return result, event, err
	}
	if terminal(t.Status) != (tool == "reopen_ticket") {
		return result, event, model.Problem("failed_precondition", "only terminal Tickets may be reopened; reopen before sending work")
	}
	event = ticketEvent(t, id, "", r.Content, r.Refs)
	startSession := t.CurrentSessionBindingID == "" || tool == "reopen_ticket"

	switch tool {
	case "create_ticket":
		event.Kind, event.Content, event.Refs = "ticket_created", markdownText(t.Title), nil
	case "reopen_ticket":
		if err := issuepkg.CancelArchive(ctx, tx, t.CurrentSessionBindingID); err != nil {
			return result, event, err
		}
		t.Status, t.StatusContent = "pending", nil
		event.Kind, event.Content, event.Refs = "ticket_reopened", nil, nil
	case "send_to_ticket":
		if t.CurrentSessionBindingID != "" {
			binding, err := loadTicketBinding(ctx, tx, t.CurrentSessionBindingID)
			if err != nil {
				return result, event, err
			}
			if binding.State != "pending" && binding.State != "ready" && binding.State != "dormant" {
				reason := "Ticket Session binding is " + binding.State
				if binding.LastError != "" {
					reason += ": " + binding.LastError
				}
				return result, event, model.Problem("failed_precondition", reason)
			}
			startSession = binding.State == "dormant"
			if binding.ReminderEventID != "" {
				if err := supersedeInternalEvent(ctx, tx, binding.ReminderEventID); err != nil {
					return result, event, err
				}
				binding.ReminderEventID = ""
				if err := saveBindingBody(ctx, tx, binding); err != nil {
					return result, event, err
				}
			}
		}
		event.Kind = ticketSessionUpdateKind
	case "supplement_ticket":
		event.Kind = contextSupplement
		result.NotificationEventID = id
	case "block_ticket":
		if err := blockTicket(ctx, tx, t); err != nil {
			return result, event, err
		}
		t.Status, t.StatusContent = "blocked", r.Content
		event.Kind = "ticket_blocked"
	case "complete_ticket", "cancel_ticket":
		status := "completed"
		if tool == "cancel_ticket" {
			status = "canceled"
		}
		result.SessionBinding, err = finishTicket(ctx, tx, &t, status, r.Content)
		if err != nil {
			return result, event, err
		}
		event.Kind = "ticket_" + status
	}
	// Creation and reopening each have their own record before any work request.
	if (tool == "create_ticket" || tool == "reopen_ticket") && r.Content != nil {
		event.ID = model.NewID("evt")
		if err := enqueueInternalEvent(ctx, tx, event); err != nil {
			return result, event, err
		}
		event = ticketEvent(t, id, ticketSessionUpdateKind, r.Content, r.Refs)
	}
	if event.Kind == ticketSessionUpdateKind {
		if startSession {
			if err := checkWorkspace(t.Workspace); err != nil {
				return result, event, err
			}
			binding, err := s.createTicketBinding(ctx, tx, t, model.Now(), id)
			if err != nil {
				return result, event, err
			}
			t.CurrentSessionBindingID = binding.ID
			result.SessionBinding = &binding
			event.Kind = ticketSessionStarted
		}
		result.NotificationEventID = id
		t.Status, t.StatusContent = "active", nil
	}
	if !terminal(t.Status) {
		if tool != "create_ticket" || r.Content != nil {
			t.Revision++
		}
		if err := saveTicket(ctx, tx, &t); err != nil {
			return result, event, err
		}
	}
	result.Ticket = t
	return result, event, nil
}

func finishTicket(ctx context.Context, tx *sql.Tx, t *Ticket, status string, content *model.StructuredContent) (*SessionBinding, error) {
	var retired *SessionBinding
	if t.CurrentSessionBindingID != "" {
		binding, err := retireTicketBinding(ctx, tx, *t, model.Now(), status == "canceled")
		if err != nil {
			return nil, err
		}
		retired = &binding
	} else if err := supersedeTicketBindingEvents(ctx, tx, t.ID); err != nil {
		return nil, err
	}
	t.Status, t.StatusContent = status, content
	t.Revision++
	if err := saveTicket(ctx, tx, t); err != nil {
		return nil, err
	}
	return retired, nil
}

func blockTicket(ctx context.Context, tx *sql.Tx, t Ticket) error {
	if t.CurrentSessionBindingID == "" {
		return nil
	}
	b, err := loadTicketBinding(ctx, tx, t.CurrentSessionBindingID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
 WHERE receiver_kind='ticket' AND receiver_id=? AND kind<>? AND delivery_status IN ('pending','dispatching')`, t.ID, contextSupplement); err != nil {
		return storageError()
	}
	b.ReminderEventID = ""
	return saveBindingBody(ctx, tx, b)
}

func workEventCurrent(ctx context.Context, tx *sql.Tx, b SessionBinding, d internalEvent) (bool, error) {
	t, current, err := currentBoundTicket(ctx, tx, b)
	if errorCode(err) == "stale_binding" || errorCode(err) == "not_found" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if d.Kind == replyReminderKind {
		id, err := awaitingDispatch(ctx, tx, current)
		return t.Status == "active" && id != "" && d.ID == current.ReminderEventID && d.ID == model.CreationKey("evt", replyReminderKind, id), err
	}
	return d.Kind == contextSupplement || t.Status == "active", nil
}
