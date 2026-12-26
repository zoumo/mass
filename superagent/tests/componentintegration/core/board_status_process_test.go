package core_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type boardChange struct {
	TargetStatus     string `json:"targetStatus"`
	ExpectedRevision int    `json:"expectedRevision"`
	OperationID      string `json:"operationId"`
}

type boardReceipt struct {
	ID, Status, EventID, SessionBindingID string
	Revision                              int
}

func boardRequest(t *testing.T, process *corefixture.Process, path string, change boardChange, wantStatus int) boardReceipt {
	t.Helper()
	status, body := corefixture.Request(t, http.MethodPost, process.Endpoint, "/apis/core/v1/"+path+"/status", "", change)
	require.Equal(t, wantStatus, status, "%s", body)
	var receipt boardReceipt
	if status == http.StatusOK {
		require.NoError(t, json.Unmarshal(body, &receipt))
		require.NotEmpty(t, receipt.EventID)
		require.Equal(t, change.ExpectedRevision+1, receipt.Revision)
	}
	return receipt
}

func TestBoardActivityPaginationAndReplayAfterRestart(t *testing.T) {
	fixture := corefixture.New(t)
	process := fixture.Start()
	corefixture.SeedBoard(t, fixture)
	db, err := sql.Open("sqlite", filepath.Join(fixture.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,created_at) VALUES
 ('from-mcp','ticket_created','issue','mass-i1','ticket','mass-i1-t3',0,?)`, model.Now())
	require.NoError(t, err)
	ticketPath := "tickets/mass-i1-t3"
	first := boardChange{"active", 1, "first"}
	receipt := boardRequest(t, process, ticketPath, first, 200)
	want := map[string]struct{}{receipt.EventID: {}}
	for revision := 2; revision <= 23; revision++ {
		target := "active"
		if revision%2 == 0 {
			target = "blocked"
		}
		result := boardRequest(t, process, ticketPath, boardChange{target, revision, fmt.Sprintf("move-%d", revision)}, 200)
		want[result.EventID] = struct{}{}
	}
	issue := boardRequest(t, process, "issues/mass-i1", boardChange{"blocked", 1, "issue-move"}, 200)
	boardRequest(t, process, "issues/mass-i2", boardChange{"active", 1, "other-issue-reopen"}, 200)
	foreign := boardRequest(t, process, "tickets/mass-i2-t6", boardChange{"active", 1, "foreign-ticket"}, 200)
	boardRequest(t, process, "tickets/mass-i1-t4", boardChange{"active", 1, "ticket-reopen"}, 200)

	activity, cursor := issueEvents(t, process, "issueId=mass-i1&filter=ticket&limit=10")
	require.Len(t, activity, 10)
	require.NotEmpty(t, cursor)
	newer := boardRequest(t, process, ticketPath, boardChange{"blocked", 24, "after-first-page"}, 200)
	for cursor != "" {
		rows, next := issueEvents(t, process, "issueId=mass-i1&filter=ticket&limit=10&cursor="+url.QueryEscape(cursor))
		activity = append(activity, rows...)
		cursor = next
	}
	require.Len(t, activity, len(want)+2)
	for _, row := range activity {
		require.NotContains(t, row.ID, foreign.EventID)
		require.NotContains(t, row.ID, newer.EventID)
		require.NotContains(t, row.ID, issue.EventID)
		if row.TicketID == "mass-i1-t3" && row.SenderKind == "core" {
			_, id, ok := strings.Cut(row.ID, "/")
			require.True(t, ok)
			require.Contains(t, want, id)
			delete(want, id)
			require.Contains(t, row.Summary, "看板直接操作")
		}
	}
	require.Empty(t, want)
	exact, _ := issueEvents(t, process, "issueId=mass-i1&eventId=ticket_activated/"+receipt.EventID)
	require.Len(t, exact, 1)
	conversation, _ := issueEvents(t, process, "issueId=mass-i1&view=conversation")
	require.Len(t, conversation, 1)
	require.Equal(t, "ticket_created/from-mcp", conversation[0].ID)
	const ticketHistory = "internal-events?ticketId=mass-i1-t3&order=newest&limit=20"
	ticketEvents := corefixture.Page(t, process, ticketHistory)
	require.Len(t, ticketEvents.Items, 20)
	require.NotEmpty(t, ticketEvents.NextCursor)
	more := corefixture.Page(t, process, ticketHistory+"&cursor="+url.QueryEscape(ticketEvents.NextCursor))
	require.Len(t, more.Items, 5)
	require.Contains(t, string(more.Items[len(more.Items)-2]), receipt.EventID)
	require.NotContains(t, string(more.Items[len(more.Items)-2]), "digest")

	process.Stop(t, false)
	process = fixture.Start()
	require.Equal(t, receipt, boardRequest(t, process, ticketPath, first, 200))
	boardRequest(t, process, ticketPath, boardChange{"blocked", 1, "first"}, 409)
	boardRequest(t, process, "issues/mass-i1", first, 409)
	current := corefixture.ReadRecord[ticketpkg.Ticket](t, process, ticketPath)
	require.Equal(t, "blocked", current.Status)
	require.Equal(t, 25, current.Revision)
	require.Empty(t, current.CurrentSessionBindingID)
	require.Nil(t, current.StatusContent)
	require.Equal(t, "blocked", corefixture.ReadRecord[issuepkg.Issue](t, process, "issues/mass-i1").Status)
	var count, unexpected, bindings int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*),
 sum(CASE WHEN requires_delivery OR delivery_status IS NOT NULL OR attempts<>'[]' OR sent_at IS NOT NULL THEN 1 ELSE 0 END)
 FROM internal_events WHERE internal_info->>'$.source'='board'`).Scan(&count, &unexpected))
	require.Equal(t, 28, count)
	require.Zero(t, unexpected)
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM session_bindings WHERE role IN ('issue','ticket')").Scan(&bindings))
	require.Zero(t, bindings)
}

func TestBoardMetadataWithExistingSessionDoesNotDispatch(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	var mutations atomic.Int32
	endpoint := corefixture.DropRPCResponse(t, boundary.URL, func(method string) bool {
		switch method {
		case "session/create", "session/resume", "session/load", "session/prompt", "session/inject",
			"session/cancel", "session/close", "session/archive", "session/unarchive":
			mutations.Add(1)
		}
		return false
	}, func() {})
	fixture := corefixture.New(t)
	fixture.ConfigureExecution(endpoint)
	process := fixture.Start()
	owner, token := workBoundaryIssue(t, fixture, process)
	create := corefixture.TicketInput(fixture.Dir, "board-with-session")
	create.Content = corefixture.WorkContent("Existing Ticket work")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", create)
	binding := corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "sent")
	ticketPath := "tickets/" + work.Ticket.ID
	bindingPath := "session-bindings/" + binding.ID
	binding = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)

	before := mutations.Load()
	blocked := boardRequest(t, process, ticketPath, boardChange{"blocked", work.Ticket.Revision, "board-block"}, 200)
	boardRequest(t, process, ticketPath, boardChange{"active", blocked.Revision, "board-unanswered"}, 409)
	require.Never(t, func() bool { return mutations.Load() != before }, time.Second, 25*time.Millisecond)
	require.Equal(t, binding, corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath))

	reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, process, corefixture.RoleToken(t, fixture, binding), "reply_issue",
		ticketpkg.ReplyIssueRequest{OperationID: "explicit-reply", Content: corefixture.MarkdownReply("Existing work answered")})
	corefixture.WaitWorkEvent(t, process, reply.EventID, "sent")

	before = mutations.Load()
	binding = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
	boardRequest(t, process, ticketPath, boardChange{"active", blocked.Revision, "board-unanswered"}, 200)
	issuePath := "issues/" + owner.OwnerID
	issue := corefixture.ReadRecord[issuepkg.Issue](t, process, issuePath)
	changed := boardRequest(t, process, issuePath, boardChange{"blocked", issue.Revision, "board-block-issue"}, 200)
	boardRequest(t, process, issuePath, boardChange{"active", changed.Revision, "board-unblock-issue"}, 200)
	require.Never(t, func() bool { return mutations.Load() != before }, time.Second, 25*time.Millisecond)
	require.Equal(t, binding, corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath))
}

func TestBoardReopenRestoresUnassignedBindingWithoutDispatch(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	fixture := corefixture.New(t)
	fixture.ConfigureExecution(boundary.URL)
	process := fixture.Start()
	_, token := workBoundaryIssue(t, fixture, process)
	created := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", corefixture.TicketInput(fixture.Dir, "unassigned"))
	path := "tickets/" + created.Ticket.ID
	read := func(id string) sessionpkg.SessionBinding {
		return corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+id)
	}
	original := read(created.Ticket.CurrentSessionBindingID)
	require.Equal(t, "unassigned", original.State)
	active := boardRequest(t, process, path, boardChange{"active", created.Ticket.Revision, "activate"}, 200)
	require.Equal(t, original, read(original.ID))
	done := boardRequest(t, process, path, boardChange{"completed", active.Revision, "done"}, 200)
	require.Empty(t, done.SessionBindingID)
	require.Equal(t, "unassigned_terminal", read(original.ID).RetiredReason)
	reopen := boardChange{"active", done.Revision, "reopen"}
	receipt := boardRequest(t, process, path, reopen, 200)
	require.Equal(t, receipt, boardRequest(t, process, path, reopen, 200))
	ticket := corefixture.ReadRecord[ticketpkg.Ticket](t, process, path)
	next := read(ticket.CurrentSessionBindingID)
	require.Equal(t, "unassigned", next.State)
	require.Equal(t, original.ID, next.PreviousSessionBindingID)
	require.Equal(t, original.Generation+1, next.Generation)
	require.Equal(t, original.RuntimeRef, next.RuntimeRef)
	require.Equal(t, original.Config, next.Config)
	require.Empty(t, next.StartEventID)
	require.Empty(t, next.SessionUID)
	require.Empty(t, corefixture.WorkEvents(t, process, "ticket_session_started"))
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.StartRequest("explicit", ticket))
	require.Equal(t, next.ID, work.SessionBinding.ID)
	corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "sent")
}

func TestBoardTicketStopsThenArchivesOnQuiescentReadback(t *testing.T) {
	for _, scenario := range []struct {
		target, stopStatus string
		dropStop           bool
	}{
		{target: "completed", stopStatus: "observed"},
		{target: "canceled", stopStatus: "unknown", dropStop: true},
	} {
		t.Run(scenario.target, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			var cancels, archives, dropped, activity atomic.Int32
			var watch atomic.Bool
			lostStop := newReconciliationGate(t, 1)
			defer lostStop.open()
			endpoint := corefixture.DropRPCResponse(t, boundary.URL, func(method string) bool {
				switch method {
				case "session/cancel":
					return cancels.Add(1) == 1 && scenario.dropStop
				case "session/archive":
					return archives.Add(1) == 1
				case "session/create", "session/resume", "session/load", "session/prompt", "session/inject", "session/unarchive":
					if watch.Load() {
						activity.Add(1)
					}
				}
				return false
			}, func() {
				if dropped.Add(1) == 1 && scenario.dropStop {
					lostStop.enter("cancel")
				}
			})
			fixture := corefixture.New(t)
			fixture.ConfigureExecution(endpoint)
			process := fixture.Start()
			owner, token := workBoundaryIssue(t, fixture, process)
			create := corefixture.TicketInput(fixture.Dir, "terminal-ticket")
			create.Content = corefixture.WorkContent("Start original work")
			work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", create)
			binding := corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
			oldToken := corefixture.RoleToken(t, fixture, binding)
			corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "sent")
			observeFixtureState(t, boundary, binding, events.Running)
			watch.Store(true)

			ticketPath, bindingPath := "tickets/"+work.Ticket.ID, "session-bindings/"+binding.ID
			change := boardChange{scenario.target, work.Ticket.Revision, "terminal-ticket"}
			receipt := boardRequest(t, process, ticketPath, change, 200)
			require.Equal(t, binding.ID, receipt.SessionBindingID)
			reopen := boardChange{"active", receipt.Revision, "reopen-ticket"}
			if scenario.dropStop {
				require.Equal(t, "cancel", lostStop.next(t))
				dispatching := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
				require.Equal(t, "dispatching", dispatching.Stop.Status)
				boardRequest(t, process, ticketPath, reopen, 409)
				process.Stop(t, true)
				lostStop.open()
				watch.Store(false)
				process = fixture.Start()
				corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready")
				watch.Store(true)
			}
			require.Eventually(t, func() bool {
				current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
				return current.Stop != nil && current.Stop.Status == scenario.stopStatus &&
					current.Archive != nil && current.Archive.LastError == "stop_unconfirmed"
			}, 10*time.Second, 50*time.Millisecond)
			require.EqualValues(t, 1, cancels.Load())
			require.Zero(t, archives.Load())
			boardRequest(t, process, ticketPath, reopen, 409)
			ticket := corefixture.ReadRecord[ticketpkg.Ticket](t, process, ticketPath)
			require.Nil(t, ticket.StatusContent)
			issue := startRoleMCPAt(t, fixture, owner, process.Endpoint)
			mcpWorkError(t, issue, "reopen_ticket", "failed_precondition", reopenRequest("pending-cleanup", ticket))
			require.Equal(t, receipt, boardRequest(t, process, ticketPath, change, 200))
			boardRequest(t, process, ticketPath, reopen, 409)
			require.Zero(t, archives.Load())
			observeFixtureIdle(t, boundary, binding)
			require.Eventually(t, func() bool {
				current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
				return current.LastError == "session_archived" && current.Archive == nil
			}, 10*time.Second, 50*time.Millisecond)
			ref := resource.SessionRef{SessionID: binding.SessionID}
			archived, err := boundary.Svc.GetSession(ref)
			require.NoError(t, err)
			require.True(t, archived.Spec.Archived)
			require.Equal(t, binding.SessionUID, archived.Metadata.UID)
			require.Equal(t, "offline", string(archived.Status.State))
			status, data := corefixture.RequestMCPTool(t, process.Endpoint, "get_ticket", oldToken, struct{}{})
			errorCode(t, status, data, http.StatusConflict, "stale_binding")
			require.EqualValues(t, 1, archives.Load())
			wantDropped := int32(1)
			if scenario.dropStop {
				wantDropped++
			}
			require.Equal(t, wantDropped, dropped.Load())
			boardRequest(t, process, ticketPath, reopen, 200)
			require.Equal(t, receipt, boardRequest(t, process, ticketPath, change, 200))
			require.Equal(t, "active", corefixture.ReadRecord[ticketpkg.Ticket](t, process, ticketPath).Status)
			history := corefixture.Page(t, process, "internal-events?ticketId="+work.Ticket.ID)
			terminalRows := 0
			for _, row := range history.Items {
				if strings.Contains(string(row), receipt.EventID) {
					terminalRows++
					require.Contains(t, string(row), `"requires_delivery":false`)
				}
			}
			require.Equal(t, 1, terminalRows)
			require.Never(t, func() bool { return archives.Load() != 1 || cancels.Load() != 1 || activity.Load() != 0 }, time.Second, 25*time.Millisecond)
			watch.Store(false)
			active := corefixture.ReadRecord[ticketpkg.Ticket](t, process, ticketPath)
			followup := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.StartRequest("new-work", active))
			corefixture.WaitWorkEvent(t, process, followup.NotificationEventID, "sent")
			current := corefixture.WaitBinding(t, process, "ticket", binding.ID, "ready")
			require.Equal(t, followup.NotificationEventID, current.StartEventID)
			require.Equal(t, receipt, boardRequest(t, process, ticketPath, change, 200))
			require.EqualValues(t, 1, cancels.Load())
			require.EqualValues(t, 1, archives.Load())
		})
	}
}

func TestBoardTerminalWhileTicketCreateIsInFlight(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	var gateNextCreate atomic.Bool
	var dropped, cancels, archives atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	endpoint := corefixture.ProxyRPC(t, boundary.URL, func(method string, _ func()) bool {
		switch method {
		case "session/create":
			if gateNextCreate.CompareAndSwap(true, false) {
				close(started)
				<-release
				return true
			}
		case "session/cancel":
			cancels.Add(1)
		case "session/archive":
			archives.Add(1)
		}
		return false
	}, func() { dropped.Add(1) })
	fixture := corefixture.New(t)
	fixture.ConfigureExecution(endpoint)
	process := fixture.Start()
	_, token := workBoundaryIssue(t, fixture, process)
	create := corefixture.TicketInput(fixture.Dir, "finish-during-create")
	create.Content = corefixture.WorkContent("Do not dispatch this request")
	gateNextCreate.Store(true)
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", create)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("expected in-flight Ticket Session create")
	}
	ticketPath, bindingPath := "tickets/"+work.Ticket.ID, "session-bindings/"+work.SessionBinding.ID
	receipt := boardRequest(t, process, ticketPath, boardChange{"completed", work.Ticket.Revision, "finish-during-create"}, 200)
	require.Equal(t, work.SessionBinding.ID, receipt.SessionBindingID)
	pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
	require.True(t, pending.PreparationStarted)
	require.Empty(t, pending.SessionUID)
	require.NotNil(t, pending.Archive)
	require.Zero(t, archives.Load())
	require.Zero(t, cancels.Load())
	corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "superseded")
	close(release)
	var resolved sessionpkg.SessionBinding
	require.Eventually(t, func() bool {
		resolved = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
		return resolved.SessionUID != "" && resolved.Archive != nil && resolved.Archive.LastError == "stop_unconfirmed"
	}, 10*time.Second, 50*time.Millisecond)
	require.EqualValues(t, 1, cancels.Load())
	require.Zero(t, archives.Load())
	observeFixtureIdle(t, boundary, resolved)
	var finished sessionpkg.SessionBinding
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, bindingPath)
		assert.Equal(check, "session_archived", current.LastError, "stop=%+v archive=%+v", current.Stop, current.Archive)
		assert.Nil(check, current.Archive)
		finished = current
	}, 15*time.Second, 50*time.Millisecond)
	require.NotEmpty(t, finished.SessionUID)
	require.Equal(t, "dormant", finished.State)
	require.EqualValues(t, 1, dropped.Load())
	require.EqualValues(t, 1, archives.Load())
	archived, err := boundary.Svc.GetSession(resource.SessionRef{SessionID: finished.SessionID})
	require.NoError(t, err)
	require.True(t, archived.Spec.Archived)
	require.Equal(t, finished.SessionUID, archived.Metadata.UID)
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Empty(t, boundary.Driver.Inputs[finished.SessionID])
}
