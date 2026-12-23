package model

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zoumo/mass/internal/promptwire"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// TriggerMessage is the channel input shared by all Trigger adapters.
type TriggerMessage struct {
	RoutingPolicy   string                `json:"routingPolicy,omitempty" enum:"direct,router" doc:"Declare the Thread policy. Direct sends to all subscribers, falling back to Router when empty. The first explicit declaration wins, except that github may upgrade its canonical Issue Threads from router to direct."`
	SourceMessageID string                `json:"sourceMessageId"`
	ThreadID        string                `json:"threadId"`
	Content         []events.ContentBlock `json:"content"`
	Meta            json.RawMessage       `json:"_meta,omitempty"`
}

type SubmitTriggerMessageRequest struct {
	OperationID       string          `json:"operationId"`
	Message           TriggerMessage  `json:"message"`
	ReplyTarget       json.RawMessage `json:"replyTarget,omitempty"`
	InReplyToOutboxID string          `json:"inReplyToOutboxId,omitempty"`
}

func ValidTriggerThreadID(id string) bool {
	return id != "" && len(id) <= 2048 && strings.TrimSpace(id) == id && utf8.ValidString(id) && !strings.ContainsFunc(id, unicode.IsControl)
}

func CanonicalReplyTarget(raw json.RawMessage) (json.RawMessage, error) {
	const maxReplyTargetBytes = 16 << 10
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxReplyTargetBytes {
		return nil, Problem("invalid_argument", "replyTarget exceeds 16 KiB")
	}
	var target map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&target); err != nil || target == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, Problem("invalid_argument", "replyTarget must be a JSON object")
	}
	canonical, err := json.Marshal(target)
	if err != nil {
		return nil, Problem("invalid_argument", "replyTarget cannot be encoded")
	}
	return canonical, nil
}

// Prepare validates and canonicalizes an intake request.
func (r SubmitTriggerMessageRequest) Prepare(source, accountID string) (Message, []byte, error) {
	m := r.Message
	if m.RoutingPolicy != "" && m.RoutingPolicy != "direct" && m.RoutingPolicy != "router" {
		return Message{}, nil, Problem("invalid_argument", "routingPolicy must be direct or router")
	}
	if strings.TrimSpace(m.SourceMessageID) == "" || !ValidTriggerThreadID(m.ThreadID) {
		return Message{}, nil, Problem("invalid_argument", "sourceMessageId and a valid threadId are required")
	}
	if err := (runtime.Input{Content: m.Content}).Validate(); err != nil {
		return Message{}, nil, Problem("invalid_argument", err.Error())
	}
	if meta := bytes.TrimSpace(m.Meta); len(meta) != 0 && (meta[0] != '{' || !json.Valid(meta)) {
		return Message{}, nil, Problem("invalid_argument", "_meta must be a JSON object")
	}
	target, err := CanonicalReplyTarget(r.ReplyTarget)
	if err != nil {
		return Message{}, nil, err
	}
	if r.InReplyToOutboxID != "" && !ValidTriggerThreadID(r.InReplyToOutboxID) {
		return Message{}, nil, Problem("invalid_argument", "inReplyToOutboxId must be a valid identifier")
	}
	message := Message{Source: source, AccountID: accountID, RoutingPolicy: m.RoutingPolicy, SourceMessageID: m.SourceMessageID, ThreadID: m.ThreadID, Content: m.Content, TriggerMeta: m.Meta, ReplyTarget: target, InReplyToOutboxID: r.InReplyToOutboxID}
	m.Meta = nil
	canonical, err := json.Marshal(struct {
		TriggerMessage
		ReplyTarget       json.RawMessage `json:"replyTarget,omitempty"`
		InReplyToOutboxID string          `json:"inReplyToOutboxId,omitempty"`
	}{m, target, r.InReplyToOutboxID})
	if err != nil {
		return Message{}, nil, Problem("invalid_argument", "message cannot be encoded")
	}
	return message, canonical, nil
}

// DecodeSubmitTriggerMessage decodes one strict wire request while accepting promptwire blocks.
func DecodeSubmitTriggerMessage(raw json.RawMessage, request *SubmitTriggerMessageRequest) error {
	var wire struct {
		*SubmitTriggerMessageRequest
		Message struct {
			*TriggerMessage
			Content promptwire.Blocks `json:"content"`
		} `json:"message"`
	}
	wire.SubmitTriggerMessageRequest = request
	wire.Message.TriggerMessage = &request.Message
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Problem("invalid_argument", "exactly one JSON value is required")
	}
	request.Message.Content = wire.Message.Content
	return nil
}
