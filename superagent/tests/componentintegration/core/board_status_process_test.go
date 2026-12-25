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

	"github.com/stretchr/testify/require"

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
	ID, Status, EventID string
	Revision            int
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
 ('from-mcp','ticket_created','issue','mass-i1','ticket','mass-i1-t1',0,?)`, model.Now())
	require.NoError(t, err)
	ticketPath := "tickets/mass-i1-t1"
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
	foreign := boardRequest(t, process, "tickets/mass-i2-t1", boardChange{"active", 1, "foreign-ticket"}, 200)
	boardRequest(t, process, "tickets/mass-i1-t2", boardChange{"active", 1, "ticket-reopen"}, 200)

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
		if row.TicketID == "mass-i1-t1" && row.SenderKind == "core" {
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
	const ticketHistory = "internal-events?ticketId=mass-i1-t1&order=newest&limit=20"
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
