package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TestUnassignedTicketBindingLifecycle(t *testing.T) {
	ctx := t.Context()
	config := testStoreConfig(t)
	config.Sessions.Ticket.Templates[0].Model = "original-model"
	store, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.beginTx(ctx, nil)
	require.NoError(t, err)
	issueID, err := store.issue.Create(ctx, tx, "test-issue", issuepkg.CreateRequest{Title: "Issue", Workspace: t.TempDir()}, model.Now())
	require.NoError(t, err)
	issue, err := issuepkg.Read(ctx, tx, issueID)
	require.NoError(t, err)
	owner, err := readBindingByID(ctx, tx, issue.SessionBindingID)
	require.NoError(t, err)
	owner.State, owner.SessionID, owner.SessionUID = "ready", "issue-session", "issue-uid"
	require.NoError(t, saveBinding(ctx, tx, owner))
	require.NoError(t, tx.Commit())

	command := func(tool string, request any) (ticketpkg.WorkReceipt, error) {
		var result ticketpkg.WorkReceipt
		data, err := json.Marshal(request)
		if err != nil {
			return result, err
		}
		raw, err := store.ticket.Command(ctx, owner, tool, data)
		if err != nil {
			return result, err
		}
		err = json.Unmarshal(raw, &result)
		return result, err
	}
	create := ticketpkg.CreateTicketRequest{OperationID: "create", Title: "Ticket", Template: "default"}
	_, err = store.database().ExecContext(ctx, `CREATE TRIGGER fail_ticket_binding BEFORE INSERT ON session_bindings
 WHEN NEW.role='ticket' BEGIN SELECT RAISE(ABORT,'binding insert failed'); END;`)
	require.NoError(t, err)
	_, err = command("create_ticket", create)
	require.Equal(t, "unavailable", errorCode(err))
	var count int
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT count(*) FROM work_items WHERE type='ticket'").Scan(&count))
	require.Zero(t, count)
	_, err = store.database().ExecContext(ctx, "DROP TRIGGER fail_ticket_binding")
	require.NoError(t, err)

	created, err := command("create_ticket", create)
	require.NoError(t, err)
	replay, err := command("create_ticket", create)
	require.NoError(t, err)
	require.Equal(t, created, replay)
	binding, _, err := store.bindingCredentials(ctx, created.Ticket.CurrentSessionBindingID)
	require.NoError(t, err)
	require.Equal(t, "unassigned", binding.State)
	require.Equal(t, "original-model", binding.Config.Model)
	require.Equal(t, 1, binding.ConfigRevision)
	require.Empty(t, binding.StartEventID)
	require.Empty(t, binding.CreationDigest)
	require.NoFileExists(t, config.credentialPath(binding))
	require.Equal(t, "stale_binding", errorCode((&Server{}).checkRoleSession(ctx, binding)))
	for _, candidate := range store.eventCandidates(ctx, 0, reconciliationPageSize, 1, allEventSequences) {
		require.NotEqual(t, binding.ID, candidate.id)
	}
	_, err = store.database().ExecContext(ctx, "UPDATE session_bindings SET body=json_set(body,'$.runtimeRef','unrelated') WHERE id=?", binding.ID)
	require.Error(t, err)

	canceled, err := command("cancel_ticket", ticketpkg.TicketRequest{
		OperationID: "cancel", TicketID: created.Ticket.ID, ExpectedRevision: created.Ticket.Revision,
		Content: ticketpkg.Markdown("No longer needed"),
	})
	require.NoError(t, err)
	require.Empty(t, canceled.Ticket.CurrentSessionBindingID)
	require.Equal(t, "revoked", canceled.SessionBinding.State)
	require.Nil(t, canceled.SessionBinding.Stop)
	reopened, err := command("reopen_ticket", ticketpkg.TicketRequest{
		OperationID: "reopen", TicketID: canceled.Ticket.ID, ExpectedRevision: canceled.Ticket.Revision,
	})
	require.NoError(t, err)
	next, _, err := store.bindingCredentials(ctx, reopened.Ticket.CurrentSessionBindingID)
	require.NoError(t, err)
	require.Equal(t, "unassigned", next.State)
	require.Equal(t, binding.Generation+1, next.Generation)
	require.Equal(t, binding.ID, next.PreviousSessionBindingID)
	require.Equal(t, binding.Config, next.Config)
	require.Equal(t, binding.RuntimeRef, next.RuntimeRef)
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT count(*) FROM internal_events WHERE kind='ticket_session_started'").Scan(&count))
	require.Zero(t, count)

	type sendResult struct {
		request ticketpkg.TicketRequest
		receipt ticketpkg.WorkReceipt
		err     error
	}
	start := make(chan struct{})
	results := make(chan sendResult, 2)
	for _, id := range []string{"first-input", "second-input"} {
		go func() {
			<-start
			request := ticketpkg.TicketRequest{
				OperationID: id, TicketID: reopened.Ticket.ID, ExpectedRevision: reopened.Ticket.Revision,
				Content: ticketpkg.Markdown(id),
			}
			receipt, err := command("send_to_ticket", request)
			results <- sendResult{request, receipt, err}
		}()
	}
	close(start)
	one, two := <-results, <-results
	if one.err != nil {
		one, two = two, one
	}
	require.NoError(t, one.err)
	require.Equal(t, "conflict", errorCode(two.err))
	require.Equal(t, next.ID, one.receipt.SessionBinding.ID)
	two.request.ExpectedRevision = one.receipt.Ticket.Revision
	second, err := command("send_to_ticket", two.request)
	require.NoError(t, err)
	require.Equal(t, next.ID, second.Ticket.CurrentSessionBindingID)
	require.Nil(t, second.SessionBinding)
	require.NotEqual(t, one.receipt.NotificationEventID, second.NotificationEventID)
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT count(*) FROM internal_events WHERE kind='ticket_session_started'").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT count(*) FROM session_bindings WHERE owner_id=? AND retired_at IS NULL", next.OwnerID).Scan(&count))
	require.Equal(t, 1, count)
}
