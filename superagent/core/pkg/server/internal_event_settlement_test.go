package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TestInternalEventHandoffDoesNotScheduleDelivery(t *testing.T) {
	server, binding := readyReminderTicket(t)
	_, err := server.store.database().ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES(?,'session_handoff','core','core','ticket',?,?,1,'pending')`,
		handoffEventID(binding), binding.OwnerID, model.Now())
	require.NoError(t, err)
	require.Empty(t, server.store.eventCandidates(t.Context(), 0, reconciliationPageSize, 1, allEventSequences))
	_, err = server.store.database().ExecContext(t.Context(), `UPDATE internal_events
 SET delivery_status='dispatching',attempts='[{"id":"legacy-attempt"}]' WHERE event_id=?`, handoffEventID(binding))
	require.NoError(t, err)
	require.Empty(t, server.store.eventCandidates(t.Context(), 0, reconciliationPageSize, 1, allEventSequences))
	_, err = server.store.database().ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('actual-work','context_supplement','issue',?,'ticket',?,?,1,'pending')`, binding.IssueID, binding.OwnerID, model.Now())
	require.NoError(t, err)
	candidates := server.store.eventCandidates(t.Context(), 0, reconciliationPageSize, 1, allEventSequences)
	require.Len(t, candidates, 1)
	require.Equal(t, binding.ID, candidates[0].id)
	batch, err := server.store.selectInternalBatch(t.Context(), binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "actual-work", batch.items[0].ID)
	require.NoError(t, server.store.admitInternalBatch(t.Context(), binding, batch, "actual-attempt"))
	require.NoError(t, server.store.finishInternalBatch(t.Context(), batch, sessionpkg.Attempt{ID: "actual-attempt", Status: "delivered"}))
	var legacyStatus, legacyAttempts string
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT delivery_status,attempts FROM internal_events WHERE event_id=?", handoffEventID(binding)).Scan(&legacyStatus, &legacyAttempts))
	require.Equal(t, "dispatching", legacyStatus)
	require.JSONEq(t, `[{"id":"legacy-attempt"}]`, legacyAttempts)
	require.Empty(t, server.store.eventCandidates(t.Context(), 0, reconciliationPageSize, 1, allEventSequences))
	otherTicketID := addBindingOwner(t.Context(), t, server.store.database(), binding.IssueID, "other-ticket")
	_, err = server.store.database().ExecContext(t.Context(), `INSERT INTO session_bindings
 (id,role,owner_id,state,generation,created_at,token,body)
 VALUES('other-binding','ticket',?,'pending',1,?,'other-binding','{}')`, otherTicketID, model.Now())
	require.NoError(t, err)
	page := server.store.eventCandidates(t.Context(), 0, 1, 1, allEventSequences)
	require.Len(t, page, 1)
	require.Equal(t, "other-binding", page[0].id)
}

func TestInternalEventRoundExcludesArrivalsAfterScan(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	ctx := t.Context()
	insert := func(id string, at time.Duration) {
		t.Helper()
		_, err := store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES(?,'context_supplement','issue',?,'ticket',?,?,1,'pending')`, id, binding.IssueID, binding.OwnerID, after(at))
		require.NoError(t, err)
	}
	emptyRound := store.internalEventScanEnd(ctx)
	insert("first", -time.Hour)
	insert("second", -time.Minute)
	round := store.internalEventScanEnd(ctx)
	insert("late", -2*time.Hour)

	require.Empty(t, store.eventCandidates(ctx, 0, reconciliationPageSize, 1, emptyRound))
	require.Len(t, store.eventCandidates(ctx, 0, reconciliationPageSize, 1, round), 1)
	batch, err := store.selectInternalBatch(ctx, binding, round)
	require.NoError(t, err)
	require.Len(t, batch.items, 2)
	require.Equal(t, "first", batch.items[0].ID)
	require.Equal(t, "second", batch.items[1].ID)
	require.Equal(t, "inject", batch.method)
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "first-round"))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "first-round", Status: "delivered"}))

	require.Empty(t, store.eventCandidates(ctx, 0, reconciliationPageSize, 1, round))
	next := store.internalEventScanEnd(ctx)
	require.Len(t, store.eventCandidates(ctx, 0, reconciliationPageSize, 1, next), 1)
	batch, err = store.selectInternalBatch(ctx, binding, next)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "late", batch.items[0].ID)
}

func TestInternalEventRoundKeepsReminderSeparate(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	ctx := t.Context()
	require.NoError(t, store.queueIdleReminder(ctx, binding, binding.StartEventID))
	_, err := store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('context','context_supplement','issue',?,'ticket',?,?,1,'pending')`, binding.IssueID, binding.OwnerID, model.Now())
	require.NoError(t, err)
	batch, err := store.selectInternalBatch(ctx, binding, store.internalEventScanEnd(ctx))
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "context", batch.items[0].ID)
	require.Equal(t, "inject", batch.method)
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "context-attempt"))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "context-attempt", Status: "delivered"}))

	reminder, err := store.selectInternalBatch(ctx, binding, store.internalEventScanEnd(ctx))
	require.NoError(t, err)
	require.Len(t, reminder.items, 1)
	require.Equal(t, replyReminderKind, reminder.items[0].Kind)
	require.Equal(t, "start_or_steer", reminder.method)
}

func TestInternalEventMissingAttemptBacksOffAndFreshInputWakes(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	ctx := t.Context()
	_, err := store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('unknown','context_supplement','issue',?,'ticket',?,?,1,'dispatching','[]')`,
		binding.IssueID, binding.OwnerID, after(-time.Minute))
	require.NoError(t, err)
	due := func() []eventCandidate {
		return store.eventCandidates(ctx, 0, reconciliationPageSize, 1, allEventSequences)
	}
	require.Len(t, due(), 1)
	startedAt := time.Now()
	require.False(t, server.coordinateInternalEvents(ctx, ctx, binding, allEventSequences))
	parked, _, err := store.bindingCredentials(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, "dispatch_attempt_evidence_missing", parked.LastError)
	recheck, err := time.Parse(time.RFC3339Nano, parked.NextAttemptAt)
	require.NoError(t, err)
	require.True(t, recheck.After(startedAt) && recheck.Before(startedAt.Add(5*time.Second)), "recheck at %s", recheck)
	require.Empty(t, due())

	tx, err := store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
		ID: "fresh", Kind: contextSupplement,
		Sender: eventIdentity{Kind: "issue", IssueID: binding.IssueID}, Recipient: eventIdentity{Kind: "ticket", TicketID: binding.OwnerID},
		Content: ticketpkg.Markdown("Independent input"),
	}))
	_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=? WHERE event_id='fresh'", after(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	awake, _, err := store.bindingCredentials(ctx, binding.ID)
	require.NoError(t, err)
	require.Empty(t, awake.NextAttemptAt)
	require.Len(t, due(), 1)
	batch, err := store.selectInternalBatch(ctx, awake, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "fresh", batch.items[0].ID)
	var status, attempts string
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status,attempts FROM internal_events WHERE event_id='unknown'").Scan(&status, &attempts))
	require.Equal(t, "dispatching", status)
	require.JSONEq(t, "[]", attempts)
}

func TestInternalEventSettlementIsPerEvent(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	ctx := t.Context()
	_, err := store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts) VALUES
 ('unknown','ticket_session_update','issue',?1,'ticket',?2,?3,1,'dispatching',
  json_array(json_object('id','old','bindingId',?4,'sessionId',?5,'sessionUid',?6,'inputHash','digest','outcome','transport_unknown','deferredBy','accepted'))),
 ('legacy-pending','context_supplement','issue',?1,'ticket',?2,?3,1,'pending',
  json_array(json_object('id','legacy','bindingId',?4,'sessionId',?5,'sessionUid',?6,'outcome','blocked_unknown'))),
 ('no-attempt','context_supplement','issue',?1,'ticket',?2,?3,1,'dispatching','[]'),
 ('superseded','ticket_session_update','issue',?1,'ticket',?2,?3,1,'superseded','[{"id":"stale","outcome":"transport_unknown"}]'),
 ('safe','context_supplement','issue',?1,'ticket',?2,?3,1,'dispatching','[{"id":"rejected","outcome":"pending","deferredBy":"accepted"}]'),
 ('accepted','ticket_session_update','issue',?1,'ticket',?2,?3,1,'dispatching','[{"id":"lost","outcome":"transport_unknown"},{"id":"received","outcome":"delivered"}]'),
 ('fresh','context_supplement','issue',?1,'ticket',?2,?3,1,'pending','[]')`,
		binding.IssueID, binding.OwnerID, after(-time.Minute), binding.ID, binding.SessionID, binding.SessionUID)
	require.NoError(t, err)

	batch, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.False(t, batch.historyOnly)
	require.Len(t, batch.items, 2)
	require.Equal(t, "safe", batch.items[0].ID)
	require.Equal(t, "fresh", batch.items[1].ID)
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "new"))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "new", Status: "delivered"}))

	recheck, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.True(t, recheck.historyOnly)
	require.Len(t, recheck.items, 1)
	require.Equal(t, "unknown", recheck.items[0].ID)
	recheck.historyOnly = false
	require.Equal(t, "failed_precondition", errorCode(store.admitInternalBatch(ctx, binding, recheck, "not-safe")))

	for _, expected := range []struct{ id, status, outcome string }{
		{"unknown", "dispatching", "transport_unknown"},
		{"legacy-pending", "dispatching", "blocked_unknown"},
		{"no-attempt", "dispatching", ""},
		{"superseded", "superseded", "transport_unknown"},
		{"safe", "sent", "pending"},
		{"accepted", "sent", "transport_unknown"},
		{"fresh", "sent", "delivered"},
	} {
		var status, outcome, deferred string
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT delivery_status,
 coalesce(attempts->>'$[0].outcome',''),coalesce(attempts->>'$[#-1].deferredBy','')
 FROM internal_events WHERE event_id=?`, expected.id).Scan(&status, &outcome, &deferred))
		require.Equal(t, expected.status, status, expected.id)
		require.Equal(t, expected.outcome, outcome, expected.id)
		require.Empty(t, deferred, expected.id)
	}
}

func TestPromptRecoveryDoesNotSettleReopenedBinding(t *testing.T) {
	server, binding := readyReminderTicket(t)
	ctx := t.Context()
	_, err := server.store.database().ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES ('late-receipt','ticket_session_update','issue',?1,'ticket',?2,?3,1,'dispatching',
 json_array(json_object('id','prior-attempt','bindingId',?4,'bindingGeneration',?5,'startEventId','old-work',
 'sessionId',?6,'sessionUid',?7,'outcome','delivered')))`,
		binding.IssueID, binding.OwnerID, model.Now(), binding.ID, binding.Generation, binding.SessionID, binding.SessionUID)
	require.NoError(t, err)
	binding.StartEventID = "new-work"
	tx, err := server.store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, settleParticipantEvents(ctx, tx, binding))
	var status string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT delivery_status FROM internal_events WHERE event_id='late-receipt'`).Scan(&status))
	require.Equal(t, "dispatching", status)
}
