package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync/atomic"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/predicate"
	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func decodeEntityJSON[T any](body []byte, err error) (T, error) {
	var value T
	if coreent.IsNotFound(err) {
		return value, model.Problem("not_found", "resource not found")
	}
	if err != nil || json.Unmarshal(body, &value) != nil {
		return value, storageError()
	}
	return value, nil
}

const (
	ticketBindingID  = storage.CurrentWorkBindingID
	ticketProjection = ticketpkg.Projection
)

func readTicket(ctx context.Context, tx *sql.Tx, id string) (ticketpkg.Ticket, error) {
	return ticketpkg.Read(ctx, tx, id)
}

func readBinding(ctx context.Context, bindings *coreent.SessionBindingClient, filters ...predicate.SessionBinding) (sessionpkg.SessionBinding, error) {
	row, err := bindings.Query().Where(filters...).Select(sessionbinding.FieldBody, sessionbinding.FieldBusinessID,
		sessionbinding.FieldRole, sessionbinding.FieldOwnerID, sessionbinding.FieldState,
		sessionbinding.FieldGeneration, sessionbinding.FieldRuntimeRef).Only(ctx)
	if err != nil {
		return decodeEntityJSON[sessionpkg.SessionBinding](nil, err)
	}
	b, err := decodeEntityJSON[sessionpkg.SessionBinding](row.Body, nil)
	if err == nil && (b.ID != row.BusinessID || b.Role != row.Role || b.OwnerID != row.OwnerID || b.State != row.State || b.Generation != row.Generation || b.RuntimeRef != row.RuntimeRef) {
		return sessionpkg.SessionBinding{}, model.Problem("stale_binding", "sessionpkg.SessionBinding identity or state is inconsistent")
	}
	return b, err
}

func readBindingByID(ctx context.Context, tx *sql.Tx, id string) (sessionpkg.SessionBinding, error) {
	return readBinding(ctx, storage.EntClientForTx(tx).SessionBinding, sessionbinding.BusinessIDEQ(id))
}

func (s *Store) bindingCredentials(ctx context.Context, id string) (sessionpkg.SessionBinding, string, error) {
	row, err := s.entClient().SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).
		Select(sessionbinding.FieldBody, sessionbinding.FieldToken).Only(ctx)
	if err != nil {
		b, err := decodeEntityJSON[sessionpkg.SessionBinding](nil, err)
		return b, "", err
	}
	b, err := decodeEntityJSON[sessionpkg.SessionBinding](row.Body, nil)
	return b, row.Token, err
}

func (s *Store) reserveSessionCreation(ctx context.Context, b sessionpkg.SessionBinding) error {
	result, err := s.database().ExecContext(ctx, `UPDATE session_bindings
 SET body=json_set(body,'$.preparationStarted',json('true'),'$.creationDigest',?,'$.identityDigest',?)
 WHERE id=? AND state='pending' AND generation=? AND retired_at IS NULL AND session_uid IS NULL
 AND coalesce(body->>'$.preparationStarted',0)=0 AND body->>'$.configRevision'=?
 AND coalesce(body->>'$.startEventId','')=? AND body->>'$.namespace'=? AND body->>'$.name'=?`,
		b.CreationDigest, b.IdentityDigest, b.ID, b.Generation, b.ConfigRevision, b.StartEventID, b.Namespace, b.Name)
	if err != nil {
		return storageError()
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return model.Problem("stale_binding", "Session preparation changed")
	}
	return nil
}

func (s *Store) setSessionCreationRejected(ctx context.Context, b sessionpkg.SessionBinding, rejected bool) error {
	result, err := s.database().ExecContext(ctx, `UPDATE session_bindings
 SET body=json_set(body,'$.creationRejected',json(CASE WHEN ? THEN 'true' ELSE 'false' END))
 WHERE id=? AND state='pending' AND generation=? AND retired_at IS NULL AND session_uid IS NULL
 AND body->>'$.preparationStarted'=1 AND coalesce(body->>'$.creationRejected',0)=? AND body->>'$.configRevision'=?
 AND coalesce(body->>'$.startEventId','')=? AND body->>'$.creationDigest'=? AND body->>'$.identityDigest'=?`,
		rejected, b.ID, b.Generation, !rejected, b.ConfigRevision, b.StartEventID, b.CreationDigest, b.IdentityDigest)
	if err != nil {
		return storageError()
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return model.Problem("stale_binding", "Session preparation changed")
	}
	return nil
}

type bindingRedactionCache struct {
	revision atomic.Uint64
	closed   atomic.Bool
	readGate chan struct{}
	snapshot *bindingRedactionSnapshot
}

type bindingRedactionSnapshot struct {
	revision uint64
	tokens   []string
}

func (s *Store) bindingTokens(ctx context.Context) ([]string, error) {
	cache := &s.bindingRedaction
	select {
	case cache.readGate <- struct{}{}:
		defer func() { <-cache.readGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if cache.closed.Load() {
		return nil, storageError()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	revision := cache.revision.Load()
	if cache.snapshot != nil && cache.snapshot.revision == revision {
		return cache.snapshot.tokens, nil
	}
	tokens, err := s.entClient().SessionBinding.Query().Select(sessionbinding.FieldToken).Strings(ctx)
	if err != nil {
		return nil, err
	}
	cache.snapshot = &bindingRedactionSnapshot{revision: revision, tokens: tokens}
	return tokens, nil
}

func saveBinding(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
	body, err := json.Marshal(b)
	if err != nil {
		return storageError()
	}
	if err := storage.EntClientForTx(tx).SessionBinding.Update().Where(sessionbinding.BusinessIDEQ(b.ID)).
		SetState(b.State).SetNextAttemptAt(b.NextAttemptAt).SetBody(body).Exec(ctx); err != nil {
		return storageError()
	}
	return nil
}

func saveBindingBody(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
	body, err := json.Marshal(b)
	if err != nil {
		return storageError()
	}
	if err := storage.EntClientForTx(tx).SessionBinding.Update().Where(sessionbinding.BusinessIDEQ(b.ID)).SetBody(body).Exec(ctx); err != nil {
		return storageError()
	}
	return nil
}

func triggerMessageByNativeID(messages *coreent.TriggerMessageClient, source, accountID, nativeID string) *coreent.TriggerMessageQuery {
	return messages.Query().Where(triggermessage.SourceEQ(source), triggermessage.AccountIDEQ(accountID), triggermessage.NativeIDEQ(nativeID))
}

func readTriggerMessage(ctx context.Context, query *coreent.TriggerMessageQuery) (model.Message, error) {
	row, err := query.Select(triggermessage.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[model.Message](nil, err)
	}
	return decodeEntityJSON[model.Message](row.Body, nil)
}

func (s *Store) readyTicketBinding(ctx context.Context, id string) (sessionpkg.SessionBinding, error) {
	return readBinding(ctx, s.entClient().SessionBinding, sessionbinding.BusinessIDEQ(id), sessionbinding.RoleEQ("ticket"), sessionbinding.StateEQ("ready"))
}
