package core_test

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type internalEventRow struct {
	ID, Kind, Status, SentAt string
	InternalInfo, Content    json.RawMessage
}

func internalRows(t *testing.T, f *corefixture.Fixture, where string, args ...any) []internalEventRow {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), `SELECT event_id,kind,coalesce(delivery_status,''),COALESCE(sent_at,''),internal_info,content
 FROM internal_events WHERE `+where+` ORDER BY rowid`, args...)
	require.NoError(t, err)
	defer rows.Close()
	var result []internalEventRow
	for rows.Next() {
		var d internalEventRow
		var body, content []byte
		require.NoError(t, rows.Scan(&d.ID, &d.Kind, &d.Status, &d.SentAt, &body, &content))
		d.InternalInfo, d.Content = body, content
		result = append(result, d)
	}
	require.NoError(t, rows.Err())
	return result
}

func waitInternalEvent(t *testing.T, f *corefixture.Fixture, id, status string) internalEventRow {
	t.Helper()
	var row internalEventRow
	require.Eventually(t, func() bool {
		rows := internalRows(t, f, "event_id=?", id)
		if len(rows) == 1 && rows[0].Status == status {
			row = rows[0]
			return true
		}
		return false
	}, 7*time.Second, 25*time.Millisecond, "%s should be %s", id, status)
	return row
}

func internalBatchJSON(t *testing.T, text string) string {
	t.Helper()
	if strings.HasPrefix(text, "{") {
		return text
	}
	title, fenced, ok := strings.Cut(text, "\n\n```json\n")
	require.True(t, ok, "missing fenced JSON in %q", text)
	require.Regexp(t, `^# (Router|Issue|Ticket) Session 输入$`, title)
	header, sections, ok := strings.Cut(fenced, "\n```\n")
	require.True(t, ok, "missing closing JSON fence in %q", text)
	require.NotContains(t, sections, "\n```json\n")
	return header
}

func readTicketBatchSnapshot(t *testing.T, text string) *ticketpkg.Ticket {
	t.Helper()
	var batch struct {
		Ticket *ticketpkg.Ticket `json:"ticket"`
	}
	require.NoError(t, json.Unmarshal([]byte(internalBatchJSON(t, text)), &batch))
	return batch.Ticket
}

func decodeInternalBatch(t *testing.T, call nativeSubmitCall, ids ...string) []corefixture.InternalEvent {
	t.Helper()
	var batch struct {
		Events []corefixture.InternalEvent `json:"events"`
	}
	require.LessOrEqual(t, len(call.text), 64*1024)
	header := internalBatchJSON(t, call.text)
	require.NoError(t, json.Unmarshal([]byte(header), &batch))
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(header), &wire))
	require.NotContains(t, wire, "sender")
	require.NotContains(t, wire, "recipient")
	if len(wire) > 1 {
		require.Len(t, wire, 2)
		require.True(t, wire["issue"] != nil || wire["ticket"] != nil)
	}
	var wireEvents []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wire["events"], &wireEvents))
	for _, event := range wireEvents {
		require.NotContains(t, event, "sender")
		require.NotContains(t, event, "recipient")
	}
	if ids != nil {
		var actual []string
		for _, event := range batch.Events {
			actual = append(actual, event.ID)
		}
		require.Equal(t, ids, actual)
	}
	return batch.Events
}

func supplementTicket(t *testing.T, issue *roleMCPClient, ticket *ticketpkg.Ticket, operation, text string) string {
	t.Helper()
	request := corefixture.TicketLifecycle(operation, *ticket)
	request.Content = corefixture.WorkContent(text)
	receipt := mcpWork[ticketpkg.WorkReceipt](t, issue, "supplement_ticket", request)
	*ticket = receipt.Ticket
	return receipt.NotificationEventID
}

const eventClock = "SUPERAGENT_TEST_INTERNAL_EVENT_CLOCK"

func startBatchCore(t *testing.T, f *corefixture.Fixture) *corefixture.Process {
	t.Helper()
	path := filepath.Join(f.Dir, eventClock)
	corefixture.WriteFile(t, path, "live")
	return f.Start(eventClock + "=" + path)
}

func TestInternalEventRoundCoalescesThreeTickets(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := startBatchCore(t, f)
	issue, _ := startReminderIssue(t, f, p, peer)
	_, stamp := processClock(t, f, eventClock)
	for ticketIndex, scenario := range []struct {
		count int
		wake  bool
	}{
		{count: 8},
		{count: 7, wake: true},
		{count: 7},
	} {
		prefix := "round-" + strconv.Itoa(ticketIndex)
		request := corefixture.TicketInput(f.Dir, prefix)
		request.Content = corefixture.WorkContent("Start")
		work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", request)
		binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
		start := peer.next(t, "turn/start")
		decodeInternalBatch(t, start, binding.StartEventID)
		var ids []string
		method := "thread/inject_items"
		for index := range scenario.count {
			offset := -time.Duration(scenario.count-index) * time.Hour
			if index == 2 {
				offset -= 24 * time.Hour
			}
			stamp(offset)
			op := prefix + "-" + strconv.Itoa(index)
			if scenario.wake && index == 3 {
				work = mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest(op, work.Ticket))
				ids = append(ids, work.NotificationEventID)
				method = "turn/start"
			} else {
				ids = append(ids, supplementTicket(t, issue, &work.Ticket, op, op))
			}
		}
		start.accept()
		call := peer.next(t, method)
		require.Equal(t, peer.nativeID(t, binding.SessionID), call.session)
		decodeInternalBatch(t, call, ids...)
		call.accept()
		for _, id := range ids {
			require.NotEmpty(t, waitInternalEvent(t, f, id, "sent").SentAt)
		}
	}
	peer.quiet(t, 1100*time.Millisecond)
}

func TestInternalEventBatchProcess(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := startBatchCore(t, f)
	issue, _ := startReminderIssue(t, f, p, peer)
	work, binding, start := startReminderWorker(t, f, p, peer, issue)
	role := startRoleMCP(t, f, binding)
	var ids []string
	for i := range 21 {
		id := "context-" + strconv.Itoa(i)
		ids = append(ids, supplementTicket(t, issue, &work.Ticket, id, id))
	}
	start.accept()
	first := peer.next(t, "thread/inject_items")
	require.Equal(t, peer.nativeID(t, binding.SessionID), first.session)
	decodeInternalBatch(t, first, ids[:20]...)
	waitInternalEvent(t, f, ids[0], "dispatching")
	waitInternalEvent(t, f, ids[20], "pending")
	late := supplementTicket(t, issue, &work.Ticket, "post-scan", "Arrived after dispatch")
	waitInternalEvent(t, f, late, "pending")
	peer.quiet(t, 1100*time.Millisecond)
	first.accept()
	second := peer.next(t, "thread/inject_items")
	require.Equal(t, peer.nativeID(t, binding.SessionID), second.session)
	secondEvents := decodeInternalBatch(t, second, ids[20], late)

	// Fill the first batch so even a truncated ninth event cannot fit.
	// Measure the real one-event envelope, including the generated ID.
	var sample struct {
		Events []json.RawMessage `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(internalBatchJSON(t, second.text)), &sample))
	eventSize := len(sample.Events[0])
	envelope := len(second.text) - eventSize - len(sample.Events[1]) - 1
	require.Equal(t, corefixture.WorkContent("context-20"), secondEvents[0].Content)
	padding := (64*1024-envelope-7)/8 - (eventSize - len("context-20"))
	payload := strings.Repeat("x", padding)
	var large []string
	for i := range 9 {
		large = append(large, supplementTicket(t, issue, &work.Ticket, "bytes-"+strconv.Itoa(i), payload))
	}
	second.accept()
	for _, id := range append(ids, late) {
		require.NotEmpty(t, waitInternalEvent(t, f, id, "sent").SentAt)
	}
	fullBatch := peer.next(t, "thread/inject_items")
	require.GreaterOrEqual(t, len(fullBatch.text), 64*1024-7)
	for _, event := range decodeInternalBatch(t, fullBatch, large[:8]...) {
		require.False(t, event.Truncated)
		require.Equal(t, corefixture.WorkContent(payload), event.Content)
	}
	fullBatch.accept()
	lastCall := peer.next(t, "thread/inject_items")
	last := decodeInternalBatch(t, lastCall, large[8])[0]
	require.False(t, last.Truncated)
	require.Equal(t, corefixture.WorkContent(payload), last.Content)

	text := strings.Repeat("界", 3000)
	long := supplementTicket(t, issue, &work.Ticket, "long-context", text)
	action := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("batched-work", work.Ticket))
	lastCall.accept()
	waitInternalEvent(t, f, large[8], "sent")
	mixed := peer.next(t, "turn/start")
	mixedEvents := decodeInternalBatch(t, mixed, long, action.NotificationEventID)
	require.Equal(t, "context_supplement", mixedEvents[0].Kind)
	require.Equal(t, "ticket_session_update", mixedEvents[1].Kind)
	require.True(t, mixedEvents[0].Truncated)
	require.Empty(t, mixedEvents[0].InternalInfo)
	require.Nil(t, mixedEvents[0].Content)
	full := mcpWork[corefixture.InternalEvent](t, role, "get_internal_event", map[string]string{"event_id": long})
	require.Equal(t, corefixture.WorkContent(text), full.Content)
	mixed.accept()
	waitInternalEvent(t, f, action.NotificationEventID, "sent")
	peer.quiet(t, 250*time.Millisecond)
	t.Log("Serialized count- and byte-limited batches through Inject and submitted mixed items with StartOrSteer. Full UTF-8 content remained available through MCP.")
}

func TestInternalEventRestartAfterLostReceipt(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	var drop atomic.Bool
	drop.Store(true)
	var injects atomic.Int32
	dropped := make(chan struct{}, 1)
	proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
		if method != "session/inject" {
			return false
		}
		injects.Add(1)
		return drop.Swap(false)
	}, func() { dropped <- struct{}{} })
	f, operatorFile := corefixture.EventFixture(t, proxy)
	gate := t.TempDir()
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, binding, start := startReminderWorker(t, f, p, peer, issue)
	start.accept()
	waitInternalEvent(t, f, binding.StartEventID, "sent")
	submitObservationReply(t, f, p, binding, "before-supplements")
	deliverReminderTestReply(t, p, peer, owner)
	p.Stop(t, false)
	scanGate := t.TempDir()
	p = f.Start("SUPERAGENT_TEST_COORDINATE_GATE_DIR="+scanGate, "SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	releaseScan := func() { corefixture.WriteFile(t, filepath.Join(scanGate, "release"), "released") }
	t.Cleanup(releaseScan)
	corefixture.WaitBinding(t, p, "ticket", binding.ID, "ready")
	corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready")
	corefixture.WriteFile(t, filepath.Join(scanGate, "hold"), "hold")
	waitWorkGate(t, scanGate, "coordinate_before_scan")
	first := supplementTicket(t, issue, &work.Ticket, "lost-first", "First")
	second := supplementTicket(t, issue, &work.Ticket, "lost-second", "Second")
	releaseScan()
	call := peer.next(t, "thread/inject_items")
	require.Equal(t, peer.nativeID(t, binding.SessionID), call.session)
	decodeInternalBatch(t, call, first, second)
	call.accept()
	select {
	case <-dropped:
	case <-time.After(5 * time.Second):
		t.Fatal("massd response was not dropped")
	}
	waitWorkGate(t, gate, "internal_event_before_settlement")
	for _, id := range []string{first, second} {
		require.Empty(t, corefixture.WaitWorkEvent(t, p, id, "dispatching").SentAt)
	}
	require.EqualValues(t, 1, injects.Load(), "MASS Inject calls before Core exits")
	// An independent request should pass the lost batch.
	pending := supplementTicket(t, issue, &work.Ticket, "waiting", "Waiting")
	require.Empty(t, corefixture.WaitWorkEvent(t, p, pending, "pending").SentAt)
	p.Stop(t, true)

	p = f.Start()
	rebound := corefixture.WaitBinding(t, p, "ticket", binding.ID, "ready")
	require.Equal(t, binding.ID, rebound.ID)
	require.Equal(t, binding.SessionID, rebound.SessionID)
	require.Equal(t, binding.SessionUID, rebound.SessionUID)
	next := peer.next(t, "thread/inject_items")
	require.Equal(t, peer.nativeID(t, binding.SessionID), next.session)
	decodeInternalBatch(t, next, pending)
	next.accept()
	corefixture.WaitWorkEvent(t, p, pending, "sent")
	peer.quiet(t, 1300*time.Millisecond)
	require.EqualValues(t, 2, injects.Load())
	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", binding.ID, "ready")
	peer.quiet(t, 1200*time.Millisecond)
	require.EqualValues(t, 2, injects.Load(), "restart retains the deferral")
	for _, id := range []string{first, second} {
		require.Empty(t, corefixture.WaitWorkEvent(t, p, id, "dispatching").SentAt)
	}
	operator, err := os.ReadFile(operatorFile)
	require.NoError(t, err)
	path := "/apis/core/v1/session-bindings/" + binding.ID + "/recoveries"
	retry := map[string]any{
		"operationId": "retry-lost-batch", "mode": "retry", "acceptPossibleDuplicate": true,
		"reconciliation": "Verified the original Session and reviewed both unsettled IDs",
	}
	recoverBatch := func() sessionpkg.Recovery {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, path, strings.TrimSpace(string(operator)), retry)
			if corefixture.RecoveryContention(status, data) != "" && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
				continue
			}
			require.Equal(t, http.StatusOK, status, "%s", data)
			var result sessionpkg.Recovery
			require.NoError(t, json.Unmarshal(data, &result))
			require.Equal(t, "completed", result.Status)
			return result
		}
	}
	recovery := recoverBatch()
	require.Equal(t, binding.SessionUID, recovery.SessionUID)
	recovered := peer.next(t, "thread/inject_items")
	require.Equal(t, peer.nativeID(t, binding.SessionID), recovered.session)
	require.Equal(t, call.text, recovered.text)
	recovered.accept()
	ids := []string{first, second, pending}
	sentAt := make(map[string]string, len(ids))
	for _, id := range ids {
		sentAt[id] = corefixture.WaitWorkEvent(t, p, id, "sent").SentAt
		require.NotEmpty(t, sentAt[id])
	}
	require.Equal(t, recovery, recoverBatch())
	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", binding.ID, "ready")
	for _, id := range ids {
		require.Equal(t, sentAt[id], corefixture.WaitWorkEvent(t, p, id, "sent").SentAt)
	}
	peer.quiet(t, 400*time.Millisecond)
	require.EqualValues(t, 3, injects.Load(), "MASS Inject calls after restarting with settled events")
	t.Log("Dropped massd acceptance after the native reply, killed Core before settlement, and recovered dispatching and pending IDs. A final restart skipped sent items.")
}

func TestInternalEventRetiredSessionBinding(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	work, old, start := startReminderWorker(t, f, p, peer, issue)
	start.accept()
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	first := supplementTicket(t, issue, &work.Ticket, "retire-dispatching", "Dispatching")
	held := peer.next(t, "thread/inject_items")
	decodeInternalBatch(t, held, first)
	waitInternalEvent(t, f, first, "dispatching")
	pending := supplementTicket(t, issue, &work.Ticket, "retire-pending", "Pending")
	waitInternalEvent(t, f, pending, "pending")
	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("retire", work.Ticket))
	held.accept()
	for _, id := range []string{first, pending} {
		require.Empty(t, waitInternalEvent(t, f, id, "superseded").SentAt)
	}
	_ = corefixture.WaitObservedStop(t, p, "session-bindings", work.SessionBinding.ID)
	release := corefixture.RecoveryFor("release-retired-ticket", "replace", old.ID)
	release.StopRuntime = true
	require.Equal(t, "runtime_stopped", corefixture.RecoverRoleBinding(t, p, operatorFile, release).Close.Method)
	p.Stop(t, false)
	// Exercise startup's authority check independently of the retirement
	// transaction, which has already superseded both items above.
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	res, err := db.ExecContext(t.Context(), "UPDATE internal_events SET delivery_status='dispatching' WHERE event_id=?", first)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, db.Close())
	p = f.Start()
	waitInternalEvent(t, f, first, "superseded")
	corefixture.WaitBinding(t, p, "issue", old.IssueID, "ready")
	reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopenRequest("reopen", corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+canceled.Ticket.ID)))
	replacement := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("replace", reopened.Ticket))
	require.NotEqual(t, work.SessionBinding.ID, replacement.SessionBinding.ID)
	b := corefixture.WaitBinding(t, p, "ticket", replacement.SessionBinding.ID, "ready")
	require.NotEqual(t, old.SessionID, b.SessionID)
	onlyStart := peer.next(t, "turn/start")
	decodeInternalBatch(t, onlyStart, replacement.SessionBinding.StartEventID)
	onlyStart.accept()
	corefixture.WaitWorkEvent(t, p, replacement.SessionBinding.StartEventID, "sent")
	peer.quiet(t, 400*time.Millisecond)
	for _, id := range []string{first, pending} {
		waitInternalEvent(t, f, id, "superseded")
	}
	t.Log("A late acceptance kept the old row superseded. Startup independently fenced a stale dispatching fixture. Ticket Session replacement replayed neither item from the retired SessionBinding.")
}

func TestInternalEventParticipantMCP(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	other, _ := nativeWorkIssue(t, f, p, peer, router, "foreign")
	foreign := startRoleMCP(t, f, other)
	work, b, start := startReminderWorker(t, f, p, peer, issue)
	ticket := startRoleMCP(t, f, b)
	type page struct {
		Events []map[string]any `json:"events"`
		Next   string           `json:"nextCursor"`
	}
	list := "list_internal_events"
	get := "get_internal_event"
	own := map[string]string{"ticketId": work.Ticket.ID}
	history := mcpWork[page](t, issue, list, own)
	require.Equal(t, mcpWork[page](t, ticket, list, map[string]string{}), history)
	require.Len(t, history.Events, 2)
	created := history.Events[1]
	require.Equal(t, "ticket_created", created["kind"])
	require.Equal(t, owner.OwnerID, created["sender_id"])
	require.Equal(t, b.OwnerID, created["receiver_id"])
	require.Equal(t, false, created["requires_delivery"])
	require.Nil(t, created["delivery_status"])
	require.Nil(t, created["sent_at"])
	require.Equal(t, created, mcpWork[map[string]any](t, issue, get, map[string]any{"event_id": created["event_id"]}))
	for _, caller := range []*roleMCPClient{foreign, ticket, router} {
		require.Equal(t, history, mcpWork[page](t, caller, list, own))
	}
	for _, caller := range []*roleMCPClient{foreign, router} {
		defaults := mcpWork[page](t, caller, list, struct{}{})
		require.NotEmpty(t, defaults.Events)
		for _, event := range defaults.Events {
			require.NotEqual(t, b.OwnerID, event["sender_id"])
			require.NotEqual(t, b.OwnerID, event["receiver_id"])
		}
	}
	for _, args := range []map[string]any{
		{"issueId": owner.OwnerID, "ticketId": b.OwnerID},
		{"issueId": ""},
		{"ticketId": nil},
		{"cursor": "!"},
		{"limit": 0},
		{"limit": 201},
	} {
		mcpWorkError(t, router, list, "invalid_argument", args)
	}
	mcpWorkError(t, ticket, list, "not_found", map[string]string{"issueId": b.OwnerID})
	mcpWorkError(t, ticket, list, "not_found", map[string]string{"ticketId": owner.OwnerID})
	mcpWorkError(t, router, get, "not_found", map[string]string{"event_id": "missing"})
	mcpWorkError(t, ticket, get, "invalid_argument", struct{}{})
	var items []string
	for i := range 7 {
		id := "private-" + strconv.Itoa(i)
		items = append(items, supplementTicket(t, issue, &work.Ticket, id, id))
	}
	start.accept()
	call := peer.next(t, "thread/inject_items")
	decodeInternalBatch(t, call, items...)
	var info struct{ Digest string }
	require.NoError(t, json.Unmarshal(waitInternalEvent(t, f, items[6], "dispatching").InternalInfo, &info))
	require.NotEmpty(t, info.Digest)
	require.NotContains(t, call.text, info.Digest)
	require.NotContains(t, call.text, "internal_info")
	call.accept()
	waitInternalEvent(t, f, items[6], "sent")
	recent := mcpWork[page](t, ticket, list, map[string]string{})
	require.Len(t, recent.Events, 5)
	require.NotEmpty(t, recent.Next)
	for i, event := range recent.Events {
		require.Equal(t, items[6-i], event["event_id"])
		require.NotContains(t, event, "internal_info")
		require.NotContains(t, event, "body")
		require.Equal(t, owner.OwnerID, event["sender_id"])
	}
	detail := map[string]string{"event_id": items[6]}
	require.Equal(t, recent.Events[0], mcpWork[map[string]any](t, issue, get, detail))
	for _, caller := range []*roleMCPClient{foreign, router, ticket} {
		require.Equal(t, recent.Events[0], mcpWork[map[string]any](t, caller, get, detail))
	}
	detail["ticketId"] = "unrelated"
	require.Equal(t, recent.Events[0], mcpWork[map[string]any](t, issue, get, detail))
	issueHistory := mcpWork[page](t, issue, list, struct{}{})
	require.Equal(t, issueHistory, mcpWork[page](t, foreign, list, map[string]string{"issueId": owner.OwnerID}))
	require.Equal(t, recent.Events, issueHistory.Events)
	require.NotEmpty(t, issueHistory.Next)
	mcpWorkError(t, ticket, list, "invalid_argument", map[string]string{"issueId": other.OwnerID, "cursor": issueHistory.Next})
	mcpWorkError(t, router, list, "invalid_argument", map[string]string{"issueId": owner.OwnerID, "cursor": recent.Next})
	mcpWorkError(t, issue, list, "invalid_argument", map[string]string{"cursor": recent.Next})
	next := mcpWork[page](t, ticket, list, map[string]string{"cursor": recent.Next})
	require.Equal(t, next, mcpWork[page](t, foreign, list, map[string]string{"ticketId": b.OwnerID, "cursor": recent.Next}))
	require.Len(t, next.Events, 4)
	require.Equal(t, items[1], next.Events[0]["event_id"])
	require.Equal(t, created, next.Events[3])
	require.Empty(t, next.Next)
	peer.quiet(t, 300*time.Millisecond)
}

func TestInternalEventReplacementReadsOwnParticipant(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"issue", "ticket"} {
		t.Run(role, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			endpoint, _ := startEventTestMassd(t, peer)
			var historyRequests atomic.Int32
			endpoint = corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
				if method != "session/history" {
					return "", "", false
				}
				historyRequests.Add(1)
				return "unavailable", "fixture_native_history_disabled", true
			}, nil)
			f, operatorFile := corefixture.EventFixture(t, endpoint)
			p := f.Start()
			issue, owner := startReminderIssue(t, f, p, peer)
			work, binding, start := startReminderWorker(t, f, p, peer, issue)
			start.accept()
			corefixture.WaitWorkEvent(t, p, binding.StartEventID, "sent")
			old, prior, identity := owner, issue, owner.OwnerID
			if role == "ticket" {
				old, prior = binding, startRoleMCP(t, f, binding)
			}
			db := issueRecoveryDB(t, f)
			create := corefixture.TicketInput(f.Dir, "create-1")
			var created ticketpkg.WorkReceipt
			if role == "issue" {
				created = mcpWork[ticketpkg.WorkReceipt](t, prior, "create_ticket", create)
			}
			_, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts,refs,internal_info) VALUES
 ('fixture-outbound','test_outbound',?1,?2,'core','core',?3,0,NULL,'[]','[]','{}'),
 ('fixture-self','test_self',?1,?2,?1,?2,?3,0,NULL,'[]','[{"kind":"internal_event","id":"fixture-outbound","inline":true,"private":"secret"}]','{"private":"secret"}'),
 ('fixture-unknown','test_unknown','core','core',?1,?2,?3,1,'dispatching',json_array(json_object('id','unknown','bindingId',?4,'outcome','transport_unknown')),'[]','{}'),
 ('fixture-foreign','test_foreign',?1,'foreign','core','core',?3,0,NULL,'[]','[]','{}'),
 ('fixture-other-role','test_foreign','topic',?2,'core','core',?3,0,NULL,'[]','[]','{}'),
 (?5,'test_committed_operation',?1,?2,'core','core',?3,0,NULL,'[]','[]','{}')`,
				old.Role, old.OwnerID, time.Now().UTC().Format(time.RFC3339Nano), old.ID, model.CreationKey("evt", old.ID, "committed-op"))
			require.NoError(t, err)
			req := corefixture.RecoveryFor("replace-"+role, "replace", old.ID)
			operator, err := os.ReadFile(operatorFile)
			require.NoError(t, err)
			path := "/apis/core/v1/session-bindings/" + req.SessionBindingID + "/recoveries"
			payload := map[string]any{
				"operationId": req.OperationID, "mode": req.Mode, "reconciliation": req.Reconciliation,
				"acceptPossibleDuplicate": req.AcceptPossibleDuplicate, "stopRuntime": true,
			}
			var status, retries int
			var body []byte
			var lastConflict string
			require.Eventually(t, func() bool {
				status, body = corefixture.Request(t, http.MethodPost, p.Endpoint, path, strings.TrimSpace(string(operator)), payload)
				message := corefixture.RecoveryContention(status, body)
				if message == "" {
					return true
				}
				retries++
				lastConflict = message
				return false
			}, 8*time.Second, 25*time.Millisecond, "Core Session operations did not settle before replacement")
			require.Equal(t, http.StatusOK, status, "%s", body)
			if retries > 0 {
				t.Logf("Replacement completed after %d in-flight conflict(s); last: %s", retries, lastConflict)
			}
			var recovery sessionpkg.Recovery
			require.NoError(t, json.Unmarshal(body, &recovery))
			require.Equal(t, "completed", recovery.Status)
			require.Equal(t, req.SessionBindingID, recovery.SessionBindingID)
			if role == "ticket" {
				identity = recovery.ReplacementSessionBindingID
			}
			current := corefixture.WaitBinding(t, p, role, identity, "ready")
			require.Equal(t, recovery.ReplacementSessionBindingID, current.ID)
			require.NotEqual(t, old.SessionUID, current.SessionUID)
			caller := startRoleMCP(t, f, current)
			listed := caller.call("tools/list", struct{}{})
			require.Contains(t, string(listed["result"]), "across Session generations")
			require.Contains(t, string(listed["result"]), "\"default\":5")
			if role == "issue" {
				notice := peer.next(t, "turn/start")
				require.Equal(t, "binding_recovered", decodeInternalBatch(t, notice)[0].Kind)
				require.Contains(t, notice.text, owner.OwnerID)
				require.NotContains(t, notice.text, "Run the checks")
				notice.accept()
			}
			type page struct {
				Events     []map[string]any
				NextCursor string
			}
			historyBefore := internalRows(t, f, "event_id LIKE 'fixture-%'")
			selector := role + "Id"
			args := map[string]any{selector: old.OwnerID, "limit": 1}
			first := mcpWork[page](t, caller, "list_internal_events", args)
			require.Len(t, first.Events, 1)
			require.NotEmpty(t, first.NextCursor)
			all := mcpWork[page](t, caller, "list_internal_events", map[string]int{"limit": 200})
			require.Empty(t, all.NextCursor)
			require.GreaterOrEqual(t, len(all.Events), 5)
			require.Equal(t, all.Events[:5], mcpWork[page](t, caller, "list_internal_events", struct{}{}).Events)
			p.Stop(t, false)
			_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery)
 VALUES('newer-after-page','test_outbound',?,?,'core','core',?,0)`, role, old.OwnerID, time.Now().UTC().Format(time.RFC3339Nano))
			require.NoError(t, err)
			p = f.Start()
			current = corefixture.WaitBinding(t, p, role, identity, "ready")
			require.Equal(t, recovery.ReplacementSessionBindingID, current.ID)
			caller = startRoleMCP(t, f, current)
			tail := mcpWork[page](t, caller, "list_internal_events", map[string]any{"cursor": first.NextCursor, "limit": 200})
			require.Equal(t, all.Events[1:], tail.Events)
			require.Empty(t, tail.NextCursor)
			require.Equal(t, "newer-after-page", mcpWork[page](t, caller, "list_internal_events", map[string]any{"limit": 1}).Events[0]["event_id"])
			emptyCursor, err := json.Marshal(map[string]any{"Kind": role, "ID": old.OwnerID, "Before": 1})
			require.NoError(t, err)
			empty := mcpWork[page](t, caller, "list_internal_events", map[string]any{"cursor": base64.RawURLEncoding.EncodeToString(emptyCursor)})
			require.Empty(t, empty.Events)
			require.Empty(t, empty.NextCursor)
			require.Equal(t, historyBefore, internalRows(t, f, "event_id LIKE 'fixture-%'"))
			require.Zero(t, historyRequests.Load(), "Role MCP history must not depend on native history")
			detail := map[string]any{"event_id": "fixture-self"}
			self := mcpWork[map[string]any](t, caller, "get_internal_event", detail)
			require.Equal(t, []any{map[string]any{"kind": "internal_event", "id": "fixture-outbound"}}, self["refs"])
			for _, field := range []string{"private", "internal_info", "attempts"} {
				require.NotContains(t, self, field)
			}
			var selfCount int
			for _, event := range all.Events {
				if event["event_id"] == "fixture-self" {
					selfCount++
				}
			}
			require.Equal(t, 1, selfCount)
			for _, forbiddenID := range []string{"fixture-foreign", "fixture-other-role", "missing"} {
				err := mcpWorkError(t, caller, "get_internal_event", "not_found", map[string]any{"event_id": forbiddenID})
				require.Equal(t, "event not found", err.Message)
			}
			mcpWorkError(t, caller, "get_internal_event", "not_found", map[string]any{"event_id": "fixture-self", "ticketId": "foreign"})
			mcpWorkError(t, caller, "list_internal_events", "invalid_argument", map[string]any{selector: "foreign"})
			mcpWorkError(t, caller, "list_internal_events", "invalid_argument", map[string]any{"cursor": "!"})
			mcpWorkError(t, caller, "list_internal_events", "invalid_argument", map[string]any{"cursor": "eyJLaW5kIjoidGlja2V0IiwiSUQiOiJmb3JlaWduIiwiQmVmb3JlIjoxfQ"})
			for _, limit := range []int{0, 201} {
				mcpWorkError(t, caller, "list_internal_events", "invalid_argument", map[string]int{"limit": limit})
			}
			foreign := map[string]any{"issueId": owner.OwnerID}
			if role == "issue" {
				foreign = map[string]any{"ticketId": work.Ticket.ID}
			}
			mcpWorkError(t, caller, "list_internal_events", "invalid_argument", foreign)
			_, err = db.ExecContext(t.Context(), `UPDATE internal_events SET refs='["not-an-object"]' WHERE event_id='fixture-self'`)
			require.NoError(t, err)
			mcpWorkError(t, caller, "get_internal_event", "unavailable", detail)
			mcpWorkError(t, caller, "list_internal_events", "unavailable", struct{}{})
			_, err = db.ExecContext(t.Context(), `UPDATE internal_events SET refs='[{"kind":"internal_event","id":"fixture-outbound","inline":true,"private":"secret"}]' WHERE event_id='fixture-self'`)
			require.NoError(t, err)
			require.Equal(t, self, mcpWork[map[string]any](t, caller, "get_internal_event", detail))
			mcpWorkError(t, prior, "get_internal_event", "stale_binding", detail)
			mcpWorkError(t, prior, "list_internal_events", "stale_binding", struct{}{})
			mcpWorkError(t, caller, "route_trigger_messages", "forbidden", struct{}{})
			unsafe := map[string]any{"operationId": "old-effect", "triggerEventId": "fixture-unknown"}
			duplicate := map[string]any{"operationId": "committed-op"}
			if role == "ticket" {
				mcpWorkError(t, caller, "send_to_ticket", "forbidden", corefixture.StartRequest("ticket-self", work.Ticket))
				unsafe["content"] = corefixture.MarkdownReply("Do not replay old work.")
				duplicate["content"] = unsafe["content"]
				mcpWorkError(t, caller, "reply_issue", "failed_precondition", unsafe)
				mcpWorkError(t, caller, "reply_issue", "failed_precondition", duplicate)
			} else {
				unsafe["title"], unsafe["expectedRevision"] = "Do not replay old work", 1
				duplicate["title"], duplicate["expectedRevision"] = unsafe["title"], unsafe["expectedRevision"]
				mcpWorkError(t, caller, "retitle_issue", "failed_precondition", unsafe)
				mcpWorkError(t, caller, "retitle_issue", "failed_precondition", duplicate)
				otherOperation := create
				otherOperation.OperationID = "committed-op"
				mcpWorkError(t, caller, "create_ticket", "failed_precondition", otherOperation)
				require.Equal(t, created, mcpWork[ticketpkg.WorkReceipt](t, caller, "create_ticket", create))
				changed := create
				changed.Title = "Different request with the same operationId"
				mcpWorkError(t, caller, "create_ticket", "conflict", changed)
				removed, err := db.ExecContext(t.Context(), "DELETE FROM internal_events WHERE event_id=?",
					model.CreationKey("evt", old.ID, create.OperationID))
				require.NoError(t, err)
				count, err := removed.RowsAffected()
				require.NoError(t, err)
				require.EqualValues(t, 1, count)
				mcpWorkError(t, caller, "create_ticket", "failed_precondition", create)
				var ticketCount int
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
 count(*) FROM work_items WHERE type='ticket' AND parent_id=?`,
					owner.OwnerID).Scan(&ticketCount))
				require.Equal(t, 2, ticketCount)
				require.Equal(t, created.Ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+created.Ticket.ID))
				create.OperationID = "create-independent"
				independent := mcpWork[ticketpkg.WorkReceipt](t, caller, "create_ticket", create)
				require.NotEqual(t, created.Ticket.ID, independent.Ticket.ID)
			}
			peer.quiet(t, 300*time.Millisecond)
		})
	}
}

func commitNativeHistory(t *testing.T, mass *client.Client, sessionID string, call nativeSubmitCall) {
	t.Helper()
	turn := "turn-" + call.session
	observeNativeUser(t, mass, sessionID, call, turn, "accepted-item")
	call.end(turn)
}

func observeNativeUser(t *testing.T, mass *client.Client, sessionID string, call nativeSubmitCall, turn, item string) {
	t.Helper()
	call.notify("item/completed", map[string]any{
		"threadId": call.session, "turnId": turn, "completedAtMs": time.Now().UnixMilli(),
		"item": map[string]any{"type": "userMessage", "id": item, "content": []any{map[string]any{"type": "text", "text": call.text, "text_elements": []any{}}}},
	})
	require.Eventually(t, func() bool {
		var page store.HistoryPage
		if err := mass.History(t.Context(), resource.SessionRef{SessionID: sessionID}, store.HistoryQuery{Limit: 20}, &page); err != nil {
			return false
		}
		for _, event := range page.Events {
			message, ok := event.Payload().(agent.DialogueUser)
			if ok && message.Source == agent.DialogueUserSourceNative && message.Root == call.session &&
				message.NativeItemID == item && len(message.Content) == 1 && message.Content[0].Text != nil &&
				message.Content[0].Text.Text == call.text {
				return true
			}
		}
		return false
	}, 5*time.Second, 25*time.Millisecond)
}

func TestInternalEventRestartWithAcceptedHistory(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "ok") })
	b := corefixture.WaitBinding(t, p, "router", "", "ready")
	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("history-proof"))
	call := peer.next(t, "turn/start")
	call.accept()
	waitWorkGate(t, gate, "internal_event_before_settlement")
	commitNativeHistory(t, mass, b.SessionID, call)
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "router", "", "ready")
	waitInternalEvent(t, f, receipt.EventID, "sent")
	peer.quiet(t, 400*time.Millisecond)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	var attempts int
	var proof, binding string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT json_array_length(attempts),attempts->>'$[0].confirmedBy',attempts->>'$[0].bindingId' FROM internal_events WHERE event_id=?`, receipt.EventID).Scan(&attempts, &proof, &binding))
	require.Equal(t, 1, attempts)
	require.Equal(t, "input_evidence", proof)
	require.Equal(t, b.ID, binding)
}

func TestInternalEventRollbackAndRecordOnly(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, b := startReminderIssue(t, f, p, peer)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(2000)")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_work BEFORE INSERT ON internal_events WHEN NEW.kind='ticket_session_started'
 BEGIN SELECT RAISE(ABORT,'synthetic delivery failure'); END`)
	require.NoError(t, err)
	req := corefixture.TicketInput(f.Dir, "atomic-create")
	req.Content = corefixture.WorkContent("Run the checks and record exact output.")
	mcpWorkError(t, issue, "create_ticket", "unavailable", req)
	var tickets, bindings, records int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM work_items WHERE type='ticket' AND parent_id=?),
 (SELECT count(*) FROM session_bindings WHERE role='ticket'),(SELECT count(*) FROM internal_events WHERE receiver_kind='ticket')
`, b.OwnerID).Scan(&tickets, &bindings, &records))
	require.Zero(t, tickets)
	require.Zero(t, bindings)
	require.Zero(t, records)
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_work")
	require.NoError(t, err)
	req.Content = nil
	result := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", req)
	require.Equal(t, result.Ticket.ID, mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", req).Ticket.ID)
	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "issue", b.OwnerID, "ready")
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM internal_events WHERE receiver_id=? AND kind='ticket_created'
 AND requires_delivery=0 AND delivery_status IS NULL AND sent_at IS NULL AND attempts='[]'`, result.Ticket.ID).Scan(&records))
	require.Equal(t, 1, records)
	peer.quiet(t, 400*time.Millisecond)
}

func TestInternalEventLateHistoryAfterNewWork(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	var drop, withholdEvidence atomic.Bool
	withholdEvidence.Store(true)
	proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
		return method == "session/prompt" && drop.Swap(false)
	}, func() {})
	proxy = corefixture.ControlRPC(t, proxy, func(method string) (string, string, bool) {
		return "not_found", "fixture_evidence_withheld", method == "session/inputEvidence" && withholdEvidence.Load()
	}, nil)
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	drop.Store(true)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	request := corefixture.StartRequest("independent", work.Ticket)
	request.Content = corefixture.WorkContent("Check only the new revision.")
	update := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", request)
	first.accept()
	next := peer.next(t, "turn/start")
	decodeInternalBatch(t, next, update.NotificationEventID)
	next.accept()
	waitInternalEvent(t, f, update.NotificationEventID, "sent")
	ticket := startRoleMCP(t, f, b)
	reply := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", ticketpkg.ReplyIssueRequest{
		OperationID: "reply-new", Content: corefixture.MarkdownReply("New result"),
	})
	report := peer.next(t, "turn/start")
	decodeInternalBatch(t, report, reply.EventID)
	report.accept()
	commitNativeHistory(t, mass, b.SessionID, first)
	waitInternalEvent(t, f, b.StartEventID, "dispatching")
	withholdEvidence.Store(false)
	waitInternalEvent(t, f, b.StartEventID, "sent")
	db := issueRecoveryDB(t, f)
	var count int
	var proof, execution, received string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT json_array_length(attempts),
 attempts->>'$[0].confirmedBy',(SELECT r.internal_info->>'$.dispatchEventId' FROM internal_events r WHERE r.kind='ticket_reply' AND r.internal_info->>'$.sessionBindingId'=session_bindings.id ORDER BY r.seq DESC LIMIT 1),
 (SELECT r.event_id FROM internal_events r WHERE r.kind='ticket_reply' AND r.internal_info->>'$.sessionBindingId'=session_bindings.id ORDER BY r.seq DESC LIMIT 1)
 FROM internal_events JOIN session_bindings ON session_bindings.id=?
 WHERE event_id=?`, b.ID, b.StartEventID).Scan(&count, &proof, &execution, &received))
	require.Equal(t, 1, count)
	require.Equal(t, "input_evidence", proof)
	require.Equal(t, update.NotificationEventID, execution)
	require.Equal(t, reply.EventID, received)
}

func TestInternalEventUnknownWaitsForPositiveHistory(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	var drop, unavailable, withholdEvidence atomic.Bool
	withholdEvidence.Store(true)
	var emptyReads, failedReads, prompts atomic.Int32
	proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
		return method == "session/prompt" && drop.Swap(false)
	}, func() {})
	proxy = corefixture.ControlRPC(t, proxy, func(method string) (string, string, bool) {
		switch method {
		case "session/prompt":
			prompts.Add(1)
		case "session/inputEvidence":
			if unavailable.Load() {
				failedReads.Add(1)
				return "unavailable", "fixture_native_history_disabled", true
			}
			if withholdEvidence.Load() {
				emptyReads.Add(1)
				return "not_found", "fixture_evidence_withheld", true
			}
		}
		return "", "", false
	}, nil)
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	drop.Store(true)
	unavailable.Store(true)
	_, b, first := startReminderWorker(t, f, p, peer, issue)
	originalPrompts := prompts.Load()
	first.accept()
	require.Eventually(t, func() bool { return failedReads.Load() > 0 }, 8*time.Second, 25*time.Millisecond)
	waitInternalEvent(t, f, b.StartEventID, "dispatching")
	unavailable.Store(false)
	require.Eventually(t, func() bool { return emptyReads.Load() > 0 }, 8*time.Second, 25*time.Millisecond)
	peer.quiet(t, 400*time.Millisecond)
	require.Equal(t, originalPrompts, prompts.Load(), "neither a failed nor an empty history read authorizes replay")
	commitNativeHistory(t, mass, b.SessionID, first)
	waitInternalEvent(t, f, b.StartEventID, "dispatching")
	withholdEvidence.Store(false)
	waitInternalEvent(t, f, b.StartEventID, "sent")
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	defer db.Close()
	var count int
	var proof, outcome string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT json_array_length(attempts),
 attempts->>'$[0].confirmedBy',attempts->>'$[0].outcome'
 FROM internal_events WHERE event_id=?`, b.StartEventID).Scan(&count, &proof, &outcome))
	require.Equal(t, 1, count)
	require.Equal(t, "input_evidence", proof)
	require.Equal(t, "transport_unknown", outcome)
}
