package core

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TestTicketWriterReleaseAfterRetirement(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		receipt  string
		released bool
	}{
		{"complete", false, "pending", true},
		{"cancel", true, "delivered", true},
		{"lost receipt", false, "transport_unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			ticket := ticketpkg.Ticket{ID: "mass-i1-t1", IssueID: "mass-i1", CurrentSessionBindingID: "original"}
			b := sessionpkg.SessionBinding{
				ID: ticket.CurrentSessionBindingID, Role: "ticket", RuntimeType: "claude", OwnerID: ticket.ID,
				TicketID: ticket.ID, IssueID: ticket.IssueID, State: "ready",
				SessionID: "session", SessionUID: "uid", Generation: 1, StartEventID: "start",
			}
			body, err := json.Marshal(b)
			require.NoError(t, err)
			_, err = store.database().ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES(?,?,?,?,'now','original','{}','ready',?)`, b.ID, b.Role, b.OwnerID, b.Generation, string(body))
			require.NoError(t, err)
			first := eventAttempt{ID: "first", BindingID: b.ID, SessionID: b.SessionID, SessionUID: b.SessionUID, Outcome: "delivered"}
			update := first
			update.ID, update.Outcome = "second", ""
			insert := func(id, kind, status string, a eventAttempt) {
				t.Helper()
				attempts, err := json.Marshal([]eventAttempt{a})
				require.NoError(t, err)
				_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES(?,?,'issue',?,'ticket',?,'now',1,?,?)`, id, kind, b.IssueID, b.OwnerID, status, string(attempts))
				require.NoError(t, err)
			}
			insert(b.StartEventID, "ticket_session_started", "sent", first)
			require.True(t, store.writerReleased(ctx, b))
			insert("update", "ticket_session_update", "dispatching", update)
			require.False(t, store.writerReleased(ctx, b))
			tx, err := store.database().BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			retired, err := retireTicketBinding(ctx, tx, ticket, model.Now(), tc.cancel)
			require.NoError(t, err)
			require.NoError(t, tx.Commit())
			var status string
			require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='update'").Scan(&status))
			require.Equal(t, "superseded", status)
			next := sessionpkg.SessionBinding{
				ID: "next", RuntimeType: b.RuntimeType, Role: b.Role, OwnerID: b.OwnerID, Generation: 2,
				SessionID: b.SessionID, SessionUID: b.SessionUID, PreviousSessionBindingID: retired.ID, HandoffPending: true,
			}
			require.False(t, store.writerReleased(ctx, next), "retirement cannot settle an unknown update")
			batch := internalEventBatch{items: []internalEvent{{ID: "update", deliveryStatus: "dispatching"}}}
			require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: update.ID, Status: tc.receipt}))
			require.Equal(t, tc.released, store.writerReleased(ctx, next), "late receipt after retirement")
			if tc.released {
				update.BindingID, update.ID = next.ID, "third"
				insert("reopen", "ticket_session_started", "superseded", update)
				require.False(t, store.writerReleased(ctx, next), "an unobserved generation attempted work")
			}
		})
	}
}

func TestTicketWriterReleaseAfterIdleAndReply(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	previous := sessionpkg.SessionBinding{ID: "retired", Role: "ticket", RuntimeType: "codex", OwnerID: "mass-i1-t1", SessionID: "original", SessionUID: "uid", State: "revoked", Close: &sessionpkg.BindingClose{Method: "session_closed"}}
	_, err = store.database().ExecContext(t.Context(), `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('reply','ticket_reply','ticket',?,'issue','mass-i1','now',1,'sent')`, previous.OwnerID)
	require.NoError(t, err)
	require.False(t, store.writerReleased(t.Context(), previous), "shared writer still has workspace access")
}

func TestIssueWriterReleaseAfterObservedStop(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	binding := sessionpkg.SessionBinding{
		Role: "issue", OwnerID: "mass-i1", SessionID: "original", SessionUID: "uid",
		HandoffPending: true, Stop: &sessionpkg.StopRequest{Status: "observed"},
	}
	for _, runtimeType := range []string{"codex", ""} {
		binding.RuntimeType = runtimeType
		require.False(t, store.writerReleased(t.Context(), binding), "observed stop alone cannot isolate runtime %q", runtimeType)
	}
}

func TestTicketWriterReleaseRequiresMatchingAttempt(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", RuntimeType: "claude", OwnerID: "mass-i1-t1", Generation: 2, SessionID: "session", SessionUID: "uid"}
	_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('update','ticket_session_update','issue','mass-i1','ticket',?,'now',1,'sent',?)`, b.OwnerID, `[
 {"id":"initial","bindingId":"current","sessionId":"session","sessionUid":"uid","outcome":"transport_unknown"},
 {"id":"retry","bindingId":"current","sessionId":"session","sessionUid":"uid","outcome":"delivered"}]`)
	require.NoError(t, err)
	require.False(t, store.writerReleased(ctx, b), "retry did not resolve the earlier attempt")
	_, err = store.database().ExecContext(ctx, `UPDATE internal_events SET attempts=json_set(attempts,'$[0].confirmedBy','history') WHERE event_id='update'`)
	require.NoError(t, err)
	require.True(t, store.writerReleased(ctx, b), "history settled the earlier attempt and the retry ended")
}

func TestTicketWriterReleaseRejectsUnsettledPriorSessionAndGeneration(t *testing.T) {
	t.Run("different session dispatching", func(t *testing.T) {
		ctx := t.Context()
		store, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", RuntimeType: "claude", OwnerID: "mass-i1-t1", Generation: 2, SessionID: "new", SessionUID: "uid"}
		_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts) VALUES
 ('older','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'dispatching','[{"id":"first","bindingId":"old","sessionId":"old","sessionUid":"previous"}]'),
 ('update','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'sent','[{"id":"second","bindingId":"current","sessionId":"new","sessionUid":"uid","outcome":"delivered"}]')`)
		require.NoError(t, err)
		require.False(t, store.writerReleased(ctx, b), "unsettled dispatching on another Session must reject replacement")

		_, err = store.database().ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded' WHERE event_id='older'`)
		require.NoError(t, err)
		require.False(t, store.writerReleased(ctx, b), "superseding leaves the write unsettled")
	})

	t.Run("older generation unsettled write on reused session", func(t *testing.T) {
		ctx := t.Context()
		store, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", RuntimeType: "claude", OwnerID: "mass-i1-t1", Generation: 2, SessionID: "session", SessionUID: "uid"}
		_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts) VALUES
 ('older','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'superseded','[{"id":"first","bindingId":"old","sessionId":"session","sessionUid":"uid","outcome":"transport_unknown"}]'),
 ('update','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'sent','[{"id":"second","bindingId":"current","sessionId":"session","sessionUid":"uid","outcome":"delivered"}]')`)
		require.NoError(t, err)
		require.False(t, store.writerReleased(ctx, b), "superseded older-generation unknown write on the same Session must reject replacement")

		_, err = store.database().ExecContext(ctx, `UPDATE internal_events SET attempts=json_set(attempts,'$[0].confirmedBy','history') WHERE event_id='older'`)
		require.NoError(t, err)
		require.True(t, store.writerReleased(ctx, b), "history confirmation of the older-generation attempt allows release")
	})

	t.Run("older generation dispatching without attempt", func(t *testing.T) {
		ctx := t.Context()
		store, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", RuntimeType: "claude", OwnerID: "mass-i1-t1", Generation: 2, SessionID: "session", SessionUID: "uid"}
		_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts) VALUES
 ('older','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'dispatching','[]'),
 ('update','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'sent','[{"id":"second","bindingId":"current","sessionId":"session","sessionUid":"uid","outcome":"delivered"}]')`)
		require.NoError(t, err)
		require.False(t, store.writerReleased(ctx, b), "ticket-wide dispatching event without attempts must reject replacement")
	})

	t.Run("missing session identity", func(t *testing.T) {
		ctx := t.Context()
		store, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		for _, tc := range []struct {
			name, sessionID, sessionUID string
		}{
			{"missing sessionId", "", "uid"},
			{"missing sessionUid", "session", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", RuntimeType: "claude", OwnerID: "mass-i1-t1", Generation: 1, SessionID: tc.sessionID, SessionUID: tc.sessionUID}
				require.False(t, store.writerReleased(ctx, b))
			})
		}
	})
}
