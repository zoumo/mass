package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/zoumo/mass/superagent/core/internal/ent/outbox"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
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

func (s *Store) reply(ctx context.Context, b sessionpkg.SessionBinding, req delivery.ReplyRequest) (_ json.RawMessage, retErr error) {
	if b.Role != "router" && b.Role != "issue" {
		return nil, model.Problem("forbidden", "only Router and Issue can reply")
	}
	ctx, finish := s.telemetry.startOperation(ctx, "outbox.enqueue", b.Role)
	outcome := "queued"
	defer func() { finish(operationOutcome(retErr, outcome)) }()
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
	if existing, err := existingCreation(ctx, tx, "outbox", "id", key, id); err != nil {
		return nil, err
	} else if existing {
		outcome = "duplicate"
		var item delivery.OutboxItem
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
		return nil, model.Problem("failed_precondition", "selected Message has no reply target")
	}
	if s.telemetry.tracesEnabled {
		addTraceLinks(ctx, messageAdmission.links(ctx, tx, nil, message.ID, 0))
	}
	item := delivery.OutboxItem{
		ID: id, MessageID: message.ID, Content: req.Content,
		Status: "pending",
	}
	content, err := json.Marshal(item.Content)
	if err != nil {
		return nil, storageError()
	}
	create := storage.EntClientForTx(tx).Outbox.Create().SetID(item.ID).SetMessageID(item.MessageID).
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

func replyTarget(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, id string) (model.Message, error) {
	var message model.Message
	scope, args, err := scopeSQL("messages", &b)
	if err != nil {
		return message, err
	}
	var body []byte
	err = tx.QueryRowContext(ctx, "SELECT body FROM trigger_messages WHERE id=?"+scope, append([]any{id}, args...)...).Scan(&body)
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
