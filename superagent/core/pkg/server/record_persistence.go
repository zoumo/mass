package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"database/sql"
	"encoding/json"
	"sync/atomic"

	"github.com/zoumo/mass/massd/pkg/resource"
	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/predicate"
	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	"github.com/zoumo/mass/superagent/core/internal/ent/ticket"
	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/model"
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
	ticketBindingID  = `(SELECT id FROM session_bindings WHERE role='ticket' AND owner_id=tickets.id AND retired_at IS NULL)`
	ticketProjection = `json_patch(tickets.body,json_object('currentSessionBindingId',` + ticketBindingID + `))`
)

func readTicket(ctx context.Context, tx *sql.Tx, id string, filters ...predicate.Ticket) (ticketpkg.Ticket, error) {
	row, err := storage.EntClientForTx(tx).Ticket.Query().Where(ticket.BusinessIDEQ(id)).Where(filters...).Select(ticket.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[ticketpkg.Ticket](nil, err)
	}
	value, err := decodeEntityJSON[ticketpkg.Ticket](row.Body, nil)
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT coalesce(`+ticketBindingID+`,'') FROM tickets WHERE id=?`, id).Scan(&value.CurrentSessionBindingID)
	}
	return value, err
}

func readBinding(ctx context.Context, bindings *coreent.SessionBindingClient, filters ...predicate.SessionBinding) (sessionpkg.SessionBinding, error) {
	row, err := bindings.Query().Where(filters...).Select(sessionbinding.FieldBody, sessionbinding.FieldBusinessID,
		sessionbinding.FieldRole, sessionbinding.FieldOwnerID, sessionbinding.FieldState).Only(ctx)
	if err != nil {
		return decodeEntityJSON[sessionpkg.SessionBinding](nil, err)
	}
	b, err := decodeEntityJSON[sessionpkg.SessionBinding](row.Body, nil)
	if err == nil && (b.ID != row.BusinessID || b.Role != row.Role || b.OwnerID != row.OwnerID || b.State != row.State) {
		return sessionpkg.SessionBinding{}, model.Problem("stale_binding", "sessionpkg.SessionBinding identity or state is inconsistent")
	}
	return b, err
}

func readBindingByID(ctx context.Context, tx *sql.Tx, id string) (sessionpkg.SessionBinding, error) {
	return readBinding(ctx, storage.EntClientForTx(tx).SessionBinding, sessionbinding.BusinessIDEQ(id))
}

func readBindingSpec(ctx context.Context, tx *sql.Tx, id string) (resource.SessionSpec, error) {
	row, err := storage.EntClientForTx(tx).SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).Select(sessionbinding.FieldSpec).Only(ctx)
	if err != nil {
		return decodeEntityJSON[resource.SessionSpec](nil, err)
	}
	return decodeEntityJSON[resource.SessionSpec](row.Spec, nil)
}

func (s *Store) bindingCredentials(ctx context.Context, id string) (sessionpkg.SessionBinding, resource.SessionSpec, string, error) {
	var binding sessionpkg.SessionBinding
	var spec resource.SessionSpec
	row, err := s.entClient().SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).
		Select(sessionbinding.FieldBody, sessionbinding.FieldSpec, sessionbinding.FieldToken).Only(ctx)
	if coreent.IsNotFound(err) {
		return binding, spec, "", model.Problem("not_found", "resource not found")
	}
	if err != nil || json.Unmarshal(row.Body, &binding) != nil || json.Unmarshal(row.Spec, &spec) != nil {
		return binding, spec, "", storageError()
	}
	return binding, spec, row.Token, nil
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

func (s *Store) replacePendingBindingSpec(ctx context.Context, id string, spec, body []byte) error {
	return s.entClient().SessionBinding.Update().Where(sessionbinding.BusinessIDEQ(id), sessionbinding.StateEQ("pending")).
		SetSpec(spec).SetBody(body).SetNextAttemptAt("").Exec(ctx)
}

func (s *Store) bindingSnapshot(ctx context.Context, id string) (sessionpkg.SessionBinding, resource.SessionSpec, error) {
	row, err := s.entClient().SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).
		Select(sessionbinding.FieldBody, sessionbinding.FieldSpec).Only(ctx)
	if err != nil {
		binding, err := decodeEntityJSON[sessionpkg.SessionBinding](nil, err)
		return binding, resource.SessionSpec{}, err
	}
	binding, err := decodeEntityJSON[sessionpkg.SessionBinding](row.Body, nil)
	if err != nil {
		return binding, resource.SessionSpec{}, err
	}
	spec, err := decodeEntityJSON[resource.SessionSpec](row.Spec, nil)
	return binding, spec, err
}

func (s *Store) readyTicketBinding(ctx context.Context, id string) (sessionpkg.SessionBinding, error) {
	return readBinding(ctx, s.entClient().SessionBinding, sessionbinding.BusinessIDEQ(id), sessionbinding.RoleEQ("ticket"), sessionbinding.StateEQ("ready"))
}
