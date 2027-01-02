package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func readyRouterBinding(t *testing.T, store *Store) sessionpkg.SessionBinding {
	t.Helper()
	ctx := t.Context()
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var binding sessionpkg.SessionBinding
	require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	binding.State = "ready"
	binding.SessionID, binding.SessionUID = "delivery-router", "delivery-router-uid"
	require.NoError(t, saveBinding(ctx, tx, binding))
	require.NoError(t, tx.Commit())
	return binding
}

func outboxDeliveryItems(t *testing.T, store *Store, source delivery.Source) []delivery.OutboxItem {
	t.Helper()
	page, err := store.delivery.ListOutboxDelivery(t.Context(), source, "", 50)
	require.NoError(t, err)
	items := make([]delivery.OutboxItem, 0, len(page.Items))
	for _, raw := range page.Items {
		var item delivery.OutboxItem
		require.NoError(t, json.Unmarshal(raw, &item))
		items = append(items, item)
	}
	return items
}

func outboxItem(t *testing.T, store *Store, source delivery.Source, id string) delivery.OutboxItem {
	t.Helper()
	raw, err := store.getScoped(t.Context(), "outbox", id, nil, &source)
	require.NoError(t, err)
	var item delivery.OutboxItem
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
	binding := readyRouterBinding(t, store)
	source := delivery.Source{Source: "dws", AccountID: "delivery-account"}
	seedRouteRequests(t, store)
	batch, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 2)
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "route-attempt"))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "route-attempt", Status: "delivered"}))
	var replies []delivery.OutboxItem
	for i, event := range batch.items {
		require.Equal(t, []string{"route-1", "route-2"}[i], event.ID)
		require.Len(t, event.Refs, 1)
		message := event.Refs[0].ID
		require.Equal(t, []string{"mass-m1", "mass-m2"}[i], message)
		raw, err := store.delivery.Reply(ctx, deliveryBinding(binding), delivery.ReplyRequest{
			OperationID: event.ID, MessageID: message, Content: *ticketpkg.Markdown("reply to " + message),
		})
		require.NoError(t, err)
		var reply delivery.OutboxItem
		require.NoError(t, json.Unmarshal(raw, &reply))
		require.Equal(t, message, reply.MessageID)
		replies = append(replies, reply)
	}
	first, second := replies[0], replies[1]
	var rows int

	pulled := outboxDeliveryItems(t, store, source)
	require.Equal(t, replies, pulled)
	require.Equal(t, []string{first.ID, second.ID}, []string{pulled[0].ID, pulled[1].ID},
		"outbox pull did not preserve insertion order")

	claimedCommand := delivery.OutboxCommand{
		OutboxID: first.ID, Expected: first.OutboxState, Outcome: "pending", TaskID: "task-1",
	}
	claimed, err := store.delivery.ChangeOutbox(ctx, source, claimedCommand)
	require.NoError(t, err)
	require.Equal(t, "pending", claimed.Status)
	require.Equal(t, "task-1", claimed.Receipt.TaskID)
	require.Equal(t, claimed, outboxItem(t, store, source, first.ID), "claimed task was not persisted")

	wrongTask := delivery.OutboxCommand{
		OutboxID: first.ID, Expected: claimed.OutboxState, Outcome: "sent", TaskID: "task-2",
	}
	_, err = store.delivery.ChangeOutbox(ctx, source, wrongTask)
	require.Equal(t, "conflict", errorCode(err))

	unknown := delivery.OutboxCommand{
		OutboxID: first.ID, Expected: claimed.OutboxState, Outcome: "unknown",
		ErrorCode: "send_timeout", TaskID: "task-1",
	}
	uncertain, err := store.delivery.ChangeOutbox(ctx, source, unknown)
	require.NoError(t, err)
	require.Equal(t, "failed", uncertain.Status)
	require.NotNil(t, uncertain.Receipt)
	require.True(t, uncertain.Receipt.Uncertain)
	require.NotEmpty(t, uncertain.Receipt.RetryAt)
	require.Equal(t, []string{second.ID}, deliveryIDs(outboxDeliveryItems(t, store, source)))

	_, err = store.database().ExecContext(ctx, `UPDATE outbox SET receipt=json_set(receipt,'$.retryAt','2000-01-01T00:00:00.000000000Z') WHERE id=?`, first.ID)
	require.NoError(t, err)
	due := outboxItem(t, store, source, first.ID)
	retryable := delivery.OutboxCommand{
		OutboxID: first.ID, Expected: due.OutboxState, Outcome: "retryable_failure",
		ErrorCode: "channel_busy", TaskID: "task-1",
	}
	failed, err := store.delivery.ChangeOutbox(ctx, source, retryable)
	require.NoError(t, err)
	require.Equal(t, "failed", failed.Status)
	require.Equal(t, "channel_busy", failed.Receipt.ErrorCode)
	require.NotEmpty(t, failed.Receipt.RetryAt)

	_, err = store.database().ExecContext(ctx, `UPDATE outbox SET receipt=json_set(receipt,'$.retryAt','2000-01-01T00:00:00.000000000Z') WHERE id=?`, first.ID)
	require.NoError(t, err)
	due = outboxItem(t, store, source, first.ID)
	sentCommand := delivery.OutboxCommand{
		OutboxID: first.ID, Expected: due.OutboxState, Outcome: "sent", TaskID: "task-1",
	}
	sent, err := store.delivery.ChangeOutbox(ctx, source, sentCommand)
	require.NoError(t, err)
	require.Equal(t, "sent", sent.Status)
	require.Equal(t, first.MessageID, sent.MessageID, "confirmed receipt changed message identity")
	require.Equal(t, first.ID, sent.ID)
	require.Equal(t, "task-1", sent.Receipt.TaskID)
	require.Equal(t, sent, outboxItem(t, store, source, first.ID))
	require.Equal(t, []string{second.ID}, deliveryIDs(outboxDeliveryItems(t, store, source)),
		"confirmed outbox message remained eligible for resend")

	staleUnknown := delivery.OutboxCommand{
		OutboxID: first.ID, Expected: claimed.OutboxState, Outcome: "unknown",
		ErrorCode: "late_unknown", TaskID: "task-1",
	}
	_, err = store.delivery.ChangeOutbox(ctx, source, staleUnknown)
	require.Equal(t, "conflict", errorCode(err), "stale unknown receipt reopened a confirmed message")
	require.Equal(t, sent, outboxItem(t, store, source, first.ID),
		"stale unknown receipt reopened a confirmed message")
	require.Equal(t, sent, mustChangeOutbox(t, store, source, sentCommand),
		"identical sent receipt replay changed the committed state")

	permanent := delivery.OutboxCommand{
		OutboxID: second.ID, Expected: second.OutboxState, Outcome: "permanent_failure",
		ErrorCode: "permission_denied",
	}
	permanentItem, err := store.delivery.ChangeOutbox(ctx, source, permanent)
	require.NoError(t, err)
	require.Equal(t, "failed", permanentItem.Status)
	require.Equal(t, second.MessageID, permanentItem.MessageID)
	require.NotNil(t, permanentItem.Receipt)
	require.Empty(t, permanentItem.Receipt.RetryAt)
	require.Equal(t, permanentItem, mustChangeOutbox(t, store, source, permanent))
	require.NoError(t, store.database().QueryRowContext(ctx, `SELECT count(*) FROM internal_events
 WHERE kind='outbox_failed' AND json_extract(refs,'$[0].id')=? AND json_extract(refs,'$[1].id')=?`, second.ID, second.MessageID).Scan(&rows))
	require.Equal(t, 1, rows, "permanent failure notification duplicated")

	require.NoError(t, store.Close())
	store = nil
	reopened, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	store = reopened
	require.Equal(t, sent, outboxItem(t, store, source, first.ID))
	require.Equal(t, permanentItem, outboxItem(t, store, source, second.ID))
	require.NoError(t, store.database().QueryRowContext(ctx, `SELECT count(*) FROM internal_events
 WHERE kind='outbox_failed' AND json_extract(refs,'$[0].id')=? AND json_extract(refs,'$[1].id')=?`, second.ID, second.MessageID).Scan(&rows))
	require.Equal(t, 1, rows)
}

func mustChangeOutbox(t *testing.T, store *Store, source delivery.Source, command delivery.OutboxCommand) delivery.OutboxItem {
	t.Helper()
	item, err := store.delivery.ChangeOutbox(t.Context(), source, command)
	require.NoError(t, err)
	return item
}

func deliveryIDs(items []delivery.OutboxItem) []string {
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

	tx, err := store.database().BeginTx(ctx, nil)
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

	batch, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 2)
	require.Equal(t, []string{"delivery-event-1", "delivery-event-2"},
		[]string{batch.items[0].ID, batch.items[1].ID}, "participant event batch changed sequence order")
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "delivery-attempt"))
	readAttempts := func(id string) (string, []eventAttempt) {
		t.Helper()
		var status, raw string
		require.NoError(t, store.database().QueryRowContext(ctx,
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

	// Both events share an attempt. A receipt for one must not settle its sibling.
	first := batch
	first.items = batch.items[:1]
	second := batch
	second.items = batch.items[1:]
	require.NoError(t, store.finishInternalBatch(ctx, first, sessionpkg.Attempt{ID: "wrong-attempt", Status: "delivered"}))
	status, attempts := readAttempts("delivery-event-1")
	require.Empty(t, attempts[0].Outcome, "foreign attempt wrote an outcome")
	require.Equal(t, "dispatching", status)

	delivered := sessionpkg.Attempt{ID: "delivery-attempt", Status: "delivered"}
	require.NoError(t, store.finishInternalBatch(ctx, first, delivered))
	status, attempts = readAttempts("delivery-event-2")
	require.Empty(t, attempts[0].Outcome, "receipt crossed event boundary")
	require.Equal(t, "dispatching", status)
	require.NoError(t, store.finishInternalBatch(ctx, second, delivered))
	for _, item := range batch.items {
		status, attempts = readAttempts(item.ID)
		require.Equal(t, "sent", status)
		require.Equal(t, "delivered", attempts[0].Outcome)
	}
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{
		ID: "delivery-attempt", Status: "blocked_unknown", ErrorCode: "outcome_unknown", ObservationGap: "native_input_outcome_unknown",
	}))
	for _, item := range batch.items {
		status, attempts = readAttempts(item.ID)
		require.Len(t, attempts, 1)
		require.Equal(t, "delivered", attempts[0].Outcome, "duplicate receipt rewrote settled outcome")
		require.Equal(t, "sent", status)
	}
	remaining, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Empty(t, remaining.items)
}

func seedRouteRequests(t *testing.T, store *Store) {
	t.Helper()
	_, err := store.database().ExecContext(t.Context(), `INSERT INTO threads(id,source,native_id,created_at,last_message_at)
 VALUES('delivery-thread','dws','native-thread','now','now');
 INSERT INTO trigger_messages(source,account_id,native_id,thread_id,accepted_at,canonical,body,routing_state)
 VALUES('dws','delivery-account','native-1','delivery-thread','now','{}',
 '{"id":"mass-m1","content":[{"type":"text","text":"first"}],"replyTarget":{"messageId":"mass-m1"}}','pending'),
 ('dws','delivery-account','native-2','delivery-thread','now','{}',
 '{"id":"mass-m2","content":[{"type":"text","text":"second"}],"replyTarget":{"messageId":"mass-m2"}}','pending');
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,refs)
 SELECT 'route-'||seq,'route_request','core','core','router','router',?,1,'pending',
 json_array(json_object('kind','trigger_message','id',id,'inline',json('true'))) FROM trigger_messages ORDER BY seq`, after(-time.Minute))
	require.NoError(t, err)
}

func TestIssueTicketReferenceExpansionFailurePreservesEvent(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	binding := readyRouterBinding(t, store)
	seedRouteRequests(t, store)
	_, err = store.database().ExecContext(ctx, `UPDATE trigger_messages SET body=json_set(body,'$.content[0].text',123) WHERE id='mass-m1'`)
	require.NoError(t, err)
	read := func() (string, string, string) {
		t.Helper()
		var raw, status, attempts string
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT json_array(e.event_id,e.kind,e.sender_kind,e.sender_id,e.receiver_kind,e.receiver_id,e.content,e.internal_info,e.refs,e.created_at,m.body),e.delivery_status,e.attempts
 FROM internal_events e JOIN trigger_messages m ON m.id=e.refs->>'$[0].id' WHERE e.event_id='route-1'`).Scan(&raw, &status, &attempts), "raw route request disappeared")
		return raw, status, attempts
	}
	before, _, _ := read()
	batch, err := store.selectInternalBatch(ctx, binding, allEventSequences)
	require.Error(t, err, "selection swallowed expansion error")
	require.ErrorContains(t, err, "cannot unmarshal number")
	require.Empty(t, batch.items)
	raw, status, attempts := read()
	require.Equal(t, before, raw, "failed expansion changed raw event")
	require.Equal(t, "pending", status)
	require.JSONEq(t, "[]", attempts)
	_, err = store.database().ExecContext(ctx, `UPDATE trigger_messages SET body=json_set(body,'$.content[0].text','repaired text') WHERE id='mass-m1'`)
	require.NoError(t, err)
	batch, err = store.selectInternalBatch(ctx, binding, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 2)
	require.Equal(t, "route-1", batch.items[0].ID)
	content, err := json.Marshal(batch.input.Content)
	require.NoError(t, err)
	require.Contains(t, string(content), "repaired text")
	require.NoError(t, store.admitInternalBatch(ctx, binding, batch, "repaired"))
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "repaired", Status: "delivered"}))
	_, status, attempts = read()
	require.Equal(t, "sent", status)
	var history []eventAttempt
	require.NoError(t, json.Unmarshal([]byte(attempts), &history))
	require.Len(t, history, 1)
	require.Equal(t, "repaired", history[0].ID)
	require.Equal(t, "delivered", history[0].Outcome)
}

func TestIssueTicketLateReplyGeneration(t *testing.T) {
	ctx := t.Context()
	server, _ := newChatHandoff(t, "", false)
	store := server.store
	at := model.Now()
	_, err := store.database().ExecContext(ctx, `UPDATE work_items SET created_at=?,updated_at=? WHERE type='issue';
 UPDATE work_items SET created_at=?,updated_at=?,status='active',workspace=? WHERE type='ticket'`, at, at, at, at, t.TempDir())
	require.NoError(t, err)
	op, old, err := store.beginRecovery(ctx, sessionpkg.RecoveryRequest{
		SessionBindingID: "old", OperationID: "replace", Mode: "replace", Reconciliation: "reviewed", AcceptPossibleDuplicate: true,
	})
	require.NoError(t, err)
	op.Close = &sessionpkg.BindingClose{At: model.Now(), Method: "conditional_close", ResourceVersion: "2"}
	completed, err := store.completeRecovery(ctx, old, op)
	require.NoError(t, err)
	current, _, err := store.bindingCredentials(ctx, completed.ReplacementSessionBindingID)
	require.NoError(t, err)
	current.State, current.SessionID, current.SessionUID = "ready", "second", "uid2"
	current.PreparationStarted = true
	require.NoError(t, store.updateBindingAtRevision(ctx, current, 0))
	require.Equal(t, old.Generation+1, current.Generation)

	type deliveryState struct {
		kind, status, bindingID  string
		generation, attempts     int
		summarized, sentEvidence bool
	}
	readEvents := func() map[string]deliveryState {
		t.Helper()
		rows, err := store.database().QueryContext(ctx, `SELECT event_id,kind,coalesce(delivery_status,''),
 coalesce(attempts->>'$[#-1].bindingId',''),coalesce(attempts->>'$[#-1].bindingGeneration',0),
 coalesce(json_array_length(attempts),0),internal_info->>'$.replacementSummary' IS NOT NULL,sent_at IS NOT NULL
 FROM internal_events WHERE receiver_kind='ticket' AND receiver_id=? AND kind IN (?,?)`,
			current.OwnerID, ticketSessionUpdateKind, sessionHandoffKind)
		require.NoError(t, err)
		defer rows.Close()
		states := make(map[string]deliveryState)
		for rows.Next() {
			var id string
			var state deliveryState
			require.NoError(t, rows.Scan(&id, &state.kind, &state.status, &state.bindingID, &state.generation, &state.attempts, &state.summarized, &state.sentEvidence))
			states[id] = state
		}
		require.NoError(t, rows.Err())
		t.Logf("Ticket events by target generation (old=%d, current=%d): %+v", old.Generation, current.Generation, states)
		return states
	}
	pending := deliveryState{kind: ticketSessionUpdateKind, status: "pending"}
	sent := deliveryState{kind: ticketSessionUpdateKind, status: "sent", bindingID: current.ID, generation: current.Generation, attempts: 1, sentEvidence: true}
	marker := handoffEventID(current)

	send := func(id string, revision int) {
		t.Helper()
		tx, err := store.database().BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		issue := sessionpkg.SessionBinding{Role: "issue", OwnerID: current.IssueID}
		req := ticketpkg.TicketRequest{TicketID: current.OwnerID, ExpectedRevision: revision, Content: ticketpkg.Markdown(id)}
		_, event, err := store.ticket.ApplyCommand(ctx, tx, issue, issuepkg.Issue{ID: issue.OwnerID}, id, "send_to_ticket", ticketpkg.CreateTicketRequest{}, req)
		require.NoError(t, err)
		require.NoError(t, enqueueInternalEvent(ctx, tx, internalEventFromDelivery(event)))
		_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=? WHERE event_id=?", after(-time.Minute), id)
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
	}
	dispatch := func(id string) {
		t.Helper()
		batch, err := store.selectInternalBatch(ctx, current, allEventSequences)
		require.NoError(t, err)
		require.Len(t, batch.items, 1)
		require.Equal(t, id, batch.items[0].ID)
		attempt := sessionpkg.Attempt{ID: "attempt-" + id, Status: "delivered"}
		require.NoError(t, store.admitInternalBatch(ctx, current, batch, attempt.ID))
		require.NoError(t, store.finishInternalBatch(ctx, batch, attempt))
	}
	waiting := func() string {
		t.Helper()
		tx, err := store.database().BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		id, err := awaitingDispatch(ctx, tx, current)
		require.NoError(t, err)
		return id
	}
	reply := func(input []byte) string {
		t.Helper()
		raw, err := store.ticket.Reply(ctx, current, input)
		require.NoError(t, err)
		var receipt ticketpkg.ReplyReceipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		var dispatchID, bindingID string
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT internal_info->>'$.dispatchEventId',internal_info->>'$.sessionBindingId'
 FROM internal_events WHERE event_id=? AND kind='ticket_reply'`, receipt.EventID).Scan(&dispatchID, &bindingID))
		require.Equal(t, current.ID, bindingID)
		return dispatchID
	}
	send("A", 2)
	require.Equal(t, map[string]deliveryState{"A": pending, marker: {kind: sessionHandoffKind, status: "pending"}}, readEvents())
	dispatch("A")
	summary := deliveryState{kind: sessionHandoffKind, summarized: true}
	require.Equal(t, map[string]deliveryState{"A": sent, marker: summary}, readEvents())
	require.Equal(t, "A", waiting())
	// B exists before A's reply but has not reached the Session yet.
	send("B", 3)
	late := []byte(`{"operationId":"reply-A","content":{"type":"markdown","data":{"text":"A done"}}}`)
	waitingForB := map[string]deliveryState{"A": sent, "B": pending, marker: summary}
	require.Equal(t, waitingForB, readEvents())
	require.Equal(t, "A", reply(late))
	_, err = store.ticket.Reply(ctx, old, late)
	require.Equal(t, "stale_binding", errorCode(err))
	require.Equal(t, waitingForB, readEvents())
	dispatch("B")
	_, err = store.ticket.Reply(ctx, old, late)
	require.Equal(t, "stale_binding", errorCode(err))
	require.Equal(t, "A", reply(late))
	require.Equal(t, "B", waiting(), "older dispatch reply closed new work")
	require.Equal(t, map[string]deliveryState{"A": sent, "B": sent, marker: summary}, readEvents())
	require.Equal(t, "B", reply([]byte(`{"operationId":"reply-B","content":{"type":"markdown","data":{"text":"B done"}}}`)))
	require.Empty(t, waiting())
}
