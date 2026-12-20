// Package delivery owns Core outbox and internal-event delivery values.
package delivery

import "github.com/zoumo/mass/superagent/core/pkg/model"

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
