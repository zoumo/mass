package corefixture

import (
	"encoding/json"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type EventParty struct {
	Kind     string `json:"kind"`
	IssueID  string `json:"issue_id,omitempty"`
	TicketID string `json:"ticket_id,omitempty"`
}

type AttachedMessage struct {
	MessageID  string `json:"messageId"`
	BlockCount int    `json:"blockCount"`
}

type InternalEvent struct {
	ID             string                   `json:"event_id"`
	Kind           string                   `json:"kind"`
	Sender         EventParty               `json:"sender"`
	Recipient      EventParty               `json:"recipient"`
	Content        *model.StructuredContent `json:"content,omitempty"`
	InternalInfo   json.RawMessage          `json:"internal_info,omitempty"`
	Refs           []json.RawMessage        `json:"refs,omitempty"`
	Truncated      bool                     `json:"truncated,omitempty"`
	Ticket         json.RawMessage          `json:"ticket,omitempty"`
	Messages       []json.RawMessage        `json:"messages,omitempty"`
	MessageContent []AttachedMessage        `json:"messageContent,omitempty"`
}
