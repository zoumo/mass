package core

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestTicketSubmissionReceipt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		result     string
		acceptance runtime.Acceptance
		err        error
		attempt    string
		state      string
	}{
		{"written", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "delivered", "delivered"},
		{"not applied", "not_applied", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked", "unknown"},
		{"native rejection", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}, nil, "blocked", "unknown"},
		{"not sent", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(false)}, nil, "blocked", "unknown"},
		{"no write evidence", "applied_best_effort", runtime.Acceptance{}, nil, "blocked", "unknown"},
		{"lost response", "", runtime.Acceptance{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}, "transport_unknown", "unknown"},
		{"native outcome unknown", "", runtime.Acceptance{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "input_outcome_unknown"}, "blocked_unknown", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := classifyAttempt(Attempt{}, tc.acceptance, tc.result, true, tc.err)
			require.Equal(t, tc.attempt, attempt.Status)
			watch := ticketWatch{evidence: WorkObservation{Provider: "claude"}}
			watch.recordReceipt(attempt, agent.InputResult(tc.result), "")
			require.Equal(t, tc.state, watch.evidence.State)
			require.Nil(t, watch.evidence.End)
		})
	}
}

func TestTicketDeliveredWithoutLiveObservation(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			watch := ticketWatch{evidence: WorkObservation{Provider: provider}}
			watch.recordReceipt(Attempt{Status: "delivered"}, agent.InputAppliedNewWork, "")
			require.Equal(t, "delivered", watch.evidence.State)
			require.Equal(t, "live_subscription_unavailable", watch.evidence.ObservationGap)
			require.False(t, watch.evidence.Continuous)
			require.Nil(t, watch.evidence.End)
		})
	}
}

func TestObservationStaleCallbacksAndLostSession(t *testing.T) {
	server, _ := startCoreResourceFixture(t)
	ctx := t.Context()
	store := server.store
	_, err := store.db.ExecContext(ctx, `INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES('now','{"id":"mass-i1","status":"active"}','issue','');
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'now','{"id":"mass-i1-t1","issueId":"mass-i1","status":"active","currentSessionBindingId":"current"}','ticket','')`)
	require.NoError(t, err)
	o := WorkObservation{SessionBindingID: "current", Generation: 2, SessionID: "session", SessionUID: "uid", WorkEventID: "B", ExecutionEventID: "B", AttemptID: "second", State: "observing", ReplyState: "waiting"}
	b := SessionBinding{ID: "current", Role: "ticket", OwnerID: "mass-i1-t1", IssueID: "mass-i1", TicketID: "mass-i1-t1", State: "ready", SessionID: o.SessionID, SessionUID: o.SessionUID, Generation: o.Generation, WorkObservation: &o}
	body, err := json.Marshal(b)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES('current','ticket','mass-i1-t1',2,'now','current','{}','ready',?)`, string(body))
	require.NoError(t, err)
	for _, change := range []func(*WorkObservation){
		func(old *WorkObservation) { old.SessionUID = "previous" },
		func(old *WorkObservation) { old.Generation-- },
		func(old *WorkObservation) { old.SessionBindingID = "retired" },
		func(old *WorkObservation) { old.WorkEventID = "A" },
		func(old *WorkObservation) { old.AttemptID = "first" },
	} {
		stale := o
		change(&stale)
		stale.State, stale.End = "ended", &WorkEnd{Reason: "idle"}
		require.NoError(t, store.recordTicketObservation(ctx, b, stale))
	}
	saved, err := store.readyTicketBinding(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, &o, saved.WorkObservation)
	b.State, b.LastError = "pending", "session_missing"
	for range 2 {
		require.NoError(t, store.updateBinding(ctx, b))
	}
	var count int
	require.NoError(t, store.db.QueryRowContext(ctx, "SELECT count(*) FROM internal_events").Scan(&count))
	require.Equal(t, 1, count)
	var kind, receiver, state string
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT kind,receiver_id FROM internal_events`).Scan(&kind, &receiver))
	require.Equal(t, uncertainReplyKind, kind)
	require.Equal(t, b.IssueID, receiver)
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT body->>'$.workObservation.replyState' FROM session_bindings WHERE id='current'`).Scan(&state))
	require.Equal(t, "unconfirmed", state)
}
