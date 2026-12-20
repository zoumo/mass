package core

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/internal/promptwire"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func (s *Store) SubmitTriggerMessage(ctx context.Context, source Source, request model.SubmitTriggerMessageRequest) (model.Receipt, error) {
	if strings.TrimSpace(request.OperationID) == "" {
		return model.Receipt{}, model.Problem("invalid_argument", "operationId is required")
	}
	message, canonical, err := request.Prepare(source.Source, source.AccountID)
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
	var request model.SubmitTriggerMessageRequest
	var wire struct {
		*model.SubmitTriggerMessageRequest
		Message struct {
			*model.TriggerMessage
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
