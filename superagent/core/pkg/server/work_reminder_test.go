package server

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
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
	binding.IdentityDigest = sessionpkg.SpecDigest(spec, true)
	watch := &ticketWatch{}
	server := &Server{}
	server.ticketWatches.Store(binding.ID, watch)

	session.Spec.Archived = true
	require.True(t, terminalTicketIdleEligibility(binding, session))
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

func TestPromptResumeRequiresDefinitePreDispatchRejection(t *testing.T) {
	rejected := &runtime.OperationError{Code: "conflict", Reason: "session_resume_required"}
	for _, receipt := range []runtime.InputReceipt{
		{Submission: "started"},
		{Result: "applied"},
		{Acceptance: runtime.Acceptance{Sent: new(true)}},
		{Acceptance: runtime.Acceptance{Sent: new(false), NativeAccepted: new(true)}},
		{Acceptance: runtime.Acceptance{NativeRecorded: new(true)}},
	} {
		require.False(t, promptRequiresResume(receipt, rejected))
		require.Equal(t, "blocked_unknown", classifyPromptAttempt(sessionpkg.Attempt{}, receipt, rejected).Status)
	}
	require.True(t, promptRequiresResume(runtime.InputReceipt{}, rejected))
	require.True(t, promptRequiresResume(runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: new(false)}}, rejected))
	require.False(t, promptRequiresResume(runtime.InputReceipt{}, &runtime.OperationError{Code: "conflict"}))
	require.False(t, promptRequiresResume(runtime.InputReceipt{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "session_resume_required"}))
}

func readyReminderTicket(t *testing.T) (*Server, sessionpkg.SessionBinding) {
	t.Helper()
	server, _ := startCoreResourceFixture(t)
	ctx := t.Context()
	store := server.store
	_, err := store.database().ExecContext(ctx, `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue',NULL,'','','active',1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','issue'),
 ('ticket','mass-i1','','','active',1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z','ticket')`)
	require.NoError(t, err)
	b := sessionpkg.SessionBinding{ID: "current", Role: "ticket", OwnerID: "mass-i1-t2", IssueID: "mass-i1", TicketID: "mass-i1-t2", State: "ready", SessionID: "session", SessionUID: "uid", StartEventID: "B", Generation: 2}
	body, err := json.Marshal(b)
	require.NoError(t, err)
	_, err = store.database().ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 VALUES('current','ticket','mass-i1-t2',2,'now','current','ready',?)`, string(body))
	require.NoError(t, err)
	_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('B','ticket_session_started','issue','mass-i1','ticket','mass-i1-t2','now',1,'sent',
 '[{"id":"second","bindingId":"current","sessionId":"session","sessionUid":"uid","outcome":"delivered"}]')`)
	require.NoError(t, err)
	return server, b
}

func TestReminderRejectsStaleCallbacksAndDeduplicatesIdle(t *testing.T) {
	server, b := readyReminderTicket(t)
	ctx := t.Context()
	store := server.store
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
	require.False(t, writerReleased(b))
}

func TestReminderUsesConfirmedDispatchAndExpiresWhenNewWorkArrives(t *testing.T) {
	server, binding := readyReminderTicket(t)
	ctx := t.Context()
	store := server.store
	_, err := store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('unknown','ticket_session_update','issue',?1,'ticket',?2,?3,1,'dispatching',
 json_array(json_object('id','lost','bindingId',?4,'sessionId',?5,'sessionUid',?6,'outcome','transport_unknown')))`,
		binding.IssueID, binding.OwnerID, after(-time.Minute), binding.ID, binding.SessionID, binding.SessionUID)
	require.NoError(t, err)
	require.NoError(t, store.queueIdleReminder(ctx, binding, "B"))
	_, err = store.database().ExecContext(ctx, "UPDATE internal_events SET created_at=? WHERE kind=?", after(-time.Minute), replyReminderKind)
	require.NoError(t, err)
	reminder, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, reminder.items, 1)
	require.Equal(t, replyReminderKind, reminder.items[0].Kind)

	_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('new-work','ticket_session_update','issue',?,'ticket',?,?,1,'pending')`, binding.IssueID, binding.OwnerID, after(-time.Minute))
	require.NoError(t, err)
	require.Equal(t, "stale_binding", errorCode(store.admitInternalBatch(ctx, binding, reminder, "expired")))
	work, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, work.items, 1)
	require.Equal(t, "new-work", work.items[0].ID)
	var status string
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id=?", reminder.items[0].ID).Scan(&status))
	require.Equal(t, "superseded", status)

	_, err = store.database().ExecContext(ctx, "UPDATE internal_events SET delivery_status='superseded' WHERE event_id='new-work'")
	require.NoError(t, err)
	reply := []byte(`{"operationId":"reply-newer","content":{"type":"markdown","data":{"text":"Results for the newer request"}}}`)
	_, err = store.ticket.Reply(ctx, binding, reply)
	require.NoError(t, err)
	tx, err := store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	awaited, err := awaitingDispatch(ctx, tx, binding)
	require.NoError(t, err)
	require.Empty(t, awaited, "a reply to a newer dispatch makes the older reminder stale without settling the newer input")
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='unknown'").Scan(&status))
	require.Equal(t, "dispatching", status)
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

type idleUsageAPI struct {
	transport.API
	broadcast *events.EventBroadcast
	reads     atomic.Int64
}

func (a *idleUsageAPI) SubscribeEvents(resource.SessionRef) (*events.Subscription, error) {
	return a.broadcast.Subscribe()
}

func (a *idleUsageAPI) GetSession(resource.SessionRef) (resource.Session, error) {
	// Model a newly committed context projection between every two snapshots.
	used := a.reads.Add(1)
	return resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "ticket", UID: "uid", Generation: 1, ResourceVersion: strconv.FormatInt(used, 10)},
		Status: resource.SessionStatus{
			SessionID: "session", State: events.Idle, AppliedGeneration: 1,
			ContextUsage: &resource.ContextUsage{
				State: resource.ContextUsageAvailable, Freshness: resource.ContextUsageFresh,
				ObservedAt: time.Now(), UsedTokens: &used,
			},
		},
	}, nil
}

func idleUsageFixture(t *testing.T) (*Server, sessionpkg.SessionBinding, *idleUsageAPI, func() int) {
	t.Helper()
	s, b := readyReminderTicket(t)
	b.Namespace, b.Name = "default", "ticket"
	b.IdentityDigest = sessionpkg.SpecDigest(resource.SessionSpec{}, true)
	broadcast, err := events.NewBroadcast(b.Namespace, b.Name, b.SessionID, 32)
	require.NoError(t, err)
	api := &idleUsageAPI{broadcast: broadcast}
	rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "idle-usage"})
	require.NoError(t, err)
	httpServer := httptest.NewServer(rpc)
	t.Cleanup(func() {
		_ = broadcast.Close()
		rpc.Shutdown()
		httpServer.Close()
	})
	s.config.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/jsonrpc"}
	s.config.IdleReminderDelay = 50 * time.Millisecond
	t.Cleanup(func() {
		s.stopTicketWatch(b.ID)
		s.ticketWatchGroup.Wait()
	})
	count := func() int {
		var n int
		require.NoError(t, s.store.database().QueryRowContext(t.Context(), "SELECT count(*) FROM internal_events WHERE kind='reply_reminder'").Scan(&n))
		return n
	}
	return s, b, api, count
}

func TestTicketIdleReminderSurvivesContextUsageUpdates(t *testing.T) {
	s, b, api, count := idleUsageFixture(t)
	w := s.prepareTicketWatch(t.Context(), b)
	require.NotNil(t, w.sub)
	w.eventID = b.StartEventID
	s.startTicketWatch(t.Context(), b, w, true)
	require.Eventually(t, func() bool {
		return count() == 1 || api.reads.Load() >= 3
	}, 3*time.Second, 5*time.Millisecond)
	require.Equal(t, 1, count(), "expected one reminder at the first recheck, snapshots=%d", api.reads.Load())
	time.Sleep(2 * s.config.IdleReminderDelay)
	require.Equal(t, 1, count())
}

func TestTicketIdleReminderDrainsQueuedStateChanges(t *testing.T) {
	s, b, api, count := idleUsageFixture(t)
	ctx := t.Context()
	w := s.prepareTicketWatch(ctx, b)
	require.NotNil(t, w.sub)
	defer w.close()
	w.eventID = b.StartEventID

	// Pause the only reader. Both snapshots are idle, but the intervening
	// state transitions must veto the first window even among usage updates.
	used := int64(42)
	usage := events.UsageUpdate{Context: &agent.ContextUsagePayload{
		State: agent.ContextUsageAvailable, ObservedAt: time.Now().UTC(), UsedTokens: &used,
	}}
	source := events.NewSource()
	require.False(t, s.checkTicketIdle(ctx, b, w))
	for _, payload := range []events.Payload{
		usage,
		events.StateUpdate{PreviousState: agent.StateIdle, State: agent.StateRunning},
		usage,
		events.StateUpdate{PreviousState: agent.StateRunning, State: agent.StateIdle},
		usage,
	} {
		event, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: b.Namespace, SessionName: b.Name, SessionID: b.SessionID, Time: time.Now().UTC(),
		}, payload, source)
		require.NoError(t, err)
		require.NoError(t, api.broadcast.Publish(event))
	}
	require.Eventually(t, func() bool { return w.sub.Err() != nil }, 3*time.Second, time.Millisecond)
	require.ErrorIs(t, w.sub.Err(), io.EOF)
	require.False(t, s.waitForTicketStateChange(ctx, b, w))
	require.Equal(t, 0, count())

	require.Len(t, s.ticketObservationCandidates(ctx), 1)
	started := time.Now()
	s.resumeTicketObservation(ctx, ctx, b)
	require.Eventually(t, func() bool { return count() == 1 }, 3*time.Second, time.Millisecond)
	require.GreaterOrEqual(t, time.Since(started), s.config.IdleReminderDelay)
	s.ticketWatchGroup.Wait()
	require.Equal(t, 1, count())
}
