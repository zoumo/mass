package core

import (
	"encoding/json"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
)

// The store assembles these projections from saved resources and related data.
// They describe the HTTP responses without decoding and re-encoding stored JSON.
type threadReadProjection struct {
	ID            string         `json:"id"`
	CreatedAt     string         `json:"createdAt"`
	LastMessageAt *string        `json:"lastMessageAt" nullable:"true"`
	Subscriptions []Subscription `json:"subscriptions"`
}

type traceReadProjection struct {
	TraceAssociations []traceAssociationProjection `json:"traceAssociations,omitempty"`
}

type traceAssociationProjection struct {
	Phase   string `json:"phase"`
	TraceID string `json:"traceId"`
}

type issueReadProjection struct {
	Issue
	TraceAssociations              []traceAssociationProjection            `json:"traceAssociations,omitempty"`
	Reports                        []reportReadProjection                  `json:"reports,omitempty"`
	LatestRequirementsNotification *internalEventReadProjection            `json:"latestRequirementsNotification,omitempty"`
	LifecycleTraces                map[string][]traceAssociationProjection `json:"lifecycleTraces,omitempty"`
	SessionObservation             *issueSessionObservation                `json:"issueSession,omitempty"`
	TopicTitle                     *string                                 `json:"topicTitle,omitempty" nullable:"true"`
}

// IssueSummary contains current Issue facts for bounded resource reads.
type IssueSummary struct {
	ID                      string `json:"id"`
	TopicID                 string `json:"topicId"`
	Title                   string `json:"title"`
	Goal                    string `json:"goal"`
	GoalRevision            int    `json:"goalRevision"`
	CurrentSessionBindingID string `json:"currentSessionBindingId"`
	Status                  string `json:"status"`
	UpdatedAt               string `json:"updatedAt"`
	Blocked                 bool   `json:"blocked"`
	Completed               bool   `json:"completed"`
}

// issueSyncProjection is the bounded Issue shape used by visibility exporters.
// It omits materials, Report bodies and event history.
type issueSyncProjection struct {
	ID           string             `json:"id"`
	TopicID      string             `json:"topicId"`
	Title        string             `json:"title"`
	Goal         string             `json:"goal,omitempty"`
	Status       string             `json:"status"`
	CreatedAt    string             `json:"createdAt"`
	UpdatedAt    string             `json:"updatedAt"`
	BlockerCount int                `json:"blockerCount"`
	Blockers     []issueSyncBlocker `json:"blockers,omitempty"`
	LatestReport *issueSyncReport   `json:"latestReport,omitempty"`
}

type issueSyncBlocker struct {
	Kind              string `json:"kind"`
	Reason            string `json:"reason"`
	DependencyIssueID string `json:"dependencyIssueId,omitempty"`
}

type issueSyncReport struct {
	Kind      string `json:"kind"`
	CreatedAt string `json:"createdAt"`
	Summary   string `json:"summary,omitempty"`
}

type reportReadProjection struct {
	Report
	TraceAssociations []traceAssociationProjection `json:"traceAssociations,omitempty"`
	Current           bool                         `json:"current"`
}

type bindingReadProjection struct {
	SessionBinding
	traceReadProjection
	Startup             *internalEventReadProjection `json:"startup,omitempty"`
	Reminder            *internalEventReadProjection `json:"reminder,omitempty"`
	ReminderScheduled   bool                         `json:"reminderScheduled,omitempty"`
	ReminderEligibility string                       `json:"reminderEligibility,omitempty"`
}

type internalEventReadProjection struct {
	traceReadProjection
	ID              string           `json:"event_id"`
	Kind            string           `json:"kind"`
	CreatedAt       string           `json:"createdAt"`
	Status          string           `json:"status"`
	SentAt          *string          `json:"sentAt" nullable:"true"`
	Sender          eventIdentity    `json:"sender"`
	Recipient       eventIdentity    `json:"recipient"`
	Refs            []eventReference `json:"refs"`
	Content         json.RawMessage  `json:"content,omitempty"`
	Body            json.RawMessage  `json:"body,omitempty"`
	Revision        *int             `json:"revision,omitempty" nullable:"true"`
	MessageID       *string          `json:"messageId,omitempty" nullable:"true"`
	TopicID         *string          `json:"topicId,omitempty" nullable:"true"`
	TopicTitle      *string          `json:"topicTitle,omitempty" nullable:"true"`
	ReturnedEventID *string          `json:"returnedEventId,omitempty" nullable:"true"`
	Returned        bool             `json:"returned,omitempty"`
	GoalUpdate      bool             `json:"goalUpdate,omitempty"`
}

type topicActivityProjection struct {
	traceReadProjection
	ID               string          `json:"id"`
	Kind             string          `json:"kind"`
	At               string          `json:"at"`
	Actor            *string         `json:"actor,omitempty" nullable:"true"`
	Recipient        string          `json:"recipient,omitempty"`
	TopicID          string          `json:"topicId,omitempty"`
	IssueID          *string         `json:"issueId,omitempty" nullable:"true"`
	MessageID        *string         `json:"messageId,omitempty" nullable:"true"`
	ThreadID         string          `json:"threadId,omitempty"`
	Title            *string         `json:"title,omitempty" nullable:"true"`
	Status           string          `json:"status,omitempty"`
	EventID          *string         `json:"eventId,omitempty" nullable:"true"`
	ReturnedEventID  *string         `json:"returnedEventId,omitempty" nullable:"true"`
	SessionBindingID string          `json:"sessionBindingId,omitempty"`
	ReportID         string          `json:"reportId,omitempty"`
	ReportKind       string          `json:"reportKind,omitempty"`
	Historical       bool            `json:"historical,omitempty"`
	Summary          string          `json:"summary,omitempty"`
	DispatchKind     string          `json:"dispatchKind,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"`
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
