package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
	entticket "github.com/zoumo/mass/superagent/pkg/core/internal/ent/ticket"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/triggermessage"
)

type Report struct {
	ID               string   `json:"id"`
	IssueID          string   `json:"issueId"`
	TicketID         string   `json:"ticketId"`
	SessionBindingID string   `json:"sessionBindingId"`
	Revision         int      `json:"goalRevision,omitempty"`
	Kind             string   `json:"kind"`
	Summary          string   `json:"summary"`
	Details          string   `json:"details,omitempty"`
	Evidence         []string `json:"evidence,omitempty"`
	Questions        []string `json:"questions,omitempty"`
	CreatedAt        string   `json:"createdAt"`
	EventID          string   `json:"eventId"`
	Historical       bool     `json:"historical"`
	Current          bool     `json:"-"`
}

func (i Ticket) findReport(id string) (Report, bool) {
	for _, r := range i.Reports {
		if r.ID == id && r.TicketID == i.ID && r.IssueID == i.IssueID {
			return r, true
		}
	}
	return Report{}, false
}

func (r Report) reference() eventReference {
	return eventReference{Kind: "report", ID: r.ID, TicketID: r.TicketID, GoalRevision: r.Revision}
}

func (r Report) matchesEvent(d internalEvent) bool {
	return (d.Kind == reportSubmittedKind || d.Kind == contextSupplement) &&
		d.ID == r.EventID &&
		d.Sender == (eventIdentity{Kind: "ticket", SessionBindingID: r.SessionBindingID}) &&
		d.Recipient == (eventIdentity{Kind: "issue", IssueID: r.IssueID}) &&
		len(d.Refs) == 1 && d.Refs[0] == r.reference()
}

func reportIsCurrent(report Report, ticket Ticket) bool {
	return !report.Historical && ticket.CurrentSessionBindingID == report.SessionBindingID && ticket.RequirementsRevision == report.Revision
}

var _ AgentPromptView = Report{}

func (r Report) MarshalAgentPromptJSON() ([]byte, error) {
	view := map[string]any{
		"id": r.ID, "ticketId": r.TicketID, "kind": r.Kind, "summary": r.Summary,
		"historical": r.Historical, "current": r.Current,
	}
	if r.Revision != 0 {
		view["goalRevision"] = r.Revision
	}
	if r.Details != "" {
		view["details"] = r.Details
	}
	if len(r.Evidence) != 0 {
		view["evidence"] = r.Evidence
	}
	if len(r.Questions) != 0 {
		view["questions"] = r.Questions
	}
	return json.Marshal(view)
}

type ReportRequest struct {
	OperationID  string   `json:"operationId"`
	Kind         string   `json:"kind"`
	Summary      string   `json:"summary"`
	Details      string   `json:"details,omitempty"`
	Evidence     []string `json:"evidence,omitempty"`
	Questions    []string `json:"questions,omitempty"`
	GoalRevision int      `json:"goalRevision,omitempty"`
}

func loadTicketBinding(ctx context.Context, tx *sql.Tx, id string) (SessionBinding, error) {
	return readBinding(ctx, entClientForTx(tx).SessionBinding, sessionbinding.BusinessIDEQ(id), sessionbinding.RoleEQ("ticket"))
}

func boundTicket(ctx context.Context, tx *sql.Tx, b SessionBinding) (Ticket, error) {
	var ticket Ticket
	if b.Role != "ticket" || b.OwnerID != b.TicketID {
		return ticket, problem("forbidden", "SessionBinding does not own a Ticket")
	}
	return readTicket(ctx, tx, b.OwnerID, entticket.IssueIDEQ(b.IssueID))
}

func ticketForBinding(ctx context.Context, tx *sql.Tx, b SessionBinding) (Ticket, error) {
	ticket, err := boundTicket(ctx, tx, b)
	if err != nil {
		return ticket, err
	}
	if b.State == "revoked" || ticket.CurrentSessionBindingID != b.ID || terminal(ticket.Status) {
		return ticket, problem("stale_binding", "Ticket Session no longer owns the current Ticket")
	}
	return ticket, nil
}

func currentBoundTicket(ctx context.Context, tx *sql.Tx, b SessionBinding) (Ticket, SessionBinding, error) {
	stored, err := loadTicketBinding(ctx, tx, b.ID)
	if err != nil {
		return Ticket{}, stored, err
	}
	if !sameBinding(stored, b) {
		return Ticket{}, stored, problem("stale_binding", "Ticket Session scope changed")
	}
	ticket, err := ticketForBinding(ctx, tx, stored)
	return ticket, stored, err
}

func (s *Store) queryBoundTicket(ctx context.Context, b SessionBinding, tool string, raw []byte) (any, error) {
	if b.Role != "ticket" {
		return nil, problem("forbidden", "only Ticket Session can read its bound Ticket")
	}
	var query struct {
		MessageID string `json:"messageId"`
	}
	if tool == "get_ticket" {
		if err := decodeStrict(raw, &struct{}{}); err != nil {
			return nil, err
		}
	} else {
		if err := decodeStrict(raw, &query); err != nil {
			return nil, err
		}
		if query.MessageID == "" {
			return nil, problem("invalid_argument", "messageId is required")
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	ticket, _, err := currentBoundTicket(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	if tool == "get_ticket" {
		return WorkReceipt{Ticket: ticket}, nil
	}
	if !slices.ContainsFunc(ticket.Materials, func(m Material) bool { return m.MessageID == query.MessageID }) {
		return nil, problem("not_found", "Message is not a material of the bound Ticket")
	}
	messages := entClientForTx(tx).TriggerMessage
	message, err := readTriggerMessage(ctx, messages.Query().Where(triggermessage.BusinessIDEQ(query.MessageID)))
	if err != nil {
		return nil, err
	}
	view, err := message.MarshalAgentPromptJSON()
	return json.RawMessage(view), err
}

func (s *Store) submitTicketReport(ctx context.Context, b SessionBinding, raw []byte) (json.RawMessage, error) {
	if b.Role != "ticket" {
		return nil, problem("forbidden", "only Ticket Session can report")
	}
	var r ReportRequest
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	switch r.Kind {
	case "progress", "ready", "blocked", "failed":
	default:
		return nil, problem("invalid_argument", "invalid Report kind")
	}
	if strings.TrimSpace(r.Summary) == "" || r.GoalRevision < 1 {
		return nil, problem("invalid_argument", "Report summary and a positive goalRevision are required")
	}
	return s.commitWork(ctx, b, "submit_report", r.OperationID, func(ctx context.Context, tx *sql.Tx, binding SessionBinding) (any, error) {
		stored, err := loadTicketBinding(ctx, tx, binding.ID)
		if err != nil {
			return nil, err
		}
		if !sameBinding(stored, binding) {
			return nil, problem("stale_binding", "Ticket Session scope changed")
		}
		historical := stored.State == "revoked"
		var ticket Ticket
		if historical && stored.RetiredGoalRevision != 0 {
			ticket, err = boundTicket(ctx, tx, stored)
		} else {
			ticket, err = ticketForBinding(ctx, tx, stored)
		}
		if err != nil {
			return nil, err
		}
		key := "$." + creationKey("report", stored.ID, r.OperationID)
		digest := creationDigest(r)
		id, err := numberedCreation(ctx, tx, digest, `SELECT json_extract(creation,'$.id'),json_extract(creation,'$.digest')
 FROM (SELECT json_extract(report_creations,?2) AS creation FROM tickets WHERE id=?1)
 WHERE creation IS NOT NULL`, ticket.ID, key)
		if err != nil {
			return nil, err
		}
		if id != "" {
			report, ok := ticket.findReport(id)
			if !ok || report.SessionBindingID != stored.ID || report.Revision != r.GoalRevision {
				return nil, storageError()
			}
			var event internalEvent
			var at string
			row := tx.QueryRowContext(ctx, "SELECT "+internalEventColumns+" FROM internal_events WHERE event_id=?", report.EventID)
			if err := scanInternalEvent(row, &event, &at); err != nil || !report.matchesEvent(event) {
				return nil, storageError()
			}
			return report, nil
		}
		upper := ticket.RequirementsRevision
		if historical {
			upper = stored.RetiredGoalRevision
		}
		if r.GoalRevision < stored.StartGoalRevision || r.GoalRevision > upper {
			return nil, problem("invalid_argument", "goalRevision is outside the SessionBinding's goal revisions")
		}
		report := Report{
			ID: ticket.ID + "-r" + strconv.Itoa(len(ticket.Reports)+1), IssueID: ticket.IssueID, TicketID: ticket.ID, SessionBindingID: stored.ID,
			Revision: r.GoalRevision, Kind: r.Kind, Summary: r.Summary, Details: r.Details,
			Evidence: r.Evidence, Questions: r.Questions, CreatedAt: now(), EventID: newID("evt"), Historical: historical,
		}
		ticket.Reports = append(ticket.Reports, report)
		if err := saveTicketReport(ctx, tx, ticket, key, report.ID, digest); err != nil {
			return nil, err
		}
		if reportIsCurrent(report, ticket) && stored.ReminderEventID != "" {
			if err := supersedeInternalEvent(ctx, tx, stored.ReminderEventID); err != nil {
				return nil, err
			}
		}
		commitGate("report_before_notification")
		kind := reportSubmittedKind
		if !reportIsCurrent(report, ticket) {
			kind = contextSupplement
		}
		err = enqueueInternalEvent(ctx, tx, internalEvent{
			ID: report.EventID, Kind: kind,
			Sender:    eventIdentity{Kind: "ticket", SessionBindingID: stored.ID},
			Recipient: eventIdentity{Kind: "issue", IssueID: ticket.IssueID},
			Refs:      []eventReference{report.reference()},
		})
		return report, err
	})
}

func saveTicketReport(ctx context.Context, tx *sql.Tx, ticket Ticket, key, reportID, digest string) error {
	at, err := nextUpdatedAt(ctx, tx, ticket.CreatedAt)
	if err != nil {
		return err
	}
	ticket.UpdatedAt = at
	body, err := json.Marshal(ticket)
	if err != nil {
		return storageError()
	}
	_, err = tx.ExecContext(ctx, `UPDATE tickets SET body=?5,updated_at=?6,
 report_creations=json_set(report_creations,?2,json_object('id',?3,'digest',?4))
 WHERE id=?1`, ticket.ID, key, reportID, digest, body, at)
	if err != nil {
		return storageError()
	}
	return nil
}
