package delivery

import (
	"encoding/json"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"go.opentelemetry.io/otel/trace"
	"time"
)

type ReplyRequest struct {
	OperationID string                  `json:"operationId"`
	Content     model.StructuredContent `json:"content"`
	MessageID   string                  `json:"messageId"`
}
type OutboxItem struct {
	OutboxState
	ID        string                  `json:"id"`
	MessageID string                  `json:"messageId"`
	Content   model.StructuredContent `json:"content"`
}
type OutboxState struct {
	Status  string         `json:"status"`
	Receipt *OutboxReceipt `json:"receipt,omitempty"`
}
type OutboxReceipt struct {
	TaskID    string `json:"taskId,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
	RetryAt   string `json:"retryAt,omitempty"`
	Uncertain bool   `json:"uncertain,omitempty"`
}
type Source struct {
	Source    string
	AccountID string
}
type OutboxCommand struct {
	OutboxID  string      `json:"outboxId"`
	Expected  OutboxState `json:"expected"`
	Outcome   string      `json:"outcome"`
	TaskID    string      `json:"taskId,omitempty"`
	ErrorCode string      `json:"errorCode,omitempty"`
}
type Attempt struct {
	ID             string
	BindingID      string
	SessionID      string
	SessionUID     string
	Method         string
	InputHash      string
	StartedAt      string
	DeferredBy     string `json:"deferredBy,omitempty"`
	Status         string
	ErrorCode      string
	ErrorReason    string
	Acceptance     runtime.Acceptance
	ObservationGap string
}
type Identity struct {
	Kind     string `json:"kind"`
	IssueID  string `json:"issue_id,omitempty"`
	TicketID string `json:"ticket_id,omitempty"`
}
type Reference struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Inline bool   `json:"inline,omitempty"`
}
type Batch struct {
	bindingID           string
	historyOnly         bool
	boundTicketRevision int
	input               runtime.Input
	items               []Event
	queuedAt            time.Time
	method              string
	links               []trace.Link
}

type Event struct {
	ID             string                   `json:"event_id"`
	Kind           string                   `json:"kind"`
	Sender         Identity                 `json:"sender"`
	Recipient      Identity                 `json:"recipient"`
	Content        *model.StructuredContent `json:"content,omitempty"`
	InternalInfo   json.RawMessage          `json:"internal_info,omitempty"`
	Refs           []Reference              `json:"refs,omitempty"`
	deliveryStatus string
	attempts       string
	truncated      bool
	threadID       string
	routing        json.RawMessage
	quotedReply    json.RawMessage
	issue          *IssueFacts
	ticket         *TicketFacts
	messageContent []eventMessageContent
}

func (b Batch) Items() []Event         { return b.items }
func (b Batch) Input() runtime.Input   { return b.input }
func (b Batch) HistoryOnly() bool      { return b.historyOnly }
func (b Batch) Method() string         { return b.method }
func (b Batch) QueuedAt() time.Time    { return b.queuedAt }
func (b Batch) BindingID() string      { return b.bindingID }
func (e Event) DeliveryStatus() string { return e.deliveryStatus }

type EventQuery struct {
	IssueID  string
	TicketID string
	Cursor   string
	Limit    int
}
