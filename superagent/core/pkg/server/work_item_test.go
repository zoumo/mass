package server

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TestWorkItemsInterleaveAndKeepTypeScope(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	workspace := t.TempDir()
	createIssue := func(title string) sessionpkg.SessionBinding {
		t.Helper()
		tx, err := store.beginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		id, err := store.issue.Create(ctx, tx, title, issuepkg.CreateRequest{Title: title, Workspace: workspace}, model.Now())
		require.NoError(t, err)
		value, err := issuepkg.Read(ctx, tx, id)
		require.NoError(t, err)
		binding, err := readBindingByID(ctx, tx, value.SessionBindingID)
		require.NoError(t, err)
		binding.State, binding.SessionID, binding.SessionUID = "ready", binding.ID, binding.ID
		require.NoError(t, saveBinding(ctx, tx, binding))
		require.NoError(t, tx.Commit())
		return binding
	}
	ticketInput := func(operation string) []byte {
		t.Helper()
		raw, err := json.Marshal(ticketpkg.CreateTicketRequest{
			OperationID: operation, Title: operation, Template: store.config.Sessions.Ticket.Templates[0].Name,
		})
		require.NoError(t, err)
		return raw
	}
	createTicket := func(binding sessionpkg.SessionBinding, operation string) ticketpkg.Ticket {
		t.Helper()
		raw, err := store.ticket.Command(ctx, ticketBindingFromCore(binding), "create_ticket", ticketInput(operation))
		require.NoError(t, err)
		var receipt ticketpkg.WorkReceipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		return receipt.Ticket
	}

	firstIssue := createIssue("first")
	require.Equal(t, "mass-i1", firstIssue.OwnerID)
	first := createTicket(firstIssue, "first Ticket")
	require.Equal(t, "mass-i1-t2", first.ID)
	secondIssue := createIssue("second")
	require.Equal(t, "mass-i3", secondIssue.OwnerID)
	replay := ticketInput("second Ticket")
	start := make(chan struct{})
	type outcome struct {
		payload json.RawMessage
		err     error
	}
	outcomes := make(chan outcome, 8)
	var group sync.WaitGroup
	for range cap(outcomes) {
		group.Go(func() {
			<-start
			raw, err := store.ticket.Command(ctx, ticketBindingFromCore(firstIssue), "create_ticket", replay)
			outcomes <- outcome{raw, err}
		})
	}
	close(start)
	group.Wait()
	close(outcomes)
	for result := range outcomes {
		require.NoError(t, result.err)
		var receipt ticketpkg.WorkReceipt
		require.NoError(t, json.Unmarshal(result.payload, &receipt))
		require.Equal(t, "mass-i1-t4", receipt.Ticket.ID)
		require.Equal(t, firstIssue.OwnerID, receipt.Ticket.IssueID)
	}
	foreign := createTicket(secondIssue, "foreign Ticket")
	require.Equal(t, "mass-i3-t5", foreign.ID)
	_, err = store.database().ExecContext(ctx, "DELETE FROM internal_events WHERE event_id=?",
		model.CreationKey("evt", firstIssue.ID, "first Ticket"))
	require.NoError(t, err)
	_, err = store.ticket.Command(ctx, ticketBindingFromCore(firstIssue), "create_ticket", ticketInput("first Ticket"))
	require.Equal(t, "failed_precondition", errorCode(err))

	listIDs := func(query QueryRequest, expected ...string) {
		t.Helper()
		var seen []string
		for range len(expected) + 1 {
			page, err := store.listScoped(ctx, query, nil, nil)
			require.NoError(t, err)
			for _, raw := range page.Items {
				var item struct{ ID string }
				require.NoError(t, json.Unmarshal(raw, &item))
				seen = append(seen, item.ID)
			}
			query.Cursor = page.NextCursor
			if query.Cursor == "" {
				require.Equal(t, expected, seen)
				return
			}
		}
		t.Fatalf("cursor did not finish for %s", query.Collection)
	}
	listIDs(QueryRequest{Collection: "issues", Limit: 1}, "mass-i1", "mass-i3")
	listIDs(QueryRequest{Collection: "tickets", Limit: 1}, "mass-i1-t2", "mass-i1-t4", "mass-i3-t5")
	listIDs(QueryRequest{Collection: "tickets", IssueID: firstIssue.OwnerID, Limit: 1}, "mass-i1-t2", "mass-i1-t4")

	_, err = store.Get(ctx, "issues", first.ID)
	require.Equal(t, "not_found", errorCode(err))
	_, err = store.Get(ctx, "tickets", firstIssue.OwnerID)
	require.Equal(t, "not_found", errorCode(err))
	_, err = store.getScoped(ctx, "tickets", foreign.ID, &firstIssue, nil)
	require.Equal(t, "not_found", errorCode(err))

	cancel := []byte(`{"operationId":"cancel-parent","expectedRevision":1,"content":{"type":"markdown","data":{"text":"Stop work"}}}`)
	racing := ticketInput("racing Ticket")
	start = make(chan struct{})
	var createErr, cancelErr error
	group.Go(func() {
		<-start
		_, createErr = store.ticket.Command(ctx, ticketBindingFromCore(firstIssue), "create_ticket", racing)
	})
	group.Go(func() {
		<-start
		_, cancelErr = store.issue.Mutate(ctx, issueBinding(firstIssue), "cancel_issue", cancel)
	})
	close(start)
	group.Wait()
	require.NoError(t, cancelErr)
	if createErr != nil {
		require.Contains(t, []string{"stale_binding", "failed_precondition"}, errorCode(createErr))
	}
	page, err := store.listScoped(ctx, QueryRequest{Collection: "tickets", IssueID: firstIssue.OwnerID, Limit: 10}, nil, nil)
	require.NoError(t, err)
	wantRecords := 2
	if createErr == nil {
		wantRecords++
	}
	require.Len(t, page.Items, wantRecords)
	for _, raw := range page.Items {
		var item ticketpkg.Ticket
		require.NoError(t, json.Unmarshal(raw, &item))
		require.Equal(t, "canceled", item.Status)
	}
	raw, err := store.Get(ctx, "tickets", foreign.ID)
	require.NoError(t, err)
	var other ticketpkg.Ticket
	require.NoError(t, json.Unmarshal(raw, &other))
	require.Equal(t, "pending", other.Status)
}
