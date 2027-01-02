package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TestOperatorRecoveryAdmission(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var id string
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT id FROM session_bindings WHERE role='router'").Scan(&id))
	request := sessionpkg.RecoveryRequest{
		SessionBindingID: id, OperationID: "first", Mode: "replace",
		Reconciliation: "reviewed", AcceptPossibleDuplicate: true,
	}
	first, _, err := store.beginRecovery(ctx, request)
	require.NoError(t, err)
	first.Status = "blocked"
	require.NoError(t, store.saveRecoveryFailure(ctx, first))
	resumed, _, err := store.beginRecovery(ctx, request)
	require.NoError(t, err)
	require.Equal(t, first, resumed)

	next := request
	next.OperationID = "second"
	operation, binding, err := store.beginRecovery(ctx, next)
	require.NoError(t, err)
	_, _, err = store.beginRecovery(ctx, request)
	require.Equal(t, "stale_binding", errorCode(err))
	request.StopRuntime = true
	_, _, err = store.beginRecovery(ctx, request)
	require.Equal(t, "conflict", errorCode(err))

	// A concurrent request already passed its HTTP lookup before completion.
	operation.Close = &sessionpkg.BindingClose{At: model.Now(), Method: "preparation_never_started"}
	completed, err := store.completeRecovery(ctx, binding, operation)
	require.NoError(t, err)
	require.NotEmpty(t, completed.ReplacementSessionBindingID)
	replayed, _, err := store.beginRecovery(ctx, next)
	require.NoError(t, err)
	require.Equal(t, completed, replayed)
}

func TestOperatorReplacementStopsAfterTicketReply(t *testing.T) {
	ctx := t.Context()
	s, _ := newChatHandoff(t, "", false)
	store := s.store
	at := model.Now()
	_, err := store.database().ExecContext(ctx, "UPDATE work_items SET created_at=?,updated_at=? WHERE type='issue'", at, at)
	require.NoError(t, err)
	_, err = store.database().ExecContext(ctx, `UPDATE work_items SET created_at=?,updated_at=?,status='active',workspace=? WHERE type='ticket';
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('before-replace','ticket_session_started','issue','mass-i1','ticket','mass-i1-t2','now',1,'sent','[{"id":"x","bindingId":"old","sessionId":"native","sessionUid":"uid","outcome":"delivered"}]')`, at, at, t.TempDir())
	require.NoError(t, err)
	request := sessionpkg.RecoveryRequest{SessionBindingID: "old", OperationID: "replace", Mode: "replace", Reconciliation: "reviewed", AcceptPossibleDuplicate: true}
	op, b, err := store.beginRecovery(ctx, request)
	require.NoError(t, err)
	op.Close = &sessionpkg.BindingClose{At: model.Now(), Method: "conditional_close", ResourceVersion: "2"}
	completed, err := store.completeRecovery(ctx, b, op)
	require.NoError(t, err)
	current, _, err := store.bindingCredentials(ctx, completed.ReplacementSessionBindingID)
	require.NoError(t, err)
	require.Empty(t, current.StartEventID)

	// An older binding's successful input alone cannot justify a stop on this replacement.
	previous, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = previous.Rollback() }()
	retired, err := retireTicketBinding(ctx, previous, ticketpkg.Ticket{ID: current.OwnerID, IssueID: current.IssueID, CurrentSessionBindingID: current.ID}, model.Now(), false)
	require.NoError(t, err)
	require.Nil(t, retired.Stop)
	require.NoError(t, previous.Rollback())

	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	current.State = "ready"
	current.SessionID, current.SessionUID = "second", "uid2"
	current.PreparationStarted = true
	require.NoError(t, saveBinding(ctx, tx, current))
	_, err = tx.ExecContext(ctx, "DELETE FROM internal_events WHERE event_id=?", handoffEventID(current))
	require.NoError(t, err)
	issue := sessionpkg.SessionBinding{OwnerID: "mass-i1", Role: "issue"}
	req := ticketpkg.TicketRequest{TicketID: "mass-i1-t2", ExpectedRevision: 2, Content: ticketpkg.Markdown("send")}
	_, ev, err := store.ticket.ApplyCommand(ctx, tx, ticketBindingFromCore(issue), issuepkg.Issue{ID: "mass-i1"}, "update", "send_to_ticket", ticketpkg.CreateTicketRequest{}, req)
	require.NoError(t, err)
	require.NoError(t, enqueueInternalEvent(ctx, tx, internalEventFromDelivery(ev)))
	_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=? WHERE event_id='update'", after(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	batch, err := store.selectInternalBatch(ctx, current, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, "update", batch.items[0].ID)
	require.NotContains(t, batch.input.Content[0].Text.Text, "Core 历史存在缺失")
	require.NoError(t, store.admitInternalBatch(ctx, current, batch, "second-attempt"))
	summary, err := store.queryEvents(ctx, current, handoffEventID(current), eventListArgs{})
	require.NoError(t, err)
	raw, err := json.Marshal(summary)
	require.NoError(t, err)
	require.Contains(t, string(raw), "Core 历史存在缺失")
	require.NoError(t, store.finishInternalBatch(ctx, batch, sessionpkg.Attempt{ID: "second-attempt", Status: "delivered"}))
	_, err = store.ticket.Reply(ctx, ticketBindingFromCore(current), []byte(`{"operationId":"reply","content":{"type":"markdown","data":{"text":"done"}}}`))
	require.NoError(t, err)
	finish, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = finish.Rollback() }()
	req.ExpectedRevision++
	result, _, err := store.ticket.ApplyCommand(ctx, finish, ticketBindingFromCore(issue), issuepkg.Issue{ID: "mass-i1"}, "done", "complete_ticket", ticketpkg.CreateTicketRequest{}, req)
	require.NoError(t, err)
	require.NoError(t, finish.Commit())
	require.Equal(t, "dormant", result.SessionBinding.State)
	require.NotNil(t, result.SessionBinding.Stop)
	require.Equal(t, "requested", result.SessionBinding.Stop.Status)
}
