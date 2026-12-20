// Package ticket owns Ticket records, mutation requests, replies, references,
// and the binding facts needed to coordinate Ticket Sessions.
package ticket

import (
	"encoding/json"

	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type Ticket struct {
	ID                      string                      `json:"id"`
	IssueID                 string                      `json:"issueId"`
	Title                   string                      `json:"title"`
	Workspace               string                      `json:"workspace"`
	Template                string                      `json:"template"`
	ExecutionProfile        sessionpkg.ExecutionProfile `json:"executionProfile"`
	StatusContent           *model.StructuredContent    `json:"statusContent,omitempty"`
	Status                  string                      `json:"status"`
	Revision                int                         `json:"revision"`
	CurrentSessionBindingID string                      `json:"currentSessionBindingId,omitempty"`
	CreatedAt               string                      `json:"createdAt"`
	UpdatedAt               string                      `json:"updatedAt"`
}

func (t Ticket) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": t.ID, "title": t.Title, "revision": t.Revision, "status": t.Status})
}

const (
	TicketSessionStartedKind = "ticket_session_started"
	TicketSessionUpdateKind  = "ticket_session_update"
	TicketReplyKind          = "ticket_reply"
	UncertainReplyKind       = "ticket_execution_unconfirmed"
	ReplyReminderKind        = "reply_reminder"
	ContextSupplementKind    = "context_supplement"
)

type EventReference struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Inline bool   `json:"inline,omitempty" hidden:"true"`
}

type CreateTicketRequest struct {
	OperationID string                   `json:"operationId"`
	Title       string                   `json:"title"`
	Workspace   string                   `json:"workspace,omitempty"`
	Template    string                   `json:"template"`
	Content     *model.StructuredContent `json:"content,omitempty"`
	Refs        []EventReference         `json:"refs,omitempty"`
}

type TicketRequest struct {
	OperationID      string                   `json:"operationId"`
	TicketID         string                   `json:"ticketId"`
	ExpectedRevision int                      `json:"expectedRevision"`
	Content          *model.StructuredContent `json:"content,omitempty"`
	Refs             []EventReference         `json:"refs,omitempty"`
}

type ReplyIssueRequest struct {
	OperationID string                  `json:"operationId,omitempty"`
	Content     model.StructuredContent `json:"content"`
	Refs        []EventReference        `json:"refs,omitempty"`
}

type ReplyReceipt struct {
	EventID string `json:"event_id"`
}

type WorkReceipt struct {
	Ticket              Ticket                     `json:"ticket"`
	SessionBinding      *sessionpkg.SessionBinding `json:"sessionBinding,omitempty"`
	NotificationEventID string                     `json:"notificationEventId,omitempty"`
}

// Binding is the Ticket-facing session contract. Session owns the complete
// lifecycle object and supplies conversions at the composition boundary.
