package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestTicketSubmissionReceipt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		result     string
		acceptance runtime.Acceptance
		err        error
		attempt    string
	}{
		{"written", "applied", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "delivered"},
		{"missing result", "", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked"},
		{"retired current", "applied_current_work", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked"},
		{"retired new", "applied_new_work", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked"},
		{"retired best effort", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked"},
		{"not applied", "not_applied", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked"},
		{"native rejection", "applied", runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}, nil, "blocked"},
		{"not sent", "applied", runtime.Acceptance{Sent: runtime.Bool(false)}, nil, "pending"},
		{"no write evidence", "applied", runtime.Acceptance{}, nil, "blocked"},
		{"lost response", "", runtime.Acceptance{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}, "transport_unknown"},
		{"native outcome unknown", "", runtime.Acceptance{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "native_timeout"}, "blocked_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := sessionpkg.ClassifyAttempt(sessionpkg.Attempt{}, tc.acceptance, tc.result, true, tc.err)
			require.Equal(t, tc.attempt, attempt.Status)
		})
	}
}

func TestReminderRejectsStaleCallbacksAndDeduplicatesIdle(t *testing.T) {
	server, _ := startCoreResourceFixture(t)
	ctx := t.Context()
	store := server.store
	_, err := store.database().ExecContext(ctx, `INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES('now','{"id":"mass-i1","status":"active"}','issue','');
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'now','{"id":"mass-i1-t1","issueId":"mass-i1","status":"active","currentSessionBindingId":"current"}','ticket','')`)
	require.NoError(t, err)
	b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", OwnerID: "mass-i1-t1", IssueID: "mass-i1", TicketID: "mass-i1-t1", State: "ready", SessionID: "session", SessionUID: "uid", StartEventID: "B", Generation: 2}
	body, err := json.Marshal(b)
	require.NoError(t, err)
	_, err = store.database().ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES('current','ticket','mass-i1-t1',2,'now','current','{}','ready',?)`, string(body))
	require.NoError(t, err)
	_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('B','ticket_session_started','issue','mass-i1','ticket','mass-i1-t1','now',1,'sent',
 '[{"id":"second","bindingId":"current","sessionId":"session","sessionUid":"uid","outcome":"delivered"}]')`)
	require.NoError(t, err)
	old := b
	old.StartEventID = "A"
	require.NoError(t, store.queueIdleReminder(ctx, old, "B"))
	old = b
	old.SessionUID = "old"
	require.NoError(t, store.queueIdleReminder(ctx, old, "B"))
	require.NoError(t, store.queueIdleReminder(ctx, b, "A"))
	count := func(want int) {
		var got int
		require.NoError(t, store.database().QueryRowContext(ctx, "SELECT count(*) FROM internal_events WHERE kind='reply_reminder'").Scan(&got))
		require.Equal(t, want, got)
	}
	count(0)
	for range 3 {
		require.NoError(t, store.queueIdleReminder(ctx, b, "B"))
	}
	count(1)
	require.False(t, store.writerReleased(ctx, b))
}
