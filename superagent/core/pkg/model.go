package core

import (
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type Error = model.Error
type Thread = model.Thread
type Receipt = model.Receipt
type Page = model.Page
type StructuredContent = model.StructuredContent

type Message struct {
	Source                string                `json:"source"`
	AccountID             string                `json:"accountId"`
	SourceMessageID       string                `json:"sourceMessageId"`
	Content               []events.ContentBlock `json:"content"`
	TriggerMeta           json.RawMessage       `json:"_meta,omitempty"`
	ReplyTarget           json.RawMessage       `json:"replyTarget,omitempty"`
	InReplyToOutboxID     string                `json:"inReplyToOutboxId,omitempty"`
	ID                    string                `json:"id"`
	ThreadID              string                `json:"threadId"`
	ReceivedAt            string                `json:"receivedAt"`
	Acceptance            string                `json:"acceptance"`
	EventID               string                `json:"eventId,omitempty"`
	RoutingPolicyConflict string                `json:"routingPolicyConflict,omitempty"`
	routingPolicy         string
	scheduled             *scheduledTaskActivation
}

func (m Message) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": m.ID, "source": m.Source, "threadId": m.ThreadID, "content": m.Content})
}

type scheduledTaskActivation struct {
	taskID, issueID, method, scheduledFor string
	revision                              int
}

func problem(code, message string) *Error { return model.Problem(code, message) }
func storageError() *Error {
	return problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}
func newID(prefix string) string { return model.NewID(prefix) }
func now() string                { return model.Now() }

const utcTimestamp = model.UTCTimestamp
