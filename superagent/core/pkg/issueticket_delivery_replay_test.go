package core

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func readyRouterBinding(t *testing.T, store *Store) SessionBinding {
	t.Helper()
	ctx := t.Context()
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var binding SessionBinding
	require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	binding.State = "ready"
	binding.SessionID, binding.SessionUID = "delivery-router", "delivery-router-uid"
	require.NoError(t, saveBinding(ctx, tx, binding))
	require.NoError(t, tx.Commit())
	return binding
}

func outboxDeliveryItems(t *testing.T, store *Store, source Source) []OutboxItem {
	t.Helper()
	page, err := store.listOutboxDelivery(t.Context(), source, "", 50)
	require.NoError(t, err)
	items := make([]OutboxItem, 0, len(page.Items))
	for _, raw := range page.Items {
		var item OutboxItem
		require.NoError(t, json.Unmarshal(raw, &item))
		items = append(items, item)
	}
	return items
}

func outboxItem(t *testing.T, store *Store, source Source, id string) OutboxItem {
	t.Helper()
	raw, err := store.getScoped(t.Context(), "outbox", id, nil, &source)
	require.NoError(t, err)
	var item OutboxItem
	require.NoError(t, json.Unmarshal(raw, &item))
	return item
}

func TestIssueTicketDeliveryOutboxReplay(t *testing.T) {
	ctx := t.Context()
	config := testStoreConfig(t)
	store, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if store != nil {
			_ = store.Close()
		}
	})
	_ = readyRouterBinding(t, store)
	source := Source{Source: "dws", AccountID: "delivery-account"}
	_, err = store.db.ExecContext(ctx, `INSERT INTO threads(id,source,native_id,created_at,last_message_at)
 VALUES('delivery-thread','dws','native-thread','now','now')`)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO trigger_messages(source,account_id,native_id,thread_id,accepted_at,canonical,body)
 VALUES('dws','delivery-account','native-1','delivery-thread','now','{}',
 json_object('content',json_array(json_object('type','text','text','first')),'replyTarget',json('{"messageId":"mass-m1"}'))),
 ('dws','delivery-account','native-2','delivery-thread','now','{}',
 json_object('content',json_array(json_object('type','text','text','second')),'replyTarget',json('{"messageId":"mass-m2"}')))`)
	require.NoError(t, err)

	_, err = store.db.ExecContext(ctx, `INSERT INTO outbox(id,message_id,content,status,author_kind,author_id)
 VALUES('delivery-outbox-1','mass-m1','{"type":"markdown","data":{"text":"first reply"}}','pending','router','router'),
 ('delivery-outbox-2','mass-m2','{"type":"markdown","data":{"text":"second reply"}}','pending','router','router')`)
	require.NoError(t, err)
	first := OutboxItem{ID: "delivery-outbox-1", MessageID: "mass-m1", OutboxState: OutboxState{Status: "pending"}}
	second := OutboxItem{ID: "delivery-outbox-2", MessageID: "mass-m2", OutboxState: OutboxState{Status: "pending"}}
	var rows int

	pulled := outboxDeliveryItems(t, store, source)
	require.Len(t, pulled, 2)
	require.Equal(t, []string{first.ID, second.ID}, []string{pulled[0].ID, pulled[1].ID},
		"outbox pull did not preserve insertion order")

	claimedCommand := OutboxCommand{
		OutboxID: first.ID, Expected: first.OutboxState, Outcome: "pending", TaskID: "task-1",
	}
	claimed, err := store.changeOutbox(ctx, source, claimedCommand)
	require.NoError(t, err)
	require.Equal(t, "pending", claimed.Status)
	require.Equal(t, "task-1", claimed.Receipt.TaskID)
	require.Equal(t, claimed, outboxItem(t, store, source, first.ID), "claimed task was not persisted")

	wrongTask := OutboxCommand{
		OutboxID: first.ID, Expected: claimed.OutboxState, Outcome: "sent", TaskID: "task-2",
	}
	_, err = store.changeOutbox(ctx, source, wrongTask)
	require.Equal(t, "conflict", errorCode(err))

	unknown := OutboxCommand{
		OutboxID: first.ID, Expected: claimed.OutboxState, Outcome: "unknown",
		ErrorCode: "send_timeout", TaskID: "task-1",
	}
	uncertain, err := store.changeOutbox(ctx, source, unknown)
	require.NoError(t, err)
	require.Equal(t, "failed", uncertain.Status)
	require.NotNil(t, uncertain.Receipt)
	require.True(t, uncertain.Receipt.Uncertain)
	require.NotEmpty(t, uncertain.Receipt.RetryAt)
	require.Equal(t, []string{second.ID}, deliveryIDs(outboxDeliveryItems(t, store, source)))

	_, err = store.db.ExecContext(ctx, `UPDATE outbox SET receipt=json_set(receipt,'$.retryAt','2000-01-01T00:00:00.000000000Z') WHERE id=?`, first.ID)
	require.NoError(t, err)
	due := outboxItem(t, store, source, first.ID)
	retryable := OutboxCommand{
		OutboxID: first.ID, Expected: due.OutboxState, Outcome: "retryable_failure",
		ErrorCode: "channel_busy", TaskID: "task-1",
	}
	failed, err := store.changeOutbox(ctx, source, retryable)
	require.NoError(t, err)
	require.Equal(t, "failed", failed.Status)
	require.Equal(t, "channel_busy", failed.Receipt.ErrorCode)
	require.NotEmpty(t, failed.Receipt.RetryAt)

	_, err = store.db.ExecContext(ctx, `UPDATE outbox SET receipt=json_set(receipt,'$.retryAt','2000-01-01T00:00:00.000000000Z') WHERE id=?`, first.ID)
	require.NoError(t, err)
	due = outboxItem(t, store, source, first.ID)
	sentCommand := OutboxCommand{
		OutboxID: first.ID, Expected: due.OutboxState, Outcome: "sent", TaskID: "task-1",
	}
	sent, err := store.changeOutbox(ctx, source, sentCommand)
	require.NoError(t, err)
	require.Equal(t, "sent", sent.Status)
	require.Equal(t, sent, outboxItem(t, store, source, first.ID))
	require.Equal(t, []string{second.ID}, deliveryIDs(outboxDeliveryItems(t, store, source)),
		"confirmed outbox message remained eligible for resend")

	staleUnknown := OutboxCommand{
		OutboxID: first.ID, Expected: claimed.OutboxState, Outcome: "unknown",
		ErrorCode: "late_unknown", TaskID: "task-1",
	}
	_, err = store.changeOutbox(ctx, source, staleUnknown)
	require.Equal(t, "conflict", errorCode(err), "stale unknown receipt reopened a confirmed message")
	require.Equal(t, sent, outboxItem(t, store, source, first.ID),
		"stale unknown receipt reopened a confirmed message")
	require.Equal(t, sent, mustChangeOutbox(t, store, source, sentCommand, nil),
		"identical sent receipt replay changed the committed state")

	permanent := OutboxCommand{
		OutboxID: second.ID, Expected: second.OutboxState, Outcome: "permanent_failure",
		ErrorCode: "permission_denied",
	}
	permanentItem, err := store.changeOutbox(ctx, source, permanent)
	require.NoError(t, err)
	require.Equal(t, "failed", permanentItem.Status)
	require.NotNil(t, permanentItem.Receipt)
	require.Empty(t, permanentItem.Receipt.RetryAt)
	require.Equal(t, permanentItem, mustChangeOutbox(t, store, source, permanent, nil))
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM internal_events
 WHERE kind='outbox_failed' AND json_extract(refs,'$[0].id')=?`, second.ID).Scan(&rows))
	require.Equal(t, 1, rows, "permanent failure notification duplicated")

	require.NoError(t, store.Close())
	store = nil
	reopened, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	store = reopened
	require.Equal(t, sent, outboxItem(t, store, source, first.ID))
	require.Equal(t, permanentItem, outboxItem(t, store, source, second.ID))
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM internal_events
 WHERE kind='outbox_failed' AND json_extract(refs,'$[0].id')=?`, second.ID).Scan(&rows))
	require.Equal(t, 1, rows)
}

func mustChangeOutbox(t *testing.T, store *Store, source Source, command OutboxCommand, wantProblem *string) OutboxItem {
	t.Helper()
	item, err := store.changeOutbox(t.Context(), source, command)
	if wantProblem != nil {
		require.Equal(t, *wantProblem, errorCode(err))
	} else {
		require.NoError(t, err)
	}
	return item
}

func deliveryIDs(items []OutboxItem) []string {
	ids := make([]string, len(items))
	for index, item := range items {
		ids[index] = item.ID
	}
	return ids
}

func TestIssueTicketDeliveryInternalEventReplay(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	binding := readyRouterBinding(t, store)

	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	for _, id := range []string{"delivery-event-1", "delivery-event-2"} {
		require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
			ID: id, Kind: "binding_recovered", Sender: eventIdentity{Kind: "core"},
			Recipient: eventIdentity{Kind: "router"}, InternalInfo: json.RawMessage(`{}`),
		}))
	}
	_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=? WHERE event_id IN (?,?)",
		after(-time.Minute), "delivery-event-1", "delivery-event-2")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	batch, err := store.selectInternalBatch(ctx, binding)
	require.NoError(t, err)
	require.Len(t, batch.items, 2)
	require.Equal(t, []string{"delivery-event-1", "delivery-event-2"},
		[]string{batch.items[0].ID, batch.items[1].ID}, "participant event batch changed sequence order")
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "delivery-attempt"))
	readAttempts := func(id string) (string, []eventAttempt) {
		t.Helper()
		var status, raw string
		require.NoError(t, store.db.QueryRowContext(ctx,
			"SELECT delivery_status,attempts FROM internal_events WHERE event_id=?", id).Scan(&status, &raw))
		var attempts []eventAttempt
		require.NoError(t, json.Unmarshal([]byte(raw), &attempts))
		return status, attempts
	}
	for _, item := range batch.items {
		status, attempts := readAttempts(item.ID)
		require.Equal(t, "dispatching", status)
		require.Len(t, attempts, 1)
		require.Equal(t, "delivery-attempt", attempts[0].ID)
	}

	require.NoError(t, store.finishInternalBatch(ctx, batch, Attempt{ID: "delivery-attempt", Status: "delivered"}))
	require.Equal(t, "sent", mustInternalEventStatus(t, store, "delivery-event-1"))
	require.Equal(t, "sent", mustInternalEventStatus(t, store, "delivery-event-2"))

	require.NoError(t, store.finishInternalBatch(ctx, batch, Attempt{
		ID: "delivery-attempt", Status: "blocked_unknown", ErrorCode: "outcome_unknown",
		ObservationGap: "native_input_outcome_unknown",
	}))
	for _, id := range []string{"delivery-event-1", "delivery-event-2"} {
		status, attempts := readAttempts(id)
		require.Equal(t, "sent", status)
		require.Equal(t, "delivered", attempts[0].Outcome, "wrong attempt settled event: duplicate receipt rewrote settled event")
	}

	require.NoError(t, store.finishInternalBatch(ctx, batch, Attempt{
		ID: "wrong-attempt", Status: "blocked_unknown", ErrorCode: "outcome_unknown",
		ObservationGap: "native_input_outcome_unknown",
	}))
	for _, id := range []string{"delivery-event-1", "delivery-event-2"} {
		status, attempts := readAttempts(id)
		require.Equal(t, "sent", status)
		require.Equal(t, "delivered", attempts[0].Outcome, "wrong attempt settled event")
	}
	remaining, err := store.selectInternalBatch(ctx, binding)
	require.NoError(t, err)
	require.Empty(t, remaining.items, "confirmed event remained eligible for resend")
}

func mustInternalEventStatus(t *testing.T, store *Store, id string) string {
	t.Helper()
	var status string
	require.NoError(t, store.db.QueryRowContext(t.Context(),
		"SELECT delivery_status FROM internal_events WHERE event_id=?", id).Scan(&status))
	return status
}

func TestIssueTicketReferenceExpansionFailurePreservesEvent(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_ = readyRouterBinding(t, store)
	_, err = store.db.ExecContext(ctx, `INSERT INTO threads(id,source,native_id,created_at,last_message_at)
 VALUES('bad-ref-thread','dws','bad-ref-native','now','now')`)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO trigger_messages(source,account_id,native_id,thread_id,accepted_at,canonical,body,routing_state)
 VALUES('dws','delivery-account','bad-ref-message','bad-ref-thread','now','{}',
 '{"content":[{"type":"text","text":123}]}','pending')`)
	require.NoError(t, err)
	var messageID string
	require.NoError(t, store.db.QueryRowContext(ctx,
		"SELECT id FROM trigger_messages WHERE native_id='bad-ref-message'").Scan(&messageID))
	_, err = store.db.ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,refs)
 VALUES('bad-ref-event','routed_message','router','router','issue','missing-issue','now',1,'pending',
 ? )`, `[{"kind":"trigger_message","id":"`+messageID+`","inline":true}]`)
	require.NoError(t, err)

	binding := readyRouterBinding(t, store)
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var item internalEvent
	require.NoError(t, json.Unmarshal([]byte(`{"event_id":"bad-ref-event","kind":"routed_message","refs":[{"kind":"trigger_message","id":"`+messageID+`","inline":true}]}`), &item))
	err = item.loadStructuredTriggerMessage(ctx, tx, binding)
	require.Error(t, err, "expected error")
	require.NoError(t, tx.Rollback())
	require.Equal(t, "bad-ref-event", item.ID)
	require.True(t, item.Refs[0].Inline)
	require.Equal(t, "pending", mustInternalEventStatus(t, store, "bad-ref-event"))
}

func TestIssueTicketLateReplyRejectsRevokedBinding(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.db.ExecContext(ctx, `INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES('now','{"status":"active"}','late-issue','')`)
	require.NoError(t, err)
	var issueID, ticketID string
	require.NoError(t, store.db.QueryRowContext(ctx,
		"SELECT id FROM issues WHERE creation_key='late-issue'").Scan(&issueID))
	_, err = store.db.ExecContext(ctx, `INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES(?,1,'now','{"status":"active","revision":1,"workspace":"/tmp"}','late-ticket','')`, issueID)
	require.NoError(t, err)
	require.NoError(t, store.db.QueryRowContext(ctx,
		"SELECT id FROM tickets WHERE creation_key='late-ticket'").Scan(&ticketID))
	_, err = store.db.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES('late-binding','ticket',?,1,'now','late-token','{}','revoked',?)`,
		ticketID, `{"id":"late-binding","role":"ticket","ownerId":"`+ticketID+`","state":"revoked","sessionId":"old-session","sessionUid":"old-uid","issueId":"`+issueID+`","ticketId":"`+ticketID+`","retiredAt":"now","retiredReason":"replaced"}`)
	require.NoError(t, err)
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	binding, err := readBindingByID(ctx, tx, "late-binding")
	require.NoError(t, err)
	_, err = ticketForBinding(ctx, tx, binding)
	require.Equal(t, "stale_binding", errorCode(err), "late reply from retired generation was accepted")
}

func TestIssueTicketLateReplyGeneration(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	_, err = store.db.ExecContext(ctx, `INSERT INTO issues(created_at,updated_at,body,creation_key,creation_digest)
	 VALUES('now','now','{"id":"mass-i1","status":"active"}','late-issue','');
	 INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
	 VALUES('mass-i1',1,'now','now','{"id":"mass-i1-t1","issueId":"mass-i1","status":"active","revision":2}','late-ticket','');`)
	require.NoError(t, err)
	old := SessionBinding{ID: "late-old", Role: "ticket", OwnerID: "mass-i1-t1", TicketID: "mass-i1-t1", IssueID: "mass-i1", State: "ready", Generation: 1, SessionID: "old-session", SessionUID: "old-uid"}
	next := old
	next.ID, next.State, next.Generation = "late-next", "ready", 2
	next.SessionID, next.SessionUID = "next-session", "next-uid"
	body, err := json.Marshal(old)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
	 VALUES(?,?,?,?,'now',?,'{}',?,?)`, old.ID, old.Role, old.OwnerID, old.Generation, old.ID, old.State, string(body))
	require.NoError(t, err)
	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	retired, err := retireTicketBinding(ctx, tx, Ticket{ID: old.OwnerID, IssueID: old.IssueID, CurrentSessionBindingID: old.ID}, now(), false)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	old = retired
	_, err = store.db.ExecContext(ctx, `UPDATE session_bindings SET state='revoked',body=json_set(body,'$.state','revoked','$.retiredAt','now','$.retiredReason','replaced') WHERE id=?`, old.ID)
	require.NoError(t, err)
	for _, binding := range []SessionBinding{next} {
		body, marshalErr := json.Marshal(binding)
		require.NoError(t, marshalErr)
		_, err = store.db.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
	 VALUES(?,?,?,?,'now',?,'{}',?,?)`, binding.ID, binding.Role, binding.OwnerID, binding.Generation, binding.ID, binding.State, string(body))
		require.NoError(t, err)
	}
	tx, err = store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = ticketForBinding(ctx, tx, old)
	require.Equal(t, "stale_binding", errorCode(err), "late reply from an older Ticket generation was accepted")
}
