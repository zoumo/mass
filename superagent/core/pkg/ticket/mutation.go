package ticket

import (
	"context"
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
	ticketSessionStarted    = delivery.TicketSessionStartedKind
	ticketSessionUpdateKind = delivery.TicketSessionUpdateKind
	ticketReplyKind         = delivery.TicketReplyKind
	replyReminderKind       = delivery.ReplyReminderKind
	uncertainReplyKind      = delivery.UncertainReplyKind
)

type ticketDecision struct {
	Digest string      `json:"digest"`
	Result WorkReceipt `json:"result"`
}

func NewEvent(t Ticket, id, kind string, content *model.StructuredContent, refs []EventReference) delivery.Event {
	return delivery.Event{
		ID: id, Kind: kind, Content: content, Refs: deliveryReferences(refs),
		Sender: delivery.Identity{Kind: "issue", IssueID: t.IssueID}, Recipient: delivery.Identity{Kind: "ticket", TicketID: t.ID},
	}
}

func deliveryReferences(refs []EventReference) []delivery.Reference {
	converted := make([]delivery.Reference, 0, len(refs))
	for _, ref := range refs {
		converted = append(converted, delivery.Reference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline})
	}
	return converted
}

func Markdown(text string) *model.StructuredContent {
	data, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		panic(err) // A string-only Markdown payload is always JSON encodable.
	}
	return &model.StructuredContent{Type: "markdown", Data: data}
}

func CanInlineRefs(tool string) bool {
	switch tool {
	case "create_ticket", "reopen_ticket", "send_to_ticket", "supplement_ticket", "reply_issue":
		return true
	}
	return false
}

// Decode presence before collapsing false and omission to the same digest and stored JSON.
func DecodeInput(raw []byte, tool string, dst any) error {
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
			if !CanInlineRefs(tool) || ref.Kind != delivery.MessageRefKind || string(input.Inline) == "null" {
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

func (s *Service) ticketCommand(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (json.RawMessage, error) {
	var create CreateTicketRequest
	var r TicketRequest
	if tool == "create_ticket" {
		if err := DecodeInput(raw, tool, &create); err != nil {
			return nil, err
		}
		r.OperationID, r.Content, r.Refs = create.OperationID, create.Content, create.Refs
	} else if err := DecodeInput(raw, tool, &r); err != nil {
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
	return s.commit(ctx, b, tool, r.OperationID, func(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (any, error) {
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
			s.markTarget(ctx, prior.Result.Ticket.ID)
			return prior.Result, nil
		}
		if errorCode(err) != "not_found" {
			return nil, err
		}
		parentIssue, err := s.currentIssueRecord(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		if parentIssue.SessionBindingID != b.ID {
			return nil, model.Problem("stale_binding", "Issue binding changed")
		}
		if tool == "create_ticket" {
			prior, err := priorTicketCreation(ctx, tx, parentIssue.ID, b, r.OperationID)
			if err != nil {
				return nil, err
			}
			if prior != nil {
				if prior.Digest != digest {
					return nil, model.Problem("conflict", "operationId already used for another Ticket creation")
				}
				s.markTarget(ctx, prior.Result.Ticket.ID)
				return prior.Result, nil
			}
		}
		for _, ref := range r.Refs {
			if err := issue.CheckEvidence(ctx, tx, parentIssue.ID, issue.EventReference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline}); err != nil {
				return nil, err
			}
		}
		result, event, err := s.ApplyCommand(ctx, tx, b, parentIssue, id, tool, create, r)
		if err != nil {
			return nil, err
		}
		event.InternalInfo, err = json.Marshal(ticketDecision{Digest: digest, Result: result})
		if err != nil {
			return nil, err
		}
		if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
			return result, err
		}
		if s.trace.SaveEvent != nil {
			if err := s.trace.SaveEvent(ctx, tx, event.ID, 0); err != nil {
				return result, err
			}
		}
		return result, nil
	})
}

func (s *Service) ApplyCommand(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, issueValue issue.Issue, id, tool string, create CreateTicketRequest, r TicketRequest) (WorkReceipt, delivery.Event, error) {
	var t Ticket
	var err error
	var event delivery.Event
	var result WorkReceipt
	if tool == "create_ticket" {
		t, err = s.createTicket(ctx, tx, issueValue, b, create)
	} else {
		t, err = issueTicket(ctx, tx, b, r.TicketID)
		if err == nil {
			s.markTarget(ctx, t.ID)
		}
		if err == nil {
			err = CheckRevision(t.ID, r.ExpectedRevision, t.Revision)
		}
	}
	if err != nil {
		return result, event, err
	}
	if Terminal(t.Status) != (tool == "reopen_ticket") {
		return result, event, model.Problem("failed_precondition", "only terminal Tickets may be reopened; reopen before sending work")
	}
	event = NewEvent(t, id, "", r.Content, r.Refs)
	startSession := tool == "create_ticket" || tool == "reopen_ticket"

	switch tool {
	case "create_ticket":
		event.Kind, event.Content, event.Refs = "ticket_created", Markdown(t.Title), nil
	case "reopen_ticket":
		if t.CurrentSessionBindingID == "" {
			if s.restoreBinding == nil {
				return result, event, model.Problem("unavailable", "Ticket Session binding contract is not configured")
			}
			binding, err := s.restoreBinding(ctx, tx, t)
			if err != nil {
				return result, event, err
			}
			t.CurrentSessionBindingID = binding.ID
		}
		if s.cancelArchive == nil {
			return result, event, model.Problem("unavailable", "Ticket Session archive contract is not configured")
		}
		if err := s.cancelArchive(ctx, tx, t.CurrentSessionBindingID); err != nil {
			return result, event, err
		}
		t.Status, t.StatusContent = "pending", nil
		event.Kind, event.Content, event.Refs = "ticket_reopened", nil, nil
	case "send_to_ticket":
		if t.CurrentSessionBindingID == "" {
			return result, event, model.Problem("failed_precondition", "Ticket has no current Session binding")
		}
		{
			binding, err := s.loadBinding(ctx, tx, t.CurrentSessionBindingID)
			if err != nil {
				return result, event, err
			}
			if binding.State != "pending" && binding.State != "ready" && binding.State != "dormant" && binding.State != "unassigned" {
				reason := "Ticket Session binding is " + binding.State
				if binding.LastError != "" {
					reason += ": " + binding.LastError
				}
				return result, event, model.Problem("failed_precondition", reason)
			}
			startSession = binding.State == "dormant" || binding.State == "unassigned"
			if binding.ReminderEventID != "" {
				if err := delivery.SupersedeEvent(ctx, tx, binding.ReminderEventID); err != nil {
					return result, event, err
				}
				binding.ReminderEventID = ""
				if err := s.saveBindingBody(ctx, tx, binding); err != nil {
					return result, event, err
				}
			}
		}
		event.Kind = ticketSessionUpdateKind
	case "supplement_ticket":
		event.Kind = delivery.ContextSupplementKind
		result.NotificationEventID = id
	case "block_ticket":
		if err := s.blockTicket(ctx, tx, t); err != nil {
			return result, event, err
		}
		t.Status, t.StatusContent = "blocked", r.Content
		event.Kind = "ticket_blocked"
	case "complete_ticket", "cancel_ticket":
		status := "completed"
		if tool == "cancel_ticket" {
			status = "canceled"
		}
		result.SessionBinding, err = s.Finish(ctx, tx, &t, status, r.Content)
		if err != nil {
			return result, event, err
		}
		event.Kind = "ticket_" + status
	}
	// Creation and reopening each have their own record before any work request.
	if (tool == "create_ticket" || tool == "reopen_ticket") && r.Content != nil {
		event.ID = model.NewID("evt")
		if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
			return result, event, err
		}
		if s.trace.SaveEvent != nil {
			if err := s.trace.SaveEvent(ctx, tx, event.ID, 0); err != nil {
				return result, event, err
			}
		}
		event = NewEvent(t, id, ticketSessionUpdateKind, r.Content, r.Refs)
	}
	if event.Kind == ticketSessionUpdateKind {
		if startSession {
			if err := CheckWorkspace(t.Workspace); err != nil {
				return result, event, err
			}
			if s.startBinding == nil {
				return result, event, model.Problem("unavailable", "Ticket Session binding contract is not configured")
			}
			binding, err := s.startBinding(ctx, tx, t, id)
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
	if !Terminal(t.Status) && (tool != "create_ticket" || r.Content != nil) {
		t.Revision++
		if err := Save(ctx, tx, &t); err != nil {
			return result, event, err
		}
	}
	result.Ticket = t
	return result, event, nil
}

func (s *Service) Finish(ctx context.Context, tx *sql.Tx, t *Ticket, status string, content *model.StructuredContent) (*sessionpkg.SessionBinding, error) {
	var retired *sessionpkg.SessionBinding
	if t.CurrentSessionBindingID != "" {
		binding, err := s.retireBinding(ctx, tx, *t, model.Now(), status == "canceled")
		if err != nil {
			return nil, err
		}
		retired = &binding
		if binding.RetiredAt != "" {
			t.CurrentSessionBindingID = ""
		}
	} else if err := delivery.SupersedeTicketEvents(ctx, tx, t.ID); err != nil {
		return nil, err
	}
	t.Status, t.StatusContent = status, content
	t.Revision++
	if err := Save(ctx, tx, t); err != nil {
		return nil, err
	}
	return retired, nil
}

func (s *Service) blockTicket(ctx context.Context, tx *sql.Tx, t Ticket) error {
	if t.CurrentSessionBindingID == "" {
		return nil
	}
	b, err := s.loadBinding(ctx, tx, t.CurrentSessionBindingID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
	 WHERE receiver_kind='ticket' AND receiver_id=? AND kind<>? AND delivery_status IN ('pending','dispatching')`, t.ID, delivery.ContextSupplementKind); err != nil {
		return storageError()
	}
	b.ReminderEventID = ""
	return s.saveBindingBody(ctx, tx, b)
}
