package routing

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func (s *Service) SubmitTriggerMessage(ctx context.Context, source delivery.Source, request model.SubmitTriggerMessageRequest) (model.Receipt, error) {
	if strings.TrimSpace(request.OperationID) == "" {
		return model.Receipt{}, model.Problem("invalid_argument", "operationId is required")
	}
	message, canonical, err := request.Prepare(source.Source, source.AccountID)
	if err != nil {
		return model.Receipt{}, err
	}
	if strings.HasPrefix(message.ThreadID, ScheduledTaskThreadPrefix) {
		return model.Receipt{}, model.Problem("forbidden", "threadId uses the Core scheduled task namespace")
	}
	return s.submitMessage(ctx, source, message, canonical)
}

func (s *Service) SubmitChannelMessage(ctx context.Context, source delivery.Source, body io.Reader) (model.Receipt, error) {
	var raw json.RawMessage
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(&raw); err != nil || !utf8.Valid(raw) {
		return model.Receipt{}, model.Problem("invalid_argument", "invalid submitMessage JSON")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return model.Receipt{}, model.Problem("invalid_argument", "exactly one JSON value is required")
	}
	var request model.SubmitTriggerMessageRequest
	if err := model.DecodeSubmitTriggerMessage(raw, &request); err != nil {
		return model.Receipt{}, err
	}
	return s.SubmitTriggerMessage(ctx, source, request)
}

func (s *Service) MessageReceipt(ctx context.Context, source delivery.Source, nativeID string) (model.Receipt, error) {
	m, err := readTriggerMessage(ctx, triggerMessageByNativeID(s.persistence.Entities().TriggerMessage, source.Source, source.AccountID, nativeID))
	if err != nil {
		return model.Receipt{}, err
	}
	return messageReceipt(m, false), nil
}

func (s *Service) submitMessage(ctx context.Context, source delivery.Source, message model.Message, canonical []byte) (result model.Receipt, retErr error) {
	ctx, finish := s.startOperation(ctx, "message.admit", "")
	defer func() {
		outcome := "accepted"
		if result.Duplicate {
			outcome = "duplicate"
		}
		finish(operationOutcome(s.trace, retErr, outcome))
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return result, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	result, err = s.Admit(ctx, tx, source, message, canonical)
	if err != nil {
		return model.Receipt{}, err
	}
	if err = tx.Commit(); err != nil {
		return model.Receipt{}, storageError()
	}
	if s.trace.TracesEnabled && s.trace.SetMessageID != nil {
		s.trace.SetMessageID(ctx, result.MessageID)
	}
	return result, nil
}

// Admit stores one prepared message in the caller's transaction. Scheduled
// task firing uses this entry point to commit its firing state with the message.
func (s *Service) Admit(ctx context.Context, tx *sql.Tx, source delivery.Source, message model.Message, canonical []byte) (model.Receipt, error) {
	var result model.Receipt
	messages := storage.EntClientForTx(tx).TriggerMessage
	previous, err := messages.Query().Where(
		triggermessage.SourceEQ(source.Source),
		triggermessage.AccountIDEQ(source.AccountID),
		triggermessage.NativeIDEQ(message.SourceMessageID),
	).Select(triggermessage.FieldCanonical, triggermessage.FieldBody).Only(ctx)
	if err == nil {
		if !bytes.Equal(previous.Canonical, canonical) {
			return result, model.Problem("conflict", "sourceMessageId already has different business content")
		}
		stored, err := decodeEntityJSON[model.Message](previous.Body, nil)
		if err != nil {
			return result, err
		}
		return messageReceipt(stored, true), nil
	}
	if !ent.IsNotFound(err) {
		return result, storageError()
	}
	if message.InReplyToOutboxID != "" {
		if err := delivery.ValidateReplyReference(ctx, tx, message); err != nil {
			return result, err
		}
	}

	at := model.Now()
	message.ReceivedAt, message.Acceptance = at, "accepted"
	message.EventID = model.NewID("evt")
	policy, err := UpsertThread(ctx, tx, message.ThreadID, message.Source, message.RoutingPolicy, at, at)
	if err != nil {
		return model.Receipt{}, err
	}
	if message.RoutingPolicy != "" && message.RoutingPolicy != policy {
		message.RoutingPolicyConflict = "declared " + message.RoutingPolicy + ", retained " + policy
	}
	create := messages.Create().SetSource(source.Source).SetAccountID(source.AccountID).
		SetNativeID(message.SourceMessageID).SetThreadID(message.ThreadID).SetAcceptedAt(at).
		SetCanonical(canonical).SetBody([]byte("{}"))
	if activation := message.Scheduled; activation != nil {
		create.SetScheduledTaskID(activation.TaskID).SetScheduledTaskRevision(activation.Revision).
			SetScheduledTrigger(triggermessage.ScheduledTrigger(activation.Method))
		if activation.ScheduledFor != "" {
			create.SetScheduledFor(activation.ScheduledFor)
		}
	}
	row, err := create.Save(ctx)
	if err != nil {
		return model.Receipt{}, storageError()
	}
	stored, err := messages.Query().Where(triggermessage.IDEQ(row.ID)).Select(triggermessage.FieldBusinessID).Only(ctx)
	if err != nil || stored.BusinessID == "" {
		return model.Receipt{}, storageError()
	}
	message.ID = stored.BusinessID
	body, err := json.Marshal(message)
	if err != nil {
		return model.Receipt{}, storageError()
	}
	if err := messages.Update().Where(triggermessage.IDEQ(row.ID)).SetBody(body).Exec(ctx); err != nil {
		return model.Receipt{}, storageError()
	}
	if s.trace.SaveAdmission != nil {
		if err := s.trace.SaveAdmission(ctx, tx, message.ID, 0); err != nil {
			return model.Receipt{}, err
		}
	}
	return messageReceipt(message, false), s.acceptRoute(ctx, tx, message, policy, at)
}

func messageReceipt(message model.Message, duplicate bool) model.Receipt {
	return model.Receipt{
		Status: message.Acceptance, Duplicate: duplicate, MessageID: message.ID,
		ThreadID: message.ThreadID, AcceptedAt: message.ReceivedAt, EventID: message.EventID,
	}
}

func MessageReceipt(message model.Message, duplicate bool) model.Receipt {
	return messageReceipt(message, duplicate)
}

func triggerMessageByNativeID(messages *ent.TriggerMessageClient, source, accountID, nativeID string) *ent.TriggerMessageQuery {
	return messages.Query().Where(triggermessage.SourceEQ(source), triggermessage.AccountIDEQ(accountID), triggermessage.NativeIDEQ(nativeID))
}

func readTriggerMessage(ctx context.Context, query *ent.TriggerMessageQuery) (model.Message, error) {
	row, err := query.Select(triggermessage.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[model.Message](nil, err)
	}
	return decodeEntityJSON[model.Message](row.Body, nil)
}

func decodeEntityJSON[T any](body []byte, err error) (T, error) {
	var value T
	if ent.IsNotFound(err) {
		return value, model.Problem("not_found", "resource not found")
	}
	if err != nil || json.Unmarshal(body, &value) != nil {
		return value, storageError()
	}
	return value, nil
}

func UpsertThread(ctx context.Context, tx *sql.Tx, threadID, source, policy, createdAt, lastMessageAt string) (string, error) {
	var effective string
	err := tx.QueryRowContext(ctx, `INSERT INTO threads(id,source,native_id,routing_policy,created_at,last_message_at)
 VALUES(?,?,?,nullif(?,''),?,?) ON CONFLICT(id) DO UPDATE SET
 source=CASE WHEN threads.source='' THEN excluded.source ELSE threads.source END,
 routing_policy=coalesce(threads.routing_policy,excluded.routing_policy),
 last_message_at=coalesce(nullif(excluded.last_message_at,''),threads.last_message_at)
 RETURNING coalesce(routing_policy,'router')`, threadID, source, threadID, policy, createdAt, lastMessageAt).Scan(&effective)
	if err != nil {
		return "", storageError()
	}
	return effective, nil
}
