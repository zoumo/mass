package corefixture

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/pkg/core"
)

type EventParty struct {
	Kind             string `json:"kind"`
	IssueID          string `json:"issue_id,omitempty"`
	SessionBindingID string `json:"session_binding_id,omitempty"`
}

type AttachedMessage struct {
	MessageID  string `json:"messageId"`
	BlockCount int    `json:"blockCount"`
}

type InternalEvent struct {
	ID             string                  `json:"event_id"`
	Kind           string                  `json:"kind"`
	Sender         EventParty              `json:"sender"`
	Recipient      EventParty              `json:"recipient"`
	Content        *core.StructuredContent `json:"content,omitempty"`
	Body           json.RawMessage         `json:"body,omitempty"`
	Refs           []json.RawMessage       `json:"refs,omitempty"`
	Truncated      bool                    `json:"truncated,omitempty"`
	Ticket         json.RawMessage         `json:"ticket,omitempty"`
	Report         json.RawMessage         `json:"report,omitempty"`
	Messages       []json.RawMessage       `json:"messages,omitempty"`
	MessageContent []AttachedMessage       `json:"messageContent,omitempty"`
}

func NewInternalEvent(id, kind string, recipient EventParty) InternalEvent {
	e := InternalEvent{ID: id, Kind: kind, Sender: EventParty{Kind: "core"}, Recipient: recipient}
	e.Body = json.RawMessage(`{"example":"fixture"}`)
	return e
}

func QueueInternal(t *testing.T, p *Process, items ...InternalEvent) {
	t.Helper()
	status, data := Request(t, http.MethodPost, p.Endpoint, "/_test/internal-events", TestProducerToken, items)
	require.Equal(t, http.StatusOK, status, string(data))
}
