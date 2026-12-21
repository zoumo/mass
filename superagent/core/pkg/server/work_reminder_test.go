package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestCancelsTicketIdleTimerOnlyForLiveStateUpdates(t *testing.T) {
	base := events.EventBase{EventID: uuid.NewString(), Namespace: "default", SessionName: "demo", SessionID: "session", Time: time.Now()}
	state, err := events.NewEvent(base, events.StateUpdate{PreviousState: agent.StateRunning, State: agent.StateIdle}, events.NewSource())
	require.NoError(t, err)
	nativeBase := base
	nativeBase.Native = &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(`{"method":"item/completed"}`)}
	native, err := events.NewEvent(nativeBase, events.NativeEventPayload{Reason: agent.NativeEventConsumed}, events.NewSource())
	require.NoError(t, err)
	replay := state
	replay.Replay = &events.ReplaySource{LoadID: "load"}

	require.True(t, cancelsTicketIdleTimer(state))
	require.False(t, cancelsTicketIdleTimer(native))
	require.False(t, cancelsTicketIdleTimer(replay))
}

func TestTicketWatchIdleReminderTimerCanFireOrCancel(t *testing.T) {
	t.Run("fires once", func(t *testing.T) {
		watch := &ticketWatch{}
		fired := make(chan struct{}, 1)
		require.True(t, watch.startTimer(10*time.Millisecond, func(uint64) { fired <- struct{}{} }))
		select {
		case <-fired:
		case <-time.After(time.Second):
			t.Fatal("idle reminder timer did not fire")
		}
		require.True(t, watch.startTimer(time.Hour, func(uint64) {}))
		watch.cancelTimer()
	})

	t.Run("cancels stale callback", func(t *testing.T) {
		watch := &ticketWatch{}
		fired := make(chan struct{}, 1)
		require.True(t, watch.startTimer(10*time.Millisecond, func(uint64) { fired <- struct{}{} }))
		watch.cancelTimer()
		select {
		case <-fired:
			t.Fatal("canceled idle reminder timer fired")
		case <-time.After(50 * time.Millisecond):
		}
	})
}

func TestTerminalIdleRecheckReleasesWatcherForRecovery(t *testing.T) {
	binding := sessionpkg.SessionBinding{ID: "binding", Namespace: "default", Name: "session", SessionID: "session", SessionUID: "uid"}
	spec := resource.SessionSpec{}
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "session", UID: "uid", Generation: 3},
		Spec:     spec,
		Status:   resource.SessionStatus{SessionID: "session", State: events.Idle, AppliedGeneration: 3},
	}
	watch := &ticketWatch{}
	server := &Server{}
	server.ticketWatches.Store(binding.ID, watch)

	session.Spec.Archived = true
	require.True(t, terminalTicketIdleEligibility(binding, spec, session))
	server.stopTicketWatchIfCurrent(binding.ID, watch, watch.gen)
	_, live := server.ticketWatches.Load(binding.ID)
	require.False(t, live)

	replacement := &ticketWatch{}
	server.ticketWatches.Store(binding.ID, replacement)
	got, live := server.ticketWatches.Load(binding.ID)
	require.True(t, live)
	require.Same(t, replacement, got)
}

func TestTicketWatchCloseCancelsCallbackAfterInitialCheck(t *testing.T) {
	watch := &ticketWatch{}
	started := make(chan struct{})
	continueCallback := make(chan struct{})
	queued := make(chan struct{}, 1)
	require.True(t, watch.startTimer(10*time.Millisecond, func(gen uint64) {
		close(started)
		<-continueCallback
		watch.withCurrent(gen, func() { queued <- struct{}{} })
	}))
	<-started
	watch.close()
	close(continueCallback)
	select {
	case <-queued:
		t.Fatal("closed watcher executed reminder callback")
	case <-time.After(100 * time.Millisecond):
	}
}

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

func TestTicketWatchRearmWhileCallbackFinishes(t *testing.T) {
	w := &ticketWatch{}
	defer w.close()
	started := make(chan uint64)
	release := make(chan struct{})
	defer close(release)
	require.True(t, w.startTimer(0, func(gen uint64) {
		started <- gen
		<-release
	}))
	first := <-started
	require.True(t, w.startTimer(0, func(gen uint64) { started <- gen }))
	require.Greater(t, <-started, first)
}

func TestTicketWatchStaleTerminalCallback(t *testing.T) {
	s := &Server{}
	w := &ticketWatch{}
	defer w.close()
	s.ticketWatches.Store("binding", w)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	require.True(t, w.startTimer(0, func(gen uint64) {
		close(started)
		<-release
		s.stopTicketWatchIfCurrent("binding", w, gen)
		close(done)
	}))
	<-started
	w.cancelTimer()
	require.True(t, w.startTimer(time.Hour, func(uint64) {}))
	close(release)
	<-done
	got, live := s.ticketWatches.Load("binding")
	require.True(t, live)
	require.Same(t, w, got)
	require.NotNil(t, w.timer)
	require.False(t, w.closed)
}
