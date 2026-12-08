package core_test

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

type internalEventRow struct {
	ID, Kind, Status, SentAt string
	Body, Content            json.RawMessage
}

func internalRows(t *testing.T, f *corefixture.Fixture, where string, args ...any) []internalEventRow {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), `SELECT event_id,kind,status,COALESCE(sent_at,''),body,content
 FROM internal_events WHERE `+where+` ORDER BY rowid`, args...)
	require.NoError(t, err)
	defer rows.Close()
	var result []internalEventRow
	for rows.Next() {
		var d internalEventRow
		var body, content []byte
		require.NoError(t, rows.Scan(&d.ID, &d.Kind, &d.Status, &d.SentAt, &body, &content))
		d.Body, d.Content = body, content
		result = append(result, d)
	}
	require.NoError(t, rows.Err())
	return result
}

func dependencyEvents(t *testing.T, f *corefixture.Fixture) []internalEventRow {
	t.Helper()
	return internalRows(t, f, "json_extract(body,'$.type')='ticket.dependency_changed'")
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

func readTicketBatchSnapshot(t *testing.T, text string) *core.Ticket {
	t.Helper()
	var batch struct {
		Ticket *core.Ticket `json:"ticket"`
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
	var events []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wire["events"], &events))
	for _, event := range events {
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

func TestInternalEventBatchProcess(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start("SUPERAGENT_TEST_EVENTS=" + corefixture.TestProducerToken)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	role := startRoleMCP(t, f, router)
	recipient := corefixture.EventParty{Kind: "router"}
	contextEvent := func(id string) corefixture.InternalEvent {
		return corefixture.NewInternalEvent(id, "context_supplement", recipient)
	}

	var many []corefixture.InternalEvent
	var ids []string
	for i := range 21 {
		id := "context-" + strconv.Itoa(i)
		ids = append(ids, id)
		many = append(many, contextEvent(id))
	}
	corefixture.QueueInternal(t, p, many...)
	first := peer.next(t, "thread/inject_items")
	require.Equal(t, router.SessionID, first.session)
	decodeInternalBatch(t, first, ids[:20]...)
	waitInternalEvent(t, f, ids[0], "dispatching")
	peer.quiet(t, 250*time.Millisecond)
	first.accept()
	second := peer.next(t, "thread/inject_items")
	decodeInternalBatch(t, second, ids[20])
	second.accept()
	for _, id := range ids {
		require.NotEmpty(t, waitInternalEvent(t, f, id, "sent").SentAt)
	}

	var large []corefixture.InternalEvent
	for i := range 9 {
		e := contextEvent("bytes-" + strconv.Itoa(i))
		content := corefixture.MarkdownReply(strings.Repeat("x", 7900))
		e.Content = &content
		large = append(large, e)
	}
	corefixture.QueueInternal(t, p, large...)
	offset := 0
	var lastCall nativeSubmitCall
	for range 2 {
		call := peer.next(t, "thread/inject_items")
		events := decodeInternalBatch(t, call)
		require.NotEmpty(t, events)
		for _, e := range events {
			require.Equal(t, large[offset].ID, e.ID)
			require.False(t, e.Truncated)
			offset++
		}
		if offset < len(large) {
			call.accept()
		} else {
			lastCall = call
		}
	}
	require.Len(t, large, offset)

	long := contextEvent("long-context")
	content := corefixture.MarkdownReply(strings.Repeat("界", 3000))
	long.Content = &content
	corefixture.QueueInternal(t, p, long)
	action := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("batched-route"))
	lastCall.accept()
	waitInternalEvent(t, f, large[offset-1].ID, "sent")
	mixed := peer.next(t, "turn/start")
	events := decodeInternalBatch(t, mixed, long.ID, action.EventID)
	require.Equal(t, "context_supplement", events[0].Kind)
	require.Equal(t, "route_request", events[1].Kind)
	require.True(t, events[0].Truncated)
	require.Empty(t, events[0].Body)
	require.Nil(t, events[0].Content)
	full := mcpWork[corefixture.InternalEvent](t, role, "get_internal_event", map[string]string{"event_id": long.ID})
	require.Equal(t, long.Content, full.Content)
	mixed.accept()
	waitInternalEvent(t, f, action.EventID, "sent")
	peer.quiet(t, 250*time.Millisecond)
	t.Log("Serialized count- and byte-limited batches through Inject and submitted mixed items with StartOrSteer. Full UTF-8 content remained available through MCP.")
}

func TestTicketReportBatchBudgetOnReplay(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start("SUPERAGENT_TEST_EVENTS=" + corefixture.TestProducerToken)
	issue, target := startReminderIssue(t, f, p, peer)
	work, binding, start := startReminderWorker(t, f, p, peer, issue)
	start.accept()
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	recipient := corefixture.EventParty{Kind: "issue", IssueID: target.OwnerID}
	var fillers []corefixture.InternalEvent
	var ids []string
	for i := range 8 {
		event := corefixture.NewInternalEvent("budget-"+strconv.Itoa(i), "context_supplement", recipient)
		content := corefixture.MarkdownReply(strings.Repeat("x", 7850))
		event.Content = &content
		fillers = append(fillers, event)
		ids = append(ids, event.ID)
	}
	corefixture.QueueInternal(t, p, fillers...)
	call := peer.next(t, "thread/inject_items")
	decodeInternalBatch(t, call, ids...)
	call.accept()
	corefixture.WaitWorkEvent(t, p, ids[len(ids)-1], "sent")

	request := core.ReportRequest{OperationID: "budget", Kind: "ready", Summary: "Verified", Details: strings.Repeat("x", 4096), GoalRevision: binding.StartGoalRevision}
	saved := corefixture.RoleWork[core.Report](t, p, corefixture.RoleToken(t, f, binding), "submit_report", request)
	notice := peer.next(t, "turn/start")
	full := decodeInternalBatch(t, notice, saved.EventID)[0]
	require.NotEmpty(t, full.Report)
	require.NotEmpty(t, full.Ticket)
	notice.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, saved.EventID, "sent")
	p.Stop(t, false)

	// Recreate an unsettled batch in one dispatch window, using the original
	// event rows. Test timing does not determine which events fit in the batch.
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	res, err := db.ExecContext(t.Context(), `UPDATE internal_events SET status='dispatching',sent_at=NULL,
 created_at=(SELECT created_at FROM internal_events WHERE event_id=?1)
 WHERE event_id LIKE 'budget-%' OR event_id=?1`, saved.EventID)
	require.NoError(t, err)
	changed, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, len(ids)+1, changed)
	require.NoError(t, db.Close())

	p = f.Start("SUPERAGENT_TEST_EVENTS=" + corefixture.TestProducerToken)
	replay := peer.next(t, "turn/start")
	require.Equal(t, target.SessionID, replay.session)
	batch := decodeInternalBatch(t, replay, append(ids, saved.EventID)...)
	last := batch[len(batch)-1]
	require.True(t, last.Truncated)
	require.Empty(t, last.Ticket)
	require.Empty(t, last.Report)
	readNotifiedReport(t, issue, last, saved, true)
	replay.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, saved.EventID, "sent")

	// A second event pointing at the same Report is not its notification.
	forged := corefixture.NewInternalEvent("duplicate-report-ref", "context_supplement", recipient)
	forged.Sender = corefixture.EventParty{Kind: "ticket", SessionBindingID: binding.ID}
	forged.Refs = last.Refs
	corefixture.QueueInternal(t, p, forged)
	corefixture.WaitWorkEvent(t, p, forged.ID, "superseded")
}

func TestInternalEventRestartAfterLostReceipt(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	var drop atomic.Bool
	drop.Store(true)
	var injects atomic.Int32
	dropped := make(chan struct{}, 1)
	proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
		if method != "session.inject" {
			return false
		}
		injects.Add(1)
		return drop.Swap(false)
	}, func() { dropped <- struct{}{} })
	f, _ := corefixture.EventFixture(t, proxy)
	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_EVENTS="+corefixture.TestProducerToken, "SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	recipient := corefixture.EventParty{Kind: "router"}
	first := corefixture.NewInternalEvent("lost-first", "context_supplement", recipient)
	second := corefixture.NewInternalEvent("lost-second", "context_supplement", recipient)
	corefixture.QueueInternal(t, p, first, second)
	call := peer.next(t, "thread/inject_items")
	require.Equal(t, router.SessionID, call.session)
	decodeInternalBatch(t, call, first.ID, second.ID)
	call.accept()
	select {
	case <-dropped:
	case <-time.After(5 * time.Second):
		t.Fatal("massd response was not dropped")
	}
	waitWorkGate(t, gate, "internal_event_before_settlement")
	for _, id := range []string{first.ID, second.ID} {
		require.Empty(t, corefixture.WaitWorkEvent(t, p, id, "dispatching").SentAt)
	}
	require.EqualValues(t, 1, injects.Load(), "MASS Inject calls before Core exits")
	pending := corefixture.NewInternalEvent("waiting", "context_supplement", recipient)
	corefixture.QueueInternal(t, p, pending)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, pending.ID, "pending").SentAt)
	p.Stop(t, true)

	p = f.Start()
	rebound := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, rebound.ID)
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.SessionUID, rebound.SessionUID)
	recovered := peer.next(t, "thread/inject_items")
	require.Equal(t, router.SessionID, recovered.session)
	require.Equal(t, call.text, recovered.text)
	for _, id := range []string{first.ID, second.ID} {
		require.Empty(t, corefixture.WaitWorkEvent(t, p, id, "dispatching").SentAt)
	}
	require.EqualValues(t, 2, injects.Load(), "MASS Inject calls through the replay")
	recovered.accept()
	next := peer.next(t, "thread/inject_items")
	require.Equal(t, router.SessionID, next.session)
	decodeInternalBatch(t, next, pending.ID)
	next.accept()
	ids := []string{first.ID, second.ID, pending.ID}
	sentAt := make(map[string]string, len(ids))
	for _, id := range ids {
		sentAt[id] = corefixture.WaitWorkEvent(t, p, id, "sent").SentAt
		require.NotEmpty(t, sentAt[id])
	}
	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "router", "", "ready")
	for _, id := range ids {
		require.Equal(t, sentAt[id], corefixture.WaitWorkEvent(t, p, id, "sent").SentAt)
	}
	peer.quiet(t, 400*time.Millisecond)
	require.EqualValues(t, 3, injects.Load(), "MASS Inject calls after restarting with settled events")
	t.Log("Dropped massd acceptance after the native reply, killed Core before settlement, and recovered dispatching and pending IDs. A second restart skipped sent items.")
}

func TestInternalEventRetiredSessionBinding(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, operatorFile := corefixture.EventFixture(t, endpoint)
	p := f.Start("SUPERAGENT_TEST_EVENTS=" + corefixture.TestProducerToken)
	issue, _ := startReminderIssue(t, f, p, peer)
	work, old, start := startReminderWorker(t, f, p, peer, issue)
	start.accept()
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	recipient := corefixture.EventParty{Kind: "ticket", SessionBindingID: work.SessionBinding.ID}
	first := corefixture.NewInternalEvent("retire-dispatching", "context_supplement", recipient)
	corefixture.QueueInternal(t, p, first)
	held := peer.next(t, "thread/inject_items")
	decodeInternalBatch(t, held, first.ID)
	waitInternalEvent(t, f, first.ID, "dispatching")
	pending := corefixture.NewInternalEvent("retire-pending", "context_supplement", recipient)
	corefixture.QueueInternal(t, p, pending)
	waitInternalEvent(t, f, pending.ID, "pending")
	canceled := mcpWork[core.WorkReceipt](t, issue, "ticket_cancel", corefixture.TicketLifecycle("retire", work.Ticket))
	held.accept()
	for _, id := range []string{first.ID, pending.ID} {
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
	res, err := db.ExecContext(t.Context(), "UPDATE internal_events SET status='dispatching' WHERE event_id=?", first.ID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, db.Close())
	p = f.Start()
	waitInternalEvent(t, f, first.ID, "superseded")
	reopened := mcpWork[core.WorkReceipt](t, issue, "ticket_reopen", corefixture.TicketLifecycle("reopen", canceled.Ticket))
	replacement := mcpWork[core.WorkReceipt](t, issue, "start_ticket", corefixture.StartRequest("replace", reopened.Ticket))
	require.NotEqual(t, work.SessionBinding.ID, replacement.SessionBinding.ID)
	b := corefixture.WaitBinding(t, p, "ticket", replacement.SessionBinding.ID, "ready")
	require.NotEqual(t, old.SessionID, b.SessionID)
	onlyStart := peer.next(t, "turn/start")
	decodeInternalBatch(t, onlyStart, replacement.SessionBinding.StartEventID)
	onlyStart.accept()
	corefixture.WaitWorkEvent(t, p, replacement.SessionBinding.StartEventID, "sent")
	peer.quiet(t, 400*time.Millisecond)
	for _, id := range []string{first.ID, pending.ID} {
		waitInternalEvent(t, f, id, "superseded")
	}
	t.Log("A late acceptance kept the old row superseded. Startup independently fenced a stale dispatching fixture. Ticket Session replacement replayed neither item from the retired SessionBinding.")
}
