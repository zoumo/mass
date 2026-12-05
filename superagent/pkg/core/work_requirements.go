package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
)

type UpdateRequirementsRequest struct {
	OperationID         string `json:"operationId"`
	TicketID            string `json:"ticketId"`
	ExpectedRevision    int    `json:"expectedRevision"`
	Goal                string `json:"goal,omitempty"`
	NotifyTicketSession bool   `json:"notifyTicketSession,omitempty"`
}

func editableTicket(ctx context.Context, tx *sql.Tx, b SessionBinding, id string, expected int) (Ticket, error) {
	if _, err := currentIssue(ctx, tx, b); err != nil {
		return Ticket{}, err
	}
	ticket, err := issueTicket(ctx, tx, b, id)
	if err != nil {
		return ticket, err
	}
	if err := checkRevision(ticket.ID, expected, ticket.Revision); err != nil {
		return ticket, err
	}
	if terminal(ticket.Status) {
		return ticket, problem("failed_precondition", "Ticket must not be terminal")
	}
	return ticket, nil
}

const (
	ticketSessionStarted    = "ticket_session_started"
	ticketSessionUpdateKind = "ticket_session_update"
	reportSubmittedKind     = "report_submitted"
	reportReminderKind      = "report_reminder"
)

type TicketSessionInputRequest struct {
	OperationID      string             `json:"operationId"`
	TicketID         string             `json:"ticketId"`
	ExpectedRevision int                `json:"expectedRevision"`
	Mode             string             `json:"mode"`
	Content          *StructuredContent `json:"content,omitempty"`
	Materials        []Material         `json:"materials,omitempty"`
}

func validateGoal(goal string) error {
	if strings.TrimSpace(goal) == "" {
		return problem("invalid_argument", "goal is required")
	}
	return nil
}

func ticketGoalRef(ticket Ticket) eventReference {
	return eventReference{Kind: "ticket", ID: ticket.ID, GoalRevision: ticket.RequirementsRevision}
}

func updateRequirements(r UpdateRequirementsRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		ticket, err := editableTicket(ctx, tx, b, r.TicketID, r.ExpectedRevision)
		if err != nil {
			return nil, err
		}
		if err := validateGoal(r.Goal); err != nil {
			return nil, err
		}
		if r.Goal != ticket.Requirements {
			ticket.Requirements, ticket.UpdatedAt = r.Goal, now()
			ticket.Revision++
			ticket.RequirementsRevision++
		}
		if !r.NotifyTicketSession {
			if err := saveTicket(ctx, tx, &ticket); err != nil {
				return nil, err
			}
			return WorkReceipt{Ticket: ticket}, nil
		}
		key := creationKey("goal-update", b.ID, r.OperationID)
		id := creationID(key, r)
		if existing, err := existingCreation(ctx, tx, "internal_events", "event_id", key, id); err != nil {
			return nil, err
		} else if existing {
			return WorkReceipt{Ticket: ticket, NotificationEventID: id}, nil
		}
		ticket.LatestRequirementsEventID = id
		if err := saveTicket(ctx, tx, &ticket); err != nil {
			return nil, err
		}
		commitGate("requirements_before_notification")
		return notifyTicketSession(ctx, tx, ticket, ticket.LatestRequirementsEventID, ticketSessionUpdateKind, nil, nil)
	}
}

func ticketSessionInput(r TicketSessionInputRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		if r.Content != nil {
			if err := r.Content.normalize(); err != nil {
				return nil, err
			}
		}
		key := creationKey("evt", b.ID, r.OperationID)
		id := creationID(key, r)
		if existing, err := existingCreation(ctx, tx, "internal_events", "event_id", key, id); err != nil {
			return nil, err
		} else if existing {
			ticket, err := issueTicket(ctx, tx, b, r.TicketID)
			return WorkReceipt{Ticket: ticket, NotificationEventID: id}, err
		}
		ticket, err := editableTicket(ctx, tx, b, r.TicketID, r.ExpectedRevision)
		if err != nil {
			return nil, err
		}
		kind := ticketSessionUpdateKind
		switch r.Mode {
		case "continue":
		case contextSupplement:
			kind = contextSupplement
			if r.Content == nil && len(r.Materials) == 0 {
				return nil, problem("invalid_argument", "context supplement requires content or materials")
			}
		default:
			return nil, problem("invalid_argument", "mode must be continue or context_supplement")
		}
		if err := validateMaterials(ctx, tx, ticket.IssueID, r.Materials); err != nil {
			return nil, err
		}
		if appendMaterials(&ticket, r.Materials) {
			ticket.Revision++
			ticket.UpdatedAt = now()
			if err := saveTicket(ctx, tx, &ticket); err != nil {
				return nil, err
			}
		}
		return notifyTicketSession(ctx, tx, ticket, id, kind, r.Content, r.Materials)
	}
}

func appendMaterials(ticket *Ticket, materials []Material) bool {
	before := len(ticket.Materials)
	for _, material := range materials {
		if !slices.Contains(ticket.Materials, material) {
			ticket.Materials = append(ticket.Materials, material)
		}
	}
	return len(ticket.Materials) != before
}

func canContinueTicket(ticket Ticket) bool {
	return ticket.Status == "active" && len(ticket.Blockers) == 0
}

func notifyTicketSession(ctx context.Context, tx *sql.Tx, ticket Ticket, id, kind string, content *StructuredContent, materials []Material) (WorkReceipt, error) {
	if ticket.CurrentSessionBindingID == "" {
		return WorkReceipt{}, problem("failed_precondition", "Ticket Session update requires a current SessionBinding")
	}
	if kind == ticketSessionUpdateKind && !canContinueTicket(ticket) {
		return WorkReceipt{}, problem("failed_precondition", "Ticket Session continuation requires an active Ticket with all blockers resolved")
	}
	binding, err := loadTicketBinding(ctx, tx, ticket.CurrentSessionBindingID)
	if err != nil {
		return WorkReceipt{}, err
	}
	if binding.State == "revoked" || binding.OwnerID != ticket.ID || binding.IssueID != ticket.IssueID {
		return WorkReceipt{}, problem("failed_precondition", "Ticket Session update requires a current SessionBinding")
	}
	refs := []eventReference{ticketGoalRef(ticket)}
	for _, material := range materials {
		if material.MessageID != "" {
			refs = append(refs, eventReference{Kind: "trigger_message", ID: material.MessageID})
		}
	}
	var body json.RawMessage
	if len(materials) != 0 {
		var err error
		body, err = json.Marshal(struct {
			Materials []Material `json:"materials"`
		}{materials})
		if err != nil {
			return WorkReceipt{}, err
		}
	}
	err = enqueueInternalEvent(ctx, tx, internalEvent{
		ID: id, Kind: kind,
		Sender:    eventIdentity{Kind: "issue", IssueID: ticket.IssueID},
		Recipient: eventIdentity{Kind: "ticket", SessionBindingID: binding.ID},
		Content:   content,
		Body:      body,
		Refs:      refs,
	})
	return WorkReceipt{Ticket: ticket, NotificationEventID: id}, err
}

func workEventCurrent(ctx context.Context, tx *sql.Tx, d internalEvent) (bool, error) {
	switch d.Kind {
	case ticketSessionUpdateKind, reportReminderKind:
	default:
		return true, nil
	}
	binding, err := loadTicketBinding(ctx, tx, d.Recipient.SessionBindingID)
	if err != nil {
		return false, err
	}
	ticket, err := ticketForBinding(ctx, tx, binding)
	if errorCode(err) == "stale_binding" || errorCode(err) == "not_found" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if d.Kind == reportReminderKind {
		return d.ID == binding.ReminderEventID && !ticketHasCurrentReport(ticket), nil
	}
	return canContinueTicket(ticket) && slices.Contains(d.Refs, ticketGoalRef(ticket)), nil
}
