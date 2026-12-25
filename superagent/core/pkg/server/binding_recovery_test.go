package server

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TestBindingRecoveryRestart(t *testing.T) {
	for _, path := range []string{"resume", "replace"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			config := testStoreConfig(t)
			store, err := OpenStore(ctx, config, TelemetryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			restart := func() {
				t.Helper()
				require.NoError(t, store.Close())
				reopened, err := OpenStore(ctx, config, TelemetryOptions{})
				require.NoError(t, err)
				store = reopened
				require.NoError(t, store.resetReadyBindings(ctx))
			}
			tx, err := store.database().BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			var original sessionpkg.SessionBinding
			require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &original))
			original.State = "ready"
			original.SessionID, original.SessionUID = "first", "uid-1"
			require.NoError(t, saveBinding(ctx, tx, original))
			require.NoError(t, tx.Commit())

			enqueue := func(id string) {
				t.Helper()
				tx, err := store.database().BeginTx(ctx, nil)
				require.NoError(t, err)
				defer tx.Rollback()
				require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
					ID: id, Kind: "binding_recovered", Sender: eventIdentity{Kind: "core"},
					Recipient: eventIdentity{Kind: "router"}, InternalInfo: json.RawMessage(`{}`),
				}))
				_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=?", after(-time.Minute))
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
			}
			enqueue("A")
			first, err := store.selectInternalBatch(ctx, original)
			require.NoError(t, err)
			require.Len(t, first.items, 1)
			require.NoError(t, store.admitInternalBatch(ctx, original, first, "attempt-A"))
			// Crash after sending A, before recording its receipt.
			enqueue("B")
			restart()
			current, _, oldToken, err := store.bindingCredentials(ctx, original.ID)
			require.NoError(t, err)
			current.Recovery = &sessionpkg.Recovery{ID: "recover", Status: "observing", SessionID: current.SessionID, SessionUID: current.SessionUID}
			require.NoError(t, store.updateBindingAtRevision(ctx, current, current.Generation))
			competitor := current
			other := *current.Recovery
			other.ID = "competing"
			competitor.Recovery = &other
			require.Equal(t, "stale_binding", errorCode(store.updateBindingAtRevision(ctx, competitor, competitor.Generation)))
			revision := current.Generation
			if path == "replace" {
				release := sessionpkg.BindingClose{Method: "conditional_close", ResourceVersion: "2", At: model.Now()}
				require.NoError(t, store.replaceSession(ctx, current, current.Generation, release))
				require.Equal(t, "stale_binding", errorCode(store.replaceSession(ctx, current, current.Generation, release)))
				retired, _, _, err := store.bindingCredentials(ctx, original.ID)
				require.NoError(t, err)
				require.NotNil(t, retired.Recovery)
				current, _, _, err = store.bindingCredentials(ctx, retired.Recovery.ReplacementSessionBindingID)
				require.NoError(t, err)
				require.Equal(t, retired.Recovery.ReplacementName, current.Name)
				require.Equal(t, original.Generation+1, current.Generation)
				revision = 0 // Fresh Create has no prior Session to resume.
				current.SessionID, current.SessionUID = "second", "uid-2"
				_, err = store.database().ExecContext(ctx, "UPDATE internal_events SET created_at=?", after(-time.Minute))
				require.NoError(t, err)
			}
			current.State = "ready"
			require.NoError(t, store.updateBindingAtRevision(ctx, current, revision))

			next, err := store.selectInternalBatch(ctx, current)
			require.NoError(t, err)
			require.NotEmpty(t, next.items, "new input B lost")
			require.Equal(t, "B", next.items[0].ID, "new input B lost")
			require.NoError(t, store.admitInternalBatch(ctx, current, next, "attempt-B"))
			require.NoError(t, store.finishInternalBatch(ctx, next, sessionpkg.Attempt{ID: "attempt-B", Status: "delivered"}))
			restart()
			saved, _, token, err := store.bindingCredentials(ctx, current.ID)
			require.NoError(t, err)
			require.Equal(t, current.SessionUID, saved.SessionUID)
			require.Equal(t, current.SessionID, saved.SessionID)
			require.Equal(t, "pending", saved.State)
			saved.Recovery = &sessionpkg.Recovery{ID: "restart", Status: "observing", SessionID: saved.SessionID, SessionUID: saved.SessionUID}
			saved.State = "ready"
			require.NoError(t, store.updateBindingAtRevision(ctx, saved, saved.Generation))
			checkCredential := func(token string) error {
				t.Helper()
				b, err := store.authenticateRole(ctx, "Bearer "+token)
				require.NoError(t, err)
				tx, err := store.database().BeginTx(ctx, nil)
				require.NoError(t, err)
				defer tx.Rollback()
				return checkBinding(ctx, tx, b)
			}
			require.NoError(t, checkCredential(token))
			if path == "replace" {
				require.Equal(t, "stale_binding", errorCode(checkCredential(oldToken)), "two authorized generations")
				require.NoError(t, store.finishInternalBatch(ctx, first, sessionpkg.Attempt{ID: "attempt-A", Status: "delivered"}))
			}
			remaining, err := store.selectInternalBatch(ctx, saved)
			require.NoError(t, err)
			var status string
			var attempts []eventAttempt
			read := func(id string) {
				t.Helper()
				var raw string
				require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status,attempts FROM internal_events WHERE event_id=?", id).Scan(&status, &raw))
				attempts = nil
				require.NoError(t, json.Unmarshal([]byte(raw), &attempts))
				require.Len(t, attempts, 1)
			}
			read("B")
			require.Equal(t, "sent", status)
			require.True(t, attempts[0].belongsTo(saved))
			require.Equal(t, "attempt-B", attempts[0].ID)
			read("A")
			require.True(t, attempts[0].belongsTo(original))
			require.Equal(t, "attempt-A", attempts[0].ID)
			if path == "resume" {
				require.Len(t, remaining.items, 1)
				err := store.admitInternalBatch(ctx, saved, remaining, "replay")
				require.Equal(t, "failed_precondition", errorCode(err), "A eligible for implicit replay")
				require.Equal(t, "A", remaining.items[0].ID)
				require.Equal(t, "dispatching", status)
				require.Equal(t, "B", attempts[0].DeferredBy)
				require.Empty(t, attempts[0].Outcome)
			} else {
				require.Empty(t, remaining.items)
				require.Equal(t, "superseded", status)
				require.Equal(t, "delivered", attempts[0].Outcome)
			}
		})
	}
}

func TestBindingIdentityAndLateCreate(t *testing.T) {
	ctx := t.Context()
	cfg := testStoreConfig(t)
	store, err := OpenStore(ctx, cfg, TelemetryOptions{})
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	ticket := ticketpkg.Ticket{ID: "t", IssueID: "i", Workspace: t.TempDir(), ExecutionProfile: ticketProfileFromCore(cfg.Sessions.Issue)}
	b, err := store.createTicketBinding(ctx, tx, ticket, model.Now(), "dispatch-A")
	require.NoError(t, err)
	b.PreparationStarted = true
	require.NoError(t, saveBinding(ctx, tx, b))
	require.NoError(t, tx.Commit())
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET state='ready' WHERE id=?", b.ID)
	require.Error(t, err)
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET token='another' WHERE id=?", b.ID)
	require.Error(t, err)
	ticket.CurrentSessionBindingID = b.ID
	tx, err = store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = retireTicketBinding(ctx, tx, ticket, model.Now(), true)
	require.NoError(t, err)
	_, err = store.createTicketBinding(ctx, tx, ticket, model.Now(), "dispatch-B")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	b.State, b.SessionID, b.SessionUID = "ready", "session", "uid"
	before, _, _, err := store.bindingCredentials(ctx, b.ID)
	require.NoError(t, err)
	for _, mismatch := range []struct {
		name   string
		change func(*sessionpkg.SessionBinding)
	}{
		{"generation", func(binding *sessionpkg.SessionBinding) { binding.Generation++ }},
		{"reserved_name", func(binding *sessionpkg.SessionBinding) { binding.Name = "another" }},
		{"reserved_namespace", func(binding *sessionpkg.SessionBinding) { binding.Namespace = "another" }},
		{"participant_on_current_dispatch", func(binding *sessionpkg.SessionBinding) {
			binding.IssueID, binding.StartEventID = "another", before.StartEventID
		}},
	} {
		t.Run(mismatch.name, func(t *testing.T) {
			other := b
			mismatch.change(&other)
			require.Equal(t, "stale_binding", errorCode(store.updateBinding(ctx, other)))
			unchanged, _, _, err := store.bindingCredentials(ctx, before.ID)
			require.NoError(t, err)
			require.Equal(t, before, unchanged)
		})
	}
	require.Equal(t, "stale_binding", errorCode(store.updateBinding(ctx, b)))
	saved, _, token, err := store.bindingCredentials(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "uid", saved.SessionUID)
	require.Equal(t, "pending", saved.State)
	require.Equal(t, "dispatch-B", saved.StartEventID)
	require.True(t, saved.HandoffPending)
	before.SessionID, before.SessionUID = b.SessionID, b.SessionUID
	require.Equal(t, before, saved)
	other := b
	other.SessionID, other.SessionUID = "another-session", "another-uid"
	require.Equal(t, "stale_binding", errorCode(store.updateBinding(ctx, other)))
	unchanged, _, _, err := store.bindingCredentials(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, saved, unchanged)
	_, err = store.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.sessionUid','other') WHERE id=?`, b.ID)
	require.Error(t, err)
	_, err = store.database().ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 SELECT 'duplicate',role,'other',1,created_at,'duplicate',spec,state,body FROM session_bindings WHERE id=?`, b.ID)
	require.Error(t, err)
	_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('dispatch-A','ticket_session_started','issue','i','ticket','t','now',1,'sent',json_array(json_object('bindingId',?,'sessionId','session','sessionUid','uid'))),
 ('dispatch-B','ticket_session_started','issue','i','ticket','t','now',1,'pending','[]')`, b.ID)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	store, err = OpenStore(ctx, cfg, TelemetryOptions{})
	require.NoError(t, err)
	current, _, currentToken, err := store.bindingCredentials(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, token, currentToken)
	require.True(t, current.HandoffPending)
	require.Equal(t, "pending", current.State)
	var dispatch string
	err = store.database().QueryRowContext(ctx, latestDispatch, current.OwnerID, current.ID, current.SessionID, current.SessionUID, current.StartEventID).Scan(&dispatch)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
