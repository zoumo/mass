package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/zoumo/mass/massd/pkg/resource"
	coreent "github.com/zoumo/mass/superagent/pkg/core/internal/ent"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/issue"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/predicate"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/thread"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/ticket"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/triggermessage"
)

func newCoreEntClient(db *sql.DB) *coreent.Client {
	return coreent.NewClient(coreent.Driver(entsql.OpenDB(dialect.SQLite, db)))
}

// entClientForTx binds generated operations to the same connection as raw SQL.
// The caller owns the transaction outcome and must propagate any Ent write error.
func entClientForTx(tx *sql.Tx) *coreent.Client {
	conn := entsql.NewDriver(dialect.SQLite, entsql.Conn{ExecQuerier: tx})
	return coreent.NewClient(coreent.Driver(entTxDriver{Conn: conn.Conn}))
}

// Ent can request a transaction for a multi-statement operation. The caller's
// transaction already covers those statements and owns the connection lifecycle.
type entTxDriver struct{ entsql.Conn }

func (entTxDriver) Dialect() string { return dialect.SQLite }
func (entTxDriver) Close() error    { return nil }
func (d entTxDriver) Tx(context.Context) (dialect.Tx, error) {
	return dialect.NopTx(d), nil
}

func decodeEntityJSON[T any](body []byte, err error) (T, error) {
	var value T
	if coreent.IsNotFound(err) {
		return value, problem("not_found", "resource not found")
	}
	if err != nil || json.Unmarshal(body, &value) != nil {
		return value, storageError()
	}
	return value, nil
}

func readThreadRecord(ctx context.Context, tx *sql.Tx, id string) (json.RawMessage, error) {
	row, err := entClientForTx(tx).Thread.Query().Where(thread.BusinessIDEQ(id)).Only(ctx)
	if coreent.IsNotFound(err) {
		return nil, problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	var lastMessageAt *string
	if row.LastMessageAt != "" {
		lastMessageAt = &row.LastMessageAt
	}
	raw, err := json.Marshal(struct {
		ID            string          `json:"id"`
		CreatedAt     string          `json:"createdAt"`
		LastMessageAt *string         `json:"lastMessageAt"`
		Subscriptions json.RawMessage `json:"subscriptions"`
	}{row.BusinessID, row.CreatedAt, lastMessageAt, json.RawMessage(row.Subscriptions)})
	if err != nil {
		return nil, storageError()
	}
	return raw, nil
}

func readIssue(ctx context.Context, tx *sql.Tx, id string) (Issue, error) {
	row, err := entClientForTx(tx).Issue.Query().Where(issue.BusinessIDEQ(id)).Select(issue.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[Issue](nil, err)
	}
	return decodeEntityJSON[Issue](row.Body, nil)
}

func saveIssue(ctx context.Context, tx *sql.Tx, value *Issue) error {
	at, err := nextUpdatedAt(ctx, tx, value.CreatedAt)
	if err != nil {
		return err
	}
	value.UpdatedAt = at
	body, err := json.Marshal(value)
	if err != nil {
		return storageError()
	}
	if _, err := tx.ExecContext(ctx, "UPDATE issues SET body=?,updated_at=? WHERE id=?", body, at, value.ID); err != nil {
		return storageError()
	}
	return nil
}

func readTicket(ctx context.Context, tx *sql.Tx, id string, filters ...predicate.Ticket) (Ticket, error) {
	row, err := entClientForTx(tx).Ticket.Query().Where(ticket.BusinessIDEQ(id)).Where(filters...).Select(ticket.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[Ticket](nil, err)
	}
	return decodeEntityJSON[Ticket](row.Body, nil)
}

func readBinding(ctx context.Context, bindings *coreent.SessionBindingClient, filters ...predicate.SessionBinding) (SessionBinding, error) {
	row, err := bindings.Query().Where(filters...).Select(sessionbinding.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[SessionBinding](nil, err)
	}
	return decodeEntityJSON[SessionBinding](row.Body, nil)
}

func readBindingByID(ctx context.Context, tx *sql.Tx, id string) (SessionBinding, error) {
	return readBinding(ctx, entClientForTx(tx).SessionBinding, sessionbinding.BusinessIDEQ(id))
}

func readBindingSpec(ctx context.Context, tx *sql.Tx, id string) (resource.SessionSpec, error) {
	row, err := entClientForTx(tx).SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).Select(sessionbinding.FieldSpec).Only(ctx)
	if err != nil {
		return decodeEntityJSON[resource.SessionSpec](nil, err)
	}
	return decodeEntityJSON[resource.SessionSpec](row.Spec, nil)
}

func (s *Store) bindingCredentials(ctx context.Context, id string) (SessionBinding, resource.SessionSpec, string, error) {
	var binding SessionBinding
	var spec resource.SessionSpec
	row, err := s.entities.SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).
		Select(sessionbinding.FieldBody, sessionbinding.FieldSpec, sessionbinding.FieldToken).Only(ctx)
	if coreent.IsNotFound(err) {
		return binding, spec, "", problem("not_found", "resource not found")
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
	tokens, err := s.entities.SessionBinding.Query().Select(sessionbinding.FieldToken).Strings(ctx)
	if err != nil {
		return nil, err
	}
	cache.snapshot = &bindingRedactionSnapshot{revision: revision, tokens: tokens}
	return tokens, nil
}

func saveBinding(ctx context.Context, tx *sql.Tx, b SessionBinding) error {
	if b.Role == "issue" {
		body, err := issueBindingBody(ctx, tx, b)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_bindings SET state=?2,next_attempt_at=?3,body=?4 WHERE id=?1`,
			b.ID, b.State, b.NextAttemptAt, body); err != nil {
			return storageError()
		}
		return nil
	}
	body, err := json.Marshal(b)
	if err != nil {
		return storageError()
	}
	if err := entClientForTx(tx).SessionBinding.Update().Where(sessionbinding.BusinessIDEQ(b.ID)).
		SetState(b.State).SetNextAttemptAt(b.NextAttemptAt).SetBody(body).Exec(ctx); err != nil {
		return storageError()
	}
	return nil
}

func saveBindingBody(ctx context.Context, tx *sql.Tx, b SessionBinding) error {
	if b.Role == "issue" {
		body, err := issueBindingBody(ctx, tx, b)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=?2 WHERE id=?1`, b.ID, body); err != nil {
			return storageError()
		}
		return nil
	}
	body, err := json.Marshal(b)
	if err != nil {
		return storageError()
	}
	if err := entClientForTx(tx).SessionBinding.Update().Where(sessionbinding.BusinessIDEQ(b.ID)).SetBody(body).Exec(ctx); err != nil {
		return storageError()
	}
	return nil
}

// Issue binding writes start from snapshots taken at different points in the
// resume and rebuild state machine. Keep recovery evidence written by a later
// step unless this snapshot already carries its own value.
func issueBindingBody(ctx context.Context, tx *sql.Tx, b SessionBinding) ([]byte, error) {
	body, err := json.Marshal(b)
	if err != nil {
		return nil, storageError()
	}
	var stored []byte
	err = tx.QueryRowContext(ctx, "SELECT body FROM session_bindings WHERE id=?", b.ID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return body, nil
	}
	if err != nil {
		return nil, storageError()
	}
	if len(stored) == 0 || string(stored) == "null" {
		return body, nil
	}
	var next, previous map[string]json.RawMessage
	if json.Unmarshal(body, &next) != nil || json.Unmarshal(stored, &previous) != nil {
		return nil, storageError()
	}
	for _, key := range []string{"issueOwnerUnknownRetry", "issueOwnerRebuild"} {
		if raw, ok := next[key]; ok && string(raw) != "null" {
			continue
		}
		if raw, ok := previous[key]; ok {
			next[key] = raw
		}
	}
	merged, err := json.Marshal(next)
	if err != nil {
		return nil, storageError()
	}
	return merged, nil
}

func triggerMessageByNativeID(messages *coreent.TriggerMessageClient, source, accountID, nativeID string) *coreent.TriggerMessageQuery {
	return messages.Query().Where(triggermessage.SourceEQ(source), triggermessage.AccountIDEQ(accountID), triggermessage.NativeIDEQ(nativeID))
}

func readTriggerMessage(ctx context.Context, query *coreent.TriggerMessageQuery) (Message, error) {
	row, err := query.Select(triggermessage.FieldBody).Only(ctx)
	if err != nil {
		return decodeEntityJSON[Message](nil, err)
	}
	return decodeEntityJSON[Message](row.Body, nil)
}

func (s *Store) replacePendingBindingSpec(ctx context.Context, id string, spec, body []byte) error {
	return s.entities.SessionBinding.Update().Where(sessionbinding.BusinessIDEQ(id), sessionbinding.StateEQ("pending")).
		SetSpec(spec).SetBody(body).SetNextAttemptAt("").Exec(ctx)
}

func (s *Store) bindingSnapshot(ctx context.Context, id string) (issueOwnerRecheckState, resource.SessionSpec, error) {
	row, err := s.entities.SessionBinding.Query().Where(sessionbinding.BusinessIDEQ(id)).
		Select(sessionbinding.FieldBody, sessionbinding.FieldSpec).Only(ctx)
	if err != nil {
		binding, err := decodeEntityJSON[issueOwnerRecheckState](nil, err)
		return binding, resource.SessionSpec{}, err
	}
	binding, err := decodeEntityJSON[issueOwnerRecheckState](row.Body, nil)
	if err != nil {
		return binding, resource.SessionSpec{}, err
	}
	spec, err := decodeEntityJSON[resource.SessionSpec](row.Spec, nil)
	return binding, spec, err
}

func (s *Store) readyTicketBinding(ctx context.Context, id string) (SessionBinding, error) {
	return readBinding(ctx, s.entities.SessionBinding, sessionbinding.BusinessIDEQ(id), sessionbinding.RoleEQ("ticket"), sessionbinding.StateEQ("ready"))
}
