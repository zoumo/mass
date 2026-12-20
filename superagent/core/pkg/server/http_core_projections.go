package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"reflect"

	"github.com/danielgtaylor/huma/v2"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

// The store assembles these projections from saved resources and related data.
// They describe the HTTP responses without decoding and re-encoding stored JSON.
type threadReadProjection struct {
	Source        string                 `json:"source"`
	RoutingPolicy string                 `json:"routingPolicy"`
	ID            string                 `json:"id"`
	CreatedAt     string                 `json:"createdAt"`
	LastMessageAt *string                `json:"lastMessageAt" nullable:"true"`
	Subscriptions []routing.Subscription `json:"subscriptions"`
}

type traceAssociationProjection struct {
	Phase   string `json:"phase"`
	TraceID string `json:"traceId"`
}

type ticketReadProjection struct {
	ticketpkg.Ticket
	TraceAssociations  []traceAssociationProjection `json:"traceAssociations,omitempty"`
	SessionObservation *ticketSessionObservation    `json:"ticketSession,omitempty"`
	IssueTitle         *string                      `json:"issueTitle,omitempty" nullable:"true"`
}

// TicketSummary contains current Ticket facts for bounded resource reads.
type TicketSummary struct {
	ID                      string                   `json:"id"`
	IssueID                 string                   `json:"issueId"`
	Title                   string                   `json:"title"`
	StatusContent           *model.StructuredContent `json:"statusContent,omitempty"`
	CurrentSessionBindingID string                   `json:"currentSessionBindingId"`
	Status                  string                   `json:"status"`
	UpdatedAt               string                   `json:"updatedAt"`
	Blocked                 bool                     `json:"blocked"`
	Completed               bool                     `json:"completed"`
}

// ticketSyncProjection is the bounded Ticket shape used by visibility exporters.
type ticketSyncProjection struct {
	ID            string                   `json:"id"`
	IssueID       string                   `json:"issueId"`
	Title         string                   `json:"title"`
	Status        string                   `json:"status"`
	CreatedAt     string                   `json:"createdAt"`
	UpdatedAt     string                   `json:"updatedAt"`
	StatusContent *model.StructuredContent `json:"statusContent,omitempty"`
}

type bindingReadProjection struct {
	sessionpkg.SessionBinding
	TraceAssociations   []traceAssociationProjection `json:"traceAssociations,omitempty"`
	Startup             *internalEventReadProjection `json:"startup,omitempty"`
	Reminder            *internalEventReadProjection `json:"reminder,omitempty"`
	ReminderScheduled   bool                         `json:"reminderScheduled,omitempty"`
	ReminderEligibility string                       `json:"reminderEligibility,omitempty"`
}

type internalEventReadProjection struct {
	SessionBindingID  string                       `json:"sessionBindingId,omitempty"`
	TraceAssociations []traceAssociationProjection `json:"traceAssociations,omitempty"`
	ID                string                       `json:"event_id"`
	Kind              string                       `json:"kind"`
	CreatedAt         string                       `json:"createdAt"`
	Status            *string                      `json:"status" nullable:"true"`
	SentAt            *string                      `json:"sentAt" nullable:"true"`
	Sender            eventIdentity                `json:"sender"`
	Recipient         eventIdentity                `json:"recipient"`
	Refs              []ticketpkg.EventReference   `json:"refs"`
	Content           *model.StructuredContent     `json:"content,omitempty"`
	InternalInfo      string                       `json:"internal_info,omitempty" doc:"Routing reason for trusted diagnostics"`
	Seq               int64                        `json:"seq,omitempty"`
	RequiresDelivery  bool                         `json:"requires_delivery,omitempty"`
	MessageID         *string                      `json:"messageId,omitempty" nullable:"true"`
	IssueID           *string                      `json:"issueId,omitempty" nullable:"true"`
	IssueTitle        *string                      `json:"issueTitle,omitempty" nullable:"true"`
	ReturnedEventID   *string                      `json:"returnedEventId,omitempty" nullable:"true"`
	Returned          bool                         `json:"returned,omitempty"`
}

type issueActivityProjection struct {
	TraceAssociations []traceAssociationProjection `json:"traceAssociations,omitempty"`
	ID                string                       `json:"id"`
	Kind              string                       `json:"kind"`
	At                string                       `json:"at"`
	IssueID           string                       `json:"issueId"`
	TicketID          *string                      `json:"ticketId,omitempty" nullable:"true"`
	MessageID         *string                      `json:"messageId,omitempty" nullable:"true"`
	ThreadID          string                       `json:"threadId,omitempty"`
	Title             *string                      `json:"title,omitempty" nullable:"true"`
	Status            string                       `json:"status,omitempty"`
	EventID           string                       `json:"eventId"`
	ReturnedEventID   *string                      `json:"returnedEventId,omitempty" nullable:"true"`
	SessionBindingID  string                       `json:"sessionBindingId,omitempty"`
	SenderKind        string                       `json:"sender_kind"`
	SenderID          string                       `json:"sender_id"`
	ReceiverKind      string                       `json:"receiver_kind"`
	ReceiverID        string                       `json:"receiver_id"`
	Seq               int64                        `json:"seq"`
	Refs              []ticketpkg.EventReference   `json:"refs"`
	Summary           string                       `json:"summary,omitempty"`
	DispatchKind      string                       `json:"dispatchKind,omitempty"`
	Content           *model.StructuredContent     `json:"content,omitempty"`
}

func (api *httpAPI) projectionSchema(t reflect.Type) *huma.Schema {
	ref := api.schema(t)
	schema := api.huma.OpenAPI().Components.Schemas.SchemaFromRef(ref.Ref)
	schema.AdditionalProperties = true
	if t == reflect.TypeFor[bindingReadProjection]() {
		for _, field := range []string{"startup", "reminder"} {
			schema.Properties[field] = &huma.Schema{AnyOf: []*huma.Schema{schema.Properties[field], {Type: "null"}}}
		}
	}
	return ref
}
