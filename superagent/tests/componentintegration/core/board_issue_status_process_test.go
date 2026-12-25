package core_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestBoardIssueCascadeStopsAndRecoversWithoutArchivingIssue(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	lost := newReconciliationGate(t, 1)
	defer lost.open()
	var watched atomic.Bool
	var rpcsMu sync.Mutex
	var issueSessionID, ticketSessionID string
	var issueRPCs, ticketRPCs []string
	endpoint := corefixture.ProxyRPCParams(t, boundary.URL, func(method string, params json.RawMessage, _ func()) bool {
		if !watched.Load() {
			return false
		}
		var request struct{ Session resource.SessionRef }
		if json.Unmarshal(params, &request) != nil {
			return false
		}
		rpcsMu.Lock()
		defer rpcsMu.Unlock()
		switch request.Session.SessionID {
		case issueSessionID:
			issueRPCs = append(issueRPCs, method)
			return method == "session/cancel"
		case ticketSessionID:
			if method == "session/get" {
				if current, err := boundary.Svc.GetSession(request.Session); err == nil {
					method += ":" + string(current.Status.State)
				}
			}
			ticketRPCs = append(ticketRPCs, method)
		}
		return false
	}, func() { lost.enter("Issue Cancel result lost") })
	fixture := corefixture.New(t)
	fixture.ConfigureExecution(endpoint)
	process := fixture.Start()
	owner, token := workBoundaryIssue(t, fixture, process)
	create := corefixture.TicketInput(fixture.Dir, "cascade-running")
	create.Content = corefixture.WorkContent("Start work before cascade")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", create)
	child := corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "sent")
	pending := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", corefixture.TicketInput(fixture.Dir, "cascade-pending"))
	done := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", corefixture.TicketInput(fixture.Dir, "already-done"))
	already := boardRequest(t, process, "tickets/"+done.Ticket.ID, boardChange{"completed", done.Ticket.Revision, "already-completed"}, http.StatusOK)
	observeFixtureState(t, boundary, owner, events.Running)
	observeFixtureState(t, boundary, child, events.Running)
	issueSessionID, ticketSessionID = owner.SessionID, child.SessionID
	watched.Store(true)

	path := "issues/" + owner.OwnerID
	preview := corefixture.ReadRecord[struct {
		Revision     int
		Confirmation string
		Tickets      []struct{ ID, Status string }
	}](t, process, path+"/status-preview?targetStatus=canceled")
	require.Len(t, preview.Tickets, 2)
	require.Equal(t, work.Ticket.ID, preview.Tickets[0].ID)
	require.Equal(t, pending.Ticket.ID, preview.Tickets[1].ID)
	change := struct {
		boardChange
		Confirmation string `json:"confirmation"`
	}{boardChange{"canceled", preview.Revision, "issue-cascade"}, preview.Confirmation}
	statusURL := "/apis/core/v1/" + path + "/status"
	status, body := corefixture.Request(t, http.MethodPost, process.Endpoint, statusURL, "", change)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var receipt struct {
		boardReceipt
		AffectedTickets []struct{ ID, EventID, SessionBindingID string }
	}
	require.NoError(t, json.Unmarshal(body, &receipt))
	require.Equal(t, owner.ID, receipt.SessionBindingID)
	require.Equal(t, "canceled", receipt.Status)
	require.Len(t, receipt.AffectedTickets, 2)
	require.Equal(t, child.ID, receipt.AffectedTickets[0].SessionBindingID)
	require.Empty(t, receipt.AffectedTickets[1].SessionBindingID)
	reopen := boardChange{"active", receipt.Revision, "reopen-issue"}
	readBinding := func(id string) sessionpkg.SessionBinding {
		return corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+id)
	}
	require.Equal(t, "Issue Cancel result lost", lost.next(t))
	boardRequest(t, process, path, reopen, http.StatusConflict)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		binding := readBinding(child.ID)
		if assert.NotNil(collect, binding.Stop) {
			assert.Equal(collect, "observed", binding.Stop.Status)
		}
	}, 5*time.Second, 100*time.Millisecond)
	require.Equal(t, "dispatching", readBinding(owner.ID).Stop.Status)
	process.Stop(t, true)
	lost.open()
	process = fixture.Start()
	status, replay := corefixture.Request(t, http.MethodPost, process.Endpoint, statusURL, "", change)
	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, string(body), string(replay))

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		currentOwner := readBinding(owner.ID)
		currentChild := readBinding(child.ID)
		if assert.NotNil(collect, currentOwner.Stop) {
			assert.Equal(collect, "unknown", currentOwner.Stop.Status)
		}
		if assert.NotNil(collect, currentChild.Archive) {
			assert.Equal(collect, "stop_unconfirmed", currentChild.Archive.LastError)
		}
	}, 15*time.Second, 100*time.Millisecond)
	boardRequest(t, process, path, reopen, http.StatusConflict)
	observeFixtureIdle(t, boundary, owner)
	observeFixtureIdle(t, boundary, child)
	require.Eventually(t, func() bool {
		currentOwner := readBinding(owner.ID)
		currentChild := readBinding(child.ID)
		return currentOwner.Stop.ObservationGap == "stop_quiescent_work_unconfirmed" && currentOwner.Archive == nil &&
			currentChild.Archive == nil && currentChild.LastError == "session_archived"
	}, 15*time.Second, 100*time.Millisecond)
	parentNative, err := boundary.Svc.GetSession(resource.SessionRef{SessionID: owner.SessionID})
	require.NoError(t, err)
	require.False(t, parentNative.Spec.Archived)
	require.Equal(t, owner.SessionUID, parentNative.Metadata.UID)
	childNative, err := boundary.Svc.GetSession(resource.SessionRef{SessionID: child.SessionID})
	require.NoError(t, err)
	require.True(t, childNative.Spec.Archived)
	require.Equal(t, child.SessionUID, childNative.Metadata.UID)
	boardRequest(t, process, path, reopen, http.StatusOK)
	require.Equal(t, "dormant", readBinding(owner.ID).State)
	require.Equal(t, "active", corefixture.ReadRecord[issuepkg.Issue](t, process, path).Status)
	status, replay = corefixture.Request(t, http.MethodPost, process.Endpoint, statusURL, "", change)
	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, string(body), string(replay))
	for _, item := range receipt.AffectedTickets {
		actual := corefixture.ReadRecord[ticketpkg.Ticket](t, process, "tickets/"+item.ID)
		require.Equal(t, "canceled", actual.Status)
		require.Nil(t, actual.StatusContent)
		history := corefixture.Page(t, process, "internal-events?ticketId="+item.ID)
		matches := 0
		for _, row := range history.Items {
			if strings.Contains(string(row), item.EventID) {
				matches++
				require.Contains(t, string(row), receipt.EventID)
				require.Contains(t, string(row), "级联")
				require.Contains(t, string(row), `"requires_delivery":false`)
			}
		}
		require.Equal(t, 1, matches)
	}
	old := corefixture.ReadRecord[ticketpkg.Ticket](t, process, "tickets/"+done.Ticket.ID)
	require.Equal(t, already.Revision, old.Revision)
	require.Equal(t, "completed", old.Status)
	want := map[string]bool{"issue_canceled/" + receipt.EventID: true}
	for _, child := range receipt.AffectedTickets {
		want["ticket_canceled/"+child.EventID] = true
	}
	activity, cursor := issueEvents(t, process, "issueId="+owner.OwnerID+"&limit=2")
	require.NotEmpty(t, cursor)
	for cursor != "" {
		rows, next := issueEvents(t, process, "issueId="+owner.OwnerID+"&limit=2&cursor="+url.QueryEscape(cursor))
		activity = append(activity, rows...)
		cursor = next
	}
	for _, row := range activity {
		if row.Kind == "issue_canceled" || row.Kind == "ticket_canceled" {
			require.True(t, want[row.ID], "unexpected or repeated event %s", row.ID)
			delete(want, row.ID)
		}
	}
	require.Empty(t, want)
	require.Never(t, func() bool { return readBinding(owner.ID).State != "dormant" }, 2*time.Second, 100*time.Millisecond)
	require.Equal(t, "dormant", readBinding(owner.ID).State)
	rpcsMu.Lock()
	defer rpcsMu.Unlock()
	nativeMutations := func(rpcs []string) []string {
		var result []string
		for _, method := range rpcs {
			switch method {
			case "session/create", "session/resume", "session/load", "session/prompt", "session/inject",
				"session/cancel", "session/close", "session/archive", "session/unarchive":
				result = append(result, method)
			}
		}
		return result
	}
	require.Equal(t, []string{"session/cancel"}, nativeMutations(issueRPCs))
	require.Equal(t, []string{"session/cancel", "session/archive"}, nativeMutations(ticketRPCs))
	require.Subset(t, ticketRPCs, []string{"session/get:idle", "session/get:offline"})
	sequence := strings.Join(ticketRPCs, " ")
	require.Regexp(t, `session/cancel .*session/get:idle .*session/archive session/get:offline`, sequence)
	t.Logf("Issue RPCs: %v; Ticket RPCs: %v", issueRPCs, ticketRPCs)
}
