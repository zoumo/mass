package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/outbox"
)

const outboxProjection = `json_patch(json_object('id',outbox.id,'messageId',outbox.message_id,'content',json(outbox.content),'status',outbox.status),
 json_object('receipt',json(outbox.receipt)))`

// json_set preserves null-valued fields in the opaque reply target.
const channelOutboxProjection = `(SELECT CASE WHEN target IS NOT NULL
 THEN json_set(item,'$.replyTarget',json(target)) ELSE item END FROM (
 SELECT json_patch(` + outboxProjection + `,json_object(
  'source',source,'accountId',account_id)) AS item,
  body->'$.replyTarget' AS target FROM trigger_messages WHERE id=outbox.message_id))`

const channelOutboxScope = ` AND EXISTS(SELECT 1 FROM trigger_messages
 WHERE id=outbox.message_id AND source=? AND account_id=?)`

const dwsReplyableMessage = `trigger_messages.source='dws'
 AND json_type(trigger_messages.body,'$.replyTarget')='object'`

const dwsReplyRequired = dwsReplyableMessage + `
 AND NOT EXISTS(SELECT 1 FROM outbox WHERE outbox.message_id=trigger_messages.id)`

type ReplyRequest struct {
	OperationID string            `json:"operationId"`
	Content     StructuredContent `json:"content"`
	MessageID   string            `json:"messageId"`
}

type OutboxItem struct {
	OutboxState
	ID        string            `json:"id"`
	MessageID string            `json:"messageId"`
	Content   StructuredContent `json:"content"`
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

func (s *Store) reply(ctx context.Context, b SessionBinding, req ReplyRequest) (_ json.RawMessage, retErr error) {
	if b.Role != "router" && b.Role != "issue" {
		return nil, problem("forbidden", "only Router and Issue can reply")
	}
	ctx, finish := s.telemetry.startOperation(ctx, "outbox.enqueue", b.Role)
	outcome := "queued"
	defer func() { finish(operationOutcome(retErr, outcome)) }()
	if err := req.Content.normalize(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.MessageID) == "" || strings.TrimSpace(req.OperationID) == "" {
		return nil, problem("invalid_argument", "messageId and operationId are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}
	author := participant(b.Role, b.OwnerID)
	key := creationKey("outbox", author.Kind+":"+author.id(), req.OperationID)
	id := creationID(key, req)
	if existing, err := existingCreation(ctx, tx, "outbox", "id", key, id); err != nil {
		return nil, err
	} else if existing {
		outcome = "duplicate"
		var item OutboxItem
		if err := readJSON(ctx, tx, "SELECT "+outboxProjection+" FROM outbox WHERE id=?", &item, id); err != nil {
			return nil, err
		}
		return json.Marshal(item)
	}
	message, err := replyTarget(ctx, tx, b, req.MessageID)
	if err != nil {
		return nil, err
	}
	if len(message.ReplyTarget) == 0 {
		return nil, problem("failed_precondition", "selected Message has no reply target")
	}
	if s.telemetry.tracesEnabled {
		addTraceLinks(ctx, messageAdmission.links(ctx, tx, nil, message.ID, 0))
	}
	item := OutboxItem{
		ID: id, MessageID: message.ID, Content: req.Content,
		OutboxState: OutboxState{Status: "pending"},
	}
	content, err := json.Marshal(item.Content)
	if err != nil {
		return nil, storageError()
	}
	create := entClientForTx(tx).Outbox.Create().SetID(item.ID).SetMessageID(item.MessageID).
		SetAuthorKind(author.Kind).SetAuthorID(author.id()).
		SetContent(string(content)).SetStatus(outbox.StatusPending)
	if err := create.Exec(ctx); err != nil {
		return nil, storageError()
	}
	if err := outboxEnqueue.save(ctx, tx, item.ID, 0); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, storageError()
	}
	return json.Marshal(item)
}

func replyTarget(ctx context.Context, tx *sql.Tx, b SessionBinding, id string) (Message, error) {
	var message Message
	scope, args, err := scopeSQL("messages", &b)
	if err != nil {
		return message, err
	}
	var body []byte
	err = tx.QueryRowContext(ctx, "SELECT body FROM trigger_messages WHERE id=?"+scope, append([]any{id}, args...)...).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		if b.Role == "issue" {
			return message, problem("forbidden", "Message is outside current Issue")
		}
		return message, problem("not_found", "Message does not exist")
	}
	if err != nil || json.Unmarshal(body, &message) != nil {
		return message, storageError()
	}
	return message, nil
}
