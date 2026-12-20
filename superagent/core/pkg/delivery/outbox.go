package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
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

func (s *Service) Reply(ctx context.Context, b Binding, req ReplyRequest) (_ json.RawMessage, retErr error) {
	outcome := "queued"
	if s.hooks.StartOperation != nil {
		var finish func(string)
		ctx, finish = s.hooks.StartOperation(ctx, "outbox.enqueue", b.Role)
		defer func() {
			if s.hooks.OperationOutcome != nil {
				finish(s.hooks.OperationOutcome(retErr, outcome))
			}
		}()
	}
	if b.Role != "router" && b.Role != "issue" {
		return nil, model.Problem("forbidden", "only Router and Issue can reply")
	}
	if err := req.Content.Normalize(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.MessageID) == "" || strings.TrimSpace(req.OperationID) == "" {
		return nil, model.Problem("invalid_argument", "messageId and operationId are required")
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}
	author := participant(b.Role, b.OwnerID)
	key := model.CreationKey("outbox", author.Kind+":"+author.id(), req.OperationID)
	id := model.CreationID(key, req)
	var existingID string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM outbox WHERE id GLOB ?", key+"_*").Scan(&existingID); err == nil {
		if existingID != id {
			return nil, model.Problem("conflict", "operationId has different creation parameters")
		}
		var item OutboxItem
		if err := readJSON(ctx, tx, "SELECT "+outboxProjection+" FROM outbox WHERE id=?", &item, id); err != nil {
			return nil, err
		}
		return json.Marshal(item)
	} else if err != sql.ErrNoRows {
		return nil, storageError()
	}
	message, err := replyTarget(ctx, tx, b, req.MessageID)
	if err != nil {
		return nil, err
	}
	if len(message.ReplyTarget) == 0 {
		return nil, model.Problem("failed_precondition", "selected Message has no reply target")
	}
	item := OutboxItem{
		ID: id, MessageID: message.ID, Content: req.Content,
		Status: "pending",
	}
	content, err := json.Marshal(item.Content)
	if err != nil {
		return nil, storageError()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO outbox(id,message_id,author_kind,author_id,content,status) VALUES(?,?,?,?,?,?)`, item.ID, item.MessageID, author.Kind, author.id(), string(content), "pending")
	if err != nil {
		return nil, storageError()
	}
	if err := s.saveTrace(ctx, tx, "outbox", "enqueue", item.ID, 0); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, storageError()
	}
	return json.Marshal(item)
}

func replyTarget(ctx context.Context, tx *sql.Tx, b Binding, id string) (model.Message, error) {
	var message model.Message
	scope, args := "", []any{}
	if b.Role == "issue" {
		scope = " AND id IN (SELECT message_id FROM issue_message_history WHERE issue_id=?)"
		args = []any{b.OwnerID}
	}
	var body []byte
	err := tx.QueryRowContext(ctx, "SELECT body FROM trigger_messages WHERE id=?"+scope, append([]any{id}, args...)...).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		if b.Role == "issue" {
			return message, model.Problem("forbidden", "Message is outside current Issue")
		}
		return message, model.Problem("not_found", "Message does not exist")
	}
	if err != nil || json.Unmarshal(body, &message) != nil {
		return message, storageError()
	}
	return message, nil
}
