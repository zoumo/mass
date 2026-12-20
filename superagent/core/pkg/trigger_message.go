package core

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/zoumo/mass/superagent/core/pkg/model"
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
	RoutingPolicy   string                `json:"routingPolicy,omitempty" enum:"direct,router" doc:"Declare the Thread policy. Direct sends to all subscribers, falling back to Router when empty. The first explicit declaration wins."`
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

func validTriggerThreadID(id string) bool {
	return id != "" && len(id) <= 2048 && strings.TrimSpace(id) == id && utf8.ValidString(id) &&
		!strings.ContainsFunc(id, unicode.IsControl)
}

func (r SubmitTriggerMessageRequest) prepare(source Source) (Message, []byte, error) {
	m := r.Message
	if m.RoutingPolicy != "" && m.RoutingPolicy != "direct" && m.RoutingPolicy != "router" {
		return Message{}, nil, model.Problem("invalid_argument", "routingPolicy must be direct or router")
	}
	if strings.TrimSpace(m.SourceMessageID) == "" || !validTriggerThreadID(m.ThreadID) {
		return Message{}, nil, model.Problem("invalid_argument", "sourceMessageId and a valid threadId are required")
	}
	if err := (runtime.Input{Content: m.Content}).Validate(); err != nil {
		return Message{}, nil, model.Problem("invalid_argument", err.Error())
	}
	if meta := bytes.TrimSpace(m.Meta); len(meta) != 0 && (meta[0] != '{' || !json.Valid(meta)) {
		return Message{}, nil, model.Problem("invalid_argument", "_meta must be a JSON object")
	}
	target, err := canonicalReplyTarget(r.ReplyTarget)
	if err != nil {
		return Message{}, nil, err
	}
	if r.InReplyToOutboxID != "" && !validTriggerThreadID(r.InReplyToOutboxID) {
		return Message{}, nil, model.Problem("invalid_argument", "inReplyToOutboxId must be a valid identifier")
	}
	message := Message{
		Source:            source.Source,
		routingPolicy:     m.RoutingPolicy,
		AccountID:         source.AccountID,
		SourceMessageID:   m.SourceMessageID,
		ThreadID:          m.ThreadID,
		Content:           m.Content,
		TriggerMeta:       m.Meta,
		ReplyTarget:       target,
		InReplyToOutboxID: r.InReplyToOutboxID,
	}
	m.Meta = nil
	canonical, err := json.Marshal(struct {
		TriggerMessage
		ReplyTarget       json.RawMessage `json:"replyTarget,omitempty"`
		InReplyToOutboxID string          `json:"inReplyToOutboxId,omitempty"`
	}{m, target, r.InReplyToOutboxID})
	if err != nil {
		return Message{}, nil, model.Problem("invalid_argument", "message cannot be encoded")
	}
	return message, canonical, nil
}

const maxReplyTargetBytes = 16 << 10

func canonicalReplyTarget(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxReplyTargetBytes {
		return nil, model.Problem("invalid_argument", "replyTarget exceeds 16 KiB")
	}
	var target map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&target); err != nil || target == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, model.Problem("invalid_argument", "replyTarget must be a JSON object")
	}
	canonical, err := json.Marshal(target)
	if err != nil {
		return nil, model.Problem("invalid_argument", "replyTarget cannot be encoded")
	}
	return canonical, nil
}

func (s *Store) SubmitTriggerMessage(ctx context.Context, source Source, request SubmitTriggerMessageRequest) (model.Receipt, error) {
	if strings.TrimSpace(request.OperationID) == "" {
		return model.Receipt{}, model.Problem("invalid_argument", "operationId is required")
	}
	message, canonical, err := request.prepare(source)
	if err != nil {
		return model.Receipt{}, err
	}
	if strings.HasPrefix(message.ThreadID, scheduledTaskThreadPrefix) {
		return model.Receipt{}, model.Problem("forbidden", "threadId uses the Core scheduled task namespace")
	}
	return s.submitMessage(ctx, source, message, canonical)
}

func (s *Store) submitChannelMessage(ctx context.Context, source Source, body io.Reader) (model.Receipt, error) {
	var raw json.RawMessage
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(&raw); err != nil || !utf8.Valid(raw) {
		return model.Receipt{}, model.Problem("invalid_argument", "invalid submitMessage JSON")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return model.Receipt{}, model.Problem("invalid_argument", "exactly one JSON value is required")
	}
	var request SubmitTriggerMessageRequest
	var wire struct {
		*SubmitTriggerMessageRequest
		Message struct {
			*TriggerMessage
			Content promptwire.Blocks `json:"content"`
		} `json:"message"`
	}
	wire.SubmitTriggerMessageRequest = &request
	wire.Message.TriggerMessage = &request.Message
	if err := decodeStrict(raw, &wire); err != nil {
		return model.Receipt{}, err
	}
	request.Message.Content = wire.Message.Content
	return s.SubmitTriggerMessage(ctx, source, request)
}
