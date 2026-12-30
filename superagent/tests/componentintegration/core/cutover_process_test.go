package core_test

import (
	"context"
	"database/sql"
	encodingbinary "encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

const currentCoreSchemaVersion = 42

func TestCutoverDefaultAndSchema(t *testing.T) {
	f := corefixture.New(t)
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, strings.Replace(string(config), "dataDir: "+f.Data+"\n", "", 1))
	p := f.StartConfigured()
	defaultData := filepath.Join(f.Dir, "superagent-core-data")
	f.Token = instanceToken(t, filepath.Join(defaultData, "credentials", "triggers.token"))
	require.NotEmpty(t, corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("session-binding-schema")).MessageID)
	p.Stop(t, false)
	require.NoFileExists(t, filepath.Join(f.Data, "core.sqlite"))
	assertCutoverSchema(t, filepath.Join(defaultData, "core.sqlite"))
}

const dropStartupQueryIndexes = dropTicketQueryIndexes + `
DROP INDEX session_bindings_pending;
DROP INDEX session_bindings_ready_owner;
DROP INDEX work_items_type_created;`

func assertStartupQueryIndexes(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
 WHERE type='index' AND name IN ('session_bindings_pending','session_bindings_ready_owner',
 'work_items_type_created','work_items_parent_status_created','work_items_unfinished')`).Scan(&count))
	require.Equal(t, want, count)
}

func TestCutoverInstallsStartupQueryIndexes(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	message := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("retained-before-index-install"))
	p.Stop(t, false)

	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), dropStartupQueryIndexes+"\nVACUUM")
	require.NoError(t, err)
	var pages int
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA page_count").Scan(&pages))
	assertStartupQueryIndexes(t, db, 0)

	// The first empty index fits on one additional page. The second runs out
	// of pages and startup must roll back both statements.
	f.Configure(pages + 1)
	f.Fails("unavailable")
	assertStartupQueryIndexes(t, db, 0)

	f.Configure(0)
	for range 2 {
		p = f.Start()
		assertStartupQueryIndexes(t, db, 5)
		retained := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("retained-before-index-install"))
		require.True(t, retained.Duplicate)
		require.Equal(t, message.MessageID, retained.MessageID)
		p.Stop(t, false)
	}
}

func TestCutoverRejectsPriorSchemasWithoutWriting(t *testing.T) {
	for _, version := range []int{24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40, 41} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			f := corefixture.New(t)
			require.NoError(t, os.MkdirAll(f.Data, 0o700))
			path := filepath.Join(f.Data, "core.sqlite")
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), fmt.Sprintf(`PRAGMA application_id=1398096210;
PRAGMA user_version=%d;
CREATE TABLE trigger_messages (id TEXT PRIMARY KEY, body TEXT);
INSERT INTO trigger_messages VALUES ('mass-m1','{"text":"retained in prior Core"}');`, version))
			require.NoError(t, err)
			require.NoError(t, db.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			require.EqualValues(t, version, encodingbinary.BigEndian.Uint32(before[60:64]))

			f.Fails(fmt.Sprintf("schema version %d is unsupported", version))

			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
			entries, err := os.ReadDir(f.Data)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "core.sqlite", entries[0].Name())
		})
	}
}

func TestCutoverRejectsTopicIssueSchema32WithoutWriting(t *testing.T) {
	f := corefixture.New(t)
	require.NoError(t, os.MkdirAll(f.Data, 0o700))
	path := filepath.Join(f.Data, "core.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
PRAGMA application_id=1398096210;
PRAGMA user_version=32;
CREATE TABLE topics (id TEXT PRIMARY KEY, body BLOB, updated_at TEXT, meta TEXT);
CREATE TABLE issues (id TEXT PRIMARY KEY, topic_id TEXT REFERENCES topics(id), body BLOB, updated_at TEXT, meta TEXT);
INSERT INTO topics VALUES ('mass-t1','{"id":"mass-t1"}','2026-12-01T00:00:00Z','{}');
INSERT INTO issues VALUES ('mass-t1-i1','mass-t1','{"id":"mass-t1-i1"}','2026-12-01T00:00:00Z','{}');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	f.Fails("schema version 32 is unsupported")

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	entries, err := os.ReadDir(f.Data)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "core.sqlite", entries[0].Name())
}

func TestCutoverSchema40PreservesWAL(t *testing.T) {
	f := corefixture.New(t)
	require.NoError(t, os.MkdirAll(f.Data, 0o700))
	path := filepath.Join(f.Data, "core.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `PRAGMA application_id=1398096210; PRAGMA user_version=40;
 PRAGMA journal_mode=WAL; CREATE TABLE session_bindings(id TEXT); INSERT INTO session_bindings VALUES('old');`)
	require.NoError(t, err)
	snapshot := func() map[string][]byte {
		files := map[string][]byte{}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			raw, err := os.ReadFile(path + suffix)
			require.NoError(t, err)
			require.NotEmpty(t, raw)
			files[suffix] = raw
		}
		return files
	}
	before := snapshot()
	f.Fails("unsupported")
	require.Equal(t, before, snapshot())
}

func TestCutoverSchemaRejectsUnsupportedWALVersion(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	p.Stop(t, false)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "PRAGMA user_version=40")
	require.NoError(t, err)
	header, err := os.ReadFile(filepath.Join(f.Data, "core.sqlite"))
	require.NoError(t, err)
	require.EqualValues(t, currentCoreSchemaVersion, encodingbinary.BigEndian.Uint32(header[60:64]))
	f.Fails("unsupported")
	var version int
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, 40, version)
}

func assertCoreSchemaTables(t *testing.T, db *sql.DB, traceTablePresent bool) {
	t.Helper()
	expected := []string{
		"internal_events", "outbox", "scheduled_tasks", "session_bindings", "thread_subscriptions", "threads", "trigger_messages", "work_items",
	}
	if traceTablePresent {
		expected = append(expected, "trace_associations")
	}
	rows, err := db.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var tables []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, expected, tables)
}

func assertCutoverSchema(t *testing.T, path string) {
	t.Helper()
	require.FileExists(t, path)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	var version int
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, currentCoreSchemaVersion, version)
	assertStartupQueryIndexes(t, db, 5)
	assertCoreSchemaTables(t, db, false)
	check := func(query string, expected []string) {
		rows, err := db.QueryContext(t.Context(), query)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var values []string
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			values = append(values, value)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, expected, values)
		t.Logf("%s -> %v", query, values)
	}
	check("SELECT name FROM sqlite_schema WHERE name='reports'", nil)
	check(`SELECT name FROM pragma_table_xinfo('work_items')
 WHERE name IN ('body','creation_digest','number','ticket_number','report_creations','ticket_template','ticket_execution_profile')`, nil)
	check("SELECT name FROM pragma_table_info('outbox') ORDER BY cid", []string{"id", "message_id", "content", "status", "receipt", "author_kind", "author_id"})
	check("SELECT name FROM pragma_table_xinfo('session_bindings') ORDER BY cid",
		[]string{
			"seq", "id", "role", "owner_id", "generation", "created_at", "token", "state", "next_attempt_at",
			"body", "owner_type", "recovery_operations", "runtime_ref", "session_id", "session_uid", "retired_at", "retired_reason",
		})
	check("SELECT name FROM pragma_table_info('internal_events') ORDER BY cid",
		[]string{"seq", "event_id", "kind", "sender_kind", "sender_id", "receiver_kind", "receiver_id", "content", "route_key", "route_result", "internal_info", "refs", "created_at", "requires_delivery", "delivery_status", "sent_at", "attempts"})
	check(`SELECT name||':'||hidden FROM pragma_table_xinfo('scheduled_tasks') ORDER BY cid`,
		[]string{
			"seq:0", "id:3", "owner_type:0", "owner_id:0", "created_at:0", "schedule_anchor:0",
			"deleted_at:0", "body:0", "status:3", "next_run_at:3", "creation_key:0", "creation_digest:0",
		})
	check(`SELECT name||':'||partial FROM pragma_index_list('scheduled_tasks') WHERE origin='c' ORDER BY name`,
		[]string{"scheduled_tasks_due:1", "scheduled_tasks_owner:1"})
	check(`SELECT m.name||'.'||f."from"||' -> '||f."table"||'.'||f."to"
 FROM sqlite_schema m,pragma_foreign_key_list(m.name) f WHERE m.type='table' ORDER BY 1`,
		[]string{
			"outbox.message_id -> trigger_messages.id", "scheduled_tasks.owner_id -> work_items.id", "scheduled_tasks.owner_type -> work_items.type",
			"session_bindings.owner_id -> work_items.id", "session_bindings.owner_type -> work_items.type",
			"thread_subscriptions.issue_id -> work_items.id", "thread_subscriptions.issue_type -> work_items.type", "thread_subscriptions.thread_id -> threads.id",
			"trigger_messages.scheduled_task_id -> scheduled_tasks.id", "trigger_messages.thread_id -> threads.id",
			"work_items.parent_id -> work_items.id", "work_items.parent_type -> work_items.type",
		})
	check(`SELECT "table" FROM pragma_foreign_key_check`, nil)
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`)
	require.NoError(t, err)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	insert := `INSERT INTO internal_events (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,content,internal_info,created_at,requires_delivery,delivery_status)
 VALUES ('constraint-probe','test','core','core','router','router',?,'"reason"',?,1,'pending')`
	for _, value := range []string{"plain text", "[]", "null"} {
		_, err := tx.ExecContext(t.Context(), insert, value, time.Now().UTC().Format(time.RFC3339Nano))
		require.ErrorContains(t, err, "constraint failed")
	}
	_, err = tx.ExecContext(t.Context(), insert, nil, time.Now().UTC().Format(time.RFC3339Nano))
	require.NoError(t, err)
	assertScheduledTaskConstraints(t, tx)
}

func assertScheduledTaskConstraints(t *testing.T, tx *sql.Tx) {
	t.Helper()
	const insert = `INSERT INTO scheduled_tasks(owner_type,owner_id,created_at,schedule_anchor,body,creation_key,creation_digest)
 VALUES(?1,?2,?3,?3,?4,?5,'digest')`
	const at = "2026-11-25T09:00:00.000000000Z"
	active := []byte(`{"status":"active","nextRunAt":"` + at + `"}`)
	var seq int
	var id, status, nextRunAt, bodyType string
	err := tx.QueryRowContext(t.Context(),
		insert+` RETURNING seq,id,status,next_run_at,typeof(body)`, nil, nil, at, active, "key").
		Scan(&seq, &id, &status, &nextRunAt, &bodyType)
	require.NoError(t, err)
	require.Equal(t, "mass-st"+strconv.Itoa(seq), id)
	require.Equal(t, "active", status)
	require.Equal(t, at, nextRunAt)
	require.Equal(t, "blob", bodyType)

	_, err = tx.ExecContext(t.Context(), insert, nil, nil, at, active, "key")
	require.ErrorContains(t, err, "UNIQUE constraint failed: scheduled_tasks.creation_key")
	_, err = tx.ExecContext(t.Context(), insert, "issue", "mass-i0", at, active, "missing-issue")
	require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
	_, err = tx.ExecContext(t.Context(), insert, "issue", nil, at, active, "unpaired-owner")
	require.ErrorContains(t, err, "CHECK constraint failed")
	_, err = tx.ExecContext(t.Context(), insert, nil, nil, at, []byte(`{}`), "missing-status")
	require.ErrorContains(t, err, "NOT NULL constraint failed: scheduled_tasks.status")
	_, err = tx.ExecContext(t.Context(), insert, nil, nil, at, []byte(`{"status":"active"}`), "missing-next-run")
	require.ErrorContains(t, err, "CHECK constraint failed")
}

func TestCutoverMCPRoleContracts(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.Mu.Lock()
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	review := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("review-first", corefixture.FirstPR, "Review requested"))
	require.Equal(t, corefixture.FirstPR, review.ThreadID)
	require.Equal(t, "router", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+review.EventID).Recipient.Kind)
	original := readThread(t, p, review.ThreadID)
	require.Equal(t, corefixture.FirstPR, original.ID)
	r := corefixture.NewRoute("create-first-issue", f.Dir, review)
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", r)
	first := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	primary := startRoleMCP(t, f, first)
	work := corefixture.TicketInput(f.Dir, "start-ticket")
	work.Content = corefixture.WorkContent("Check the PR")
	current := mcpWork[ticketpkg.WorkReceipt](t, primary, "create_ticket", work)
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", current.SessionBinding.ID, "ready")
	ticket := startRoleMCP(t, f, ticketBinding)
	common := []string{"get_internal_event", "list_internal_events", "get_trigger_message"}
	check := func(client *roleMCPClient, names ...string) {
		t.Helper()
		raw := client.call("tools/list", struct{}{})["result"]
		var listed struct{ Tools []struct{ Name string } }
		require.NoError(t, json.Unmarshal(raw, &listed))
		var got []string
		for _, tool := range listed.Tools {
			got = append(got, tool.Name)
		}
		require.ElementsMatch(t, append(common, names...), got)
		for _, field := range []string{"goal", "goalRevision", "materials", "blockers", "dependencies", "round", "rounds", "body", "reportId"} {
			require.NotContains(t, string(raw), fmt.Sprintf("%q:", field))
		}
	}
	check(router, "list_trigger_messages", "list_issues", "get_issue", "route_trigger_messages", "ignore_trigger_messages", "reply_trigger_message")
	check(primary, "get_issue", "retitle_issue", "update_issue_summary", "update_issue_block", "complete_issue", "cancel_issue", "reopen_issue",
		"list_trigger_messages", "decline_trigger_message", "reply_trigger_message", "unsubscribe_thread", "register_pull_requests",
		"create_ticket", "get_ticket", "list_tickets", "send_to_ticket", "supplement_ticket", "block_ticket", "complete_ticket",
		"cancel_ticket", "reopen_ticket", "create_scheduled_task", "get_scheduled_task", "update_scheduled_task", "delete_scheduled_task")
	check(ticket, "get_ticket", "reply_issue", "register_pull_requests")
	for _, other := range []*roleMCPClient{router, ticket} {
		mcpWorkError(t, other, "update_issue_block", "forbidden", issueBlockArgs("unauthorized", 1, nil))
	}
	for _, name := range []string{"submit_report", "update_ticket", "complete_ticket", "reply_trigger_message", "list_tickets"} {
		mcpWorkError(t, ticket, name, "forbidden", struct{}{})
	}
	mcpWorkError(t, ticket, "get_trigger_message", "not_found", map[string]string{"messageId": review.MessageID})
	bound := mcpWork[ticketpkg.WorkReceipt](t, ticket, "get_ticket", struct{}{}).Ticket
	require.Equal(t, current.Ticket.ID, bound.ID)
	read := func() ticketpkg.Ticket {
		return corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+bound.ID)
	}
	before := read()
	request := ticketpkg.ReplyIssueRequest{OperationID: "progress", Content: corefixture.MarkdownReply("Checked")}
	reply := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", request)
	after := read()
	require.Greater(t, after.UpdatedAt, before.UpdatedAt)
	require.Equal(t, before.Revision, after.Revision)
	require.Equal(t, reply, mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", request))
	require.Equal(t, after.UpdatedAt, read().UpdatedAt)
}

func TestCutoverTriggerTicketAcrossRestart(t *testing.T) {
	t.Parallel()
	dws := os.Getenv("SUPERAGENT_CUTOVER_DWS")
	coreExe := os.Getenv("SUPERAGENT_CUTOVER_CORE")
	if dws == "" && coreExe == "" {
		t.Skip("explicit three-process cutover acceptance")
	}
	for _, path := range []string{dws, coreExe} {
		require.True(t, filepath.IsAbs(path), "provide Superagent and DWS fixture executable paths")
		require.FileExists(t, path)
	}
	peer := newNativeSubmitPeer(t)
	massd, _ := startEventTestMassd(t, peer)
	f := corefixture.New(t)
	f.Executable = coreExe

	f.ConfigureExecution(massd)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)

	const conversation = "cutover:test-direct"
	const firstNative = "cutover-request"
	const questionNative = "cutover-native-question"
	triggerStatus := startCutoverTrigger(t, f, p.Endpoint, coreExe, dws)
	feed := func(index int, id, body, quote string) {
		t.Helper()
		data := map[string]any{
			"type": "user_im_message_receive_o2o_all", "message_id": id, "conversation_id": conversation,
			"sender_open_dingtalk_id": "peer", "content": body,
		}
		if quote != "" {
			data["quoted_message"] = map[string]any{"conversation_id": conversation, "message_id": quote}
		}
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		writeCutoverFile(t, filepath.Join(f.Dir, fmt.Sprintf("event-%03d.json", index)), raw)
	}
	feed(1, firstNative, "Check the selected region.", "")
	awaitMessage := func(native string) (m model.Message) {
		t.Helper()
		require.Eventually(t, func() bool {
			for _, row := range corefixture.Page(t, p, "trigger-messages").Items {
				require.NoError(t, json.Unmarshal(row, &m))
				if m.SourceMessageID == native {
					return true
				}
			}
			return false
		}, 8*time.Second, 50*time.Millisecond)
		return m
	}
	accept := func(session, eventID, turn string) {
		t.Helper()
		call := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, session), call.session)
		decodeInternalBatch(t, call, eventID)
		call.answer <- nativeSubmitAnswer{workID: turn, complete: true}
		corefixture.WaitWorkEvent(t, p, eventID, "sent")
	}
	first := awaitMessage(firstNative)
	accept(routerBinding.SessionID, first.EventID, "cutover-router")
	route := corefixture.NewRoute("cutover-issue", f.Dir, model.Receipt{MessageID: first.ID, EventID: first.EventID})
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", route)
	target := decision.Targets[0]
	issueBinding := corefixture.WaitBinding(t, p, "issue", target.IssueID, "ready")
	accept(issueBinding.SessionID, target.EventIDs[first.ID], "cutover-issue")
	issue := startRoleMCP(t, f, issueBinding)
	create := corefixture.TicketInput(f.Dir, "cutover-ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	x := work.SessionBinding
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", x.ID, "ready")
	ticket := startRoleMCP(t, f, ticketBinding)
	mcpWorkError(t, ticket, "get_trigger_message", "not_found", map[string]string{"messageId": first.ID})
	mcpWorkError(t, ticket, "reply_issue", "not_found", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("unauthorized"), Refs: corefixture.MessageRefs(first.ID)})
	firstWork := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ticketBinding.SessionID), firstWork.session)
	decodeInternalBatch(t, firstWork, x.StartEventID)
	firstWork.answer <- nativeSubmitAnswer{workID: "cutover-start"}
	corefixture.WaitWorkEvent(t, p, x.StartEventID, "sent")

	replyIssue := func(op, text string) ticketpkg.ReplyReceipt {
		return mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: op, Content: corefixture.MarkdownReply(text)})
	}
	const question = "Which region should I check?"
	blockedReply := replyIssue("cutover-blocked", question)
	firstWork.end("cutover-start")
	firstWork.idle()
	accept(issueBinding.SessionID, blockedReply.EventID, "cutover-blocked-reply")
	waiting := block(t, issue, work.Ticket, "cutover-human-blocker", question)
	require.Equal(t, "blocked", waiting.Status)
	reply := mcpWork[delivery.OutboxItem](t, issue, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: "cutover-question", MessageID: first.ID, Content: corefixture.MarkdownReply(question),
	})
	var task string
	require.Eventually(t, func() bool {
		item := corefixture.ReadOutbox(t, p, reply.ID)
		if item.Receipt == nil || item.Receipt.TaskID == "" {
			return false
		}
		require.Equal(t, "pending", item.Status)
		task = item.Receipt.TaskID
		return true
	}, 8*time.Second, 50*time.Millisecond)

	endpoint := p.Endpoint
	p.Stop(t, true)
	p = f.Start()
	require.Equal(t, endpoint, p.Endpoint)
	require.Equal(t, waiting, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+waiting.ID))
	require.Equal(t, "sent", corefixture.WaitWorkEvent(t, p, blockedReply.EventID, "sent").Status)
	require.Equal(t, task, corefixture.ReadOutbox(t, p, reply.ID).Receipt.TaskID)
	writeCutoverFile(t, filepath.Join(f.Dir, task+".json"), fmt.Appendf(nil,
		`{"success":true,"openTaskId":%q,"result":{"sendStatus":"SUCCESS","openConversationId":%q,"openMessageId":%q}}`, task, conversation, questionNative))
	require.Eventually(t, func() bool { return corefixture.ReadOutbox(t, p, reply.ID).Status == "sent" }, 8*time.Second, 50*time.Millisecond)
	sent := corefixture.ReadOutbox(t, p, reply.ID)
	require.Equal(t, task, sent.Receipt.TaskID)
	evidence, err := filepath.Glob(filepath.Join(f.Dir, "trigger-state", "dws.sqlite.dws-sends", "*.json"))
	require.NoError(t, err)
	require.Len(t, evidence, 1)
	rawEvidence, err := os.ReadFile(evidence[0])
	require.NoError(t, err)
	var attempt struct {
		OutboxID string
		Result   struct{ ConversationID, MessageID string }
	}
	require.NoError(t, json.Unmarshal(rawEvidence, &attempt))
	require.Equal(t, reply.ID, attempt.OutboxID)
	require.Equal(t, questionNative, attempt.Result.MessageID)
	require.Equal(t, conversation, attempt.Result.ConversationID)

	feed(2, "cutover-answer", "Use the east region.", questionNative)
	answer := awaitMessage("cutover-answer")
	accept(routerBinding.SessionID, answer.EventID, "cutover-router-answer")
	follow := corefixture.NewRoute("cutover-route-answer", f.Dir, model.Receipt{MessageID: answer.ID, EventID: answer.EventID})
	follow.Targets = []routing.RouteTarget{{IssueID: target.IssueID, MessageIDs: follow.MessageIDs}}
	routed := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", follow)
	accept(issueBinding.SessionID, routed.Targets[0].EventIDs[answer.ID], "cutover-answer")
	quoted := mcpWork[corefixture.QuotedReplyRecord](t, issue, "get_trigger_message", map[string]string{"messageId": answer.ID})
	require.NotNil(t, quoted.QuotedReply)
	require.Equal(t, reply.ID, quoted.QuotedReply.OutboxID)
	continued := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "cutover-resolve", TicketID: waiting.ID, ExpectedRevision: waiting.Revision,
		Content: corefixture.WorkContent("Check east region"), Refs: corefixture.MessageRefs(answer.ID),
	})
	next := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ticketBinding.SessionID), next.session)
	internalEvent := decodeInternalBatch(t, next, continued.NotificationEventID)[0]
	require.Equal(t, "ticket_session_update", internalEvent.Kind)
	require.Contains(t, next.text, answer.ID)
	next.answer <- nativeSubmitAnswer{workID: "cutover-continue"}
	corefixture.WaitWorkEvent(t, p, continued.NotificationEventID, "sent")
	require.Equal(t, x.ID, continued.Ticket.CurrentSessionBindingID)
	require.Nil(t, continued.Ticket.StatusContent)
	ready := replyIssue("cutover-ready", "East region checked.")
	next.end("cutover-continue")
	next.idle()
	accept(issueBinding.SessionID, ready.EventID, "cutover-ready-report")
	complete := acceptance("cutover-complete", continued.Ticket, ready.EventID)
	outcome := mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", complete)
	require.Equal(t, "completed", outcome.Ticket.Status)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 2)
	require.Len(t, corefixture.Page(t, p, "session-bindings?ticketId="+waiting.ID).Items, 1)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_session_update"), 1)
	require.Len(t, corefixture.Page(t, p, "outbox-messages").Items, 1)
	require.Len(t, corefixture.Page(t, p, "trigger-messages").Items, 2)
	require.Equal(t, "completed", corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+waiting.ID).Status)

	calls, err := os.ReadFile(filepath.Join(f.Dir, "calls.ndjson"))
	require.NoError(t, err)
	sends, queries := 0, 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(calls)), "\n") {
		var args []string
		require.NoError(t, json.Unmarshal([]byte(line), &args))
		if args[0] == "+messages-query-send-status" {
			require.Contains(t, args, task)
			queries++
		} else {
			require.Equal(t, "+messages-reply", args[0])
			require.Contains(t, args, firstNative)
			require.Contains(t, args, question)
			sends++
		}
	}
	require.Equal(t, 1, sends)
	require.Positive(t, queries)
	status, err := corefixture.Command(t.Context(), coreExe, "triggers", "dws", "status", "--endpoint", triggerStatus).Output()
	require.NoError(t, err)
	require.Contains(t, string(status), `"accepted":2`)
	require.Contains(t, string(status), `"backlog":0`)
	require.NotContains(t, string(status), "healthReporting")
	code, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, "/v1/channel/heartbeat", f.Token, nil)
	require.Equal(t, http.StatusNotFound, code)
	p.Stop(t, false)
	assertCutoverSchema(t, filepath.Join(f.Data, "core.sqlite"))
	t.Logf("business ticket=%s sessionBinding=%s completed; delivery=%s sent; Outbox=%s task=%s native=%s sent with one send and %d task queries",
		waiting.ID, x.ID, internalEvent.ID, reply.ID, task, questionNative, queries)
}

func writeCutoverFile(t *testing.T, path string, content []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path+".next", content, 0o600))
	require.NoError(t, os.Rename(path+".next", path))
}

func startCutoverTrigger(t *testing.T, f *corefixture.Fixture, coreEndpoint, superagent, dws string) string {
	t.Helper()
	config := filepath.Join(f.Dir, "trigger.yaml")
	require.NoError(t, os.Symlink(dws, filepath.Join(f.Dir, "dws")))
	body, err := json.Marshal(map[string]any{
		"direct": map[string]any{"match": []map[string]string{{"regex": ".+"}}},
	})
	require.NoError(t, err)
	writeCutoverFile(t, config, body)
	logPath := filepath.Join(f.Dir, "trigger.log")
	log, err := os.Create(logPath)
	require.NoError(t, err)
	cmd := exec.CommandContext(context.Background(), superagent, "triggers", "dws", "serve", "--config", config)
	cmd.Env = []string{
		"HOME=" + f.Dir, "PATH=" + f.Dir, "SUPERAGENT_CORE_ENDPOINT=" + coreEndpoint, "SUPERAGENT_TRIGGER_TOKEN=" + f.Token, corefixture.RaceEnv(),
		"DWS_FIXTURE_MODE=feed", "DWS_FIXTURE_INPUT=" + f.Dir, "DWS_FIXTURE_EGRESS=" + f.Dir,
		"DWS_FIXTURE_PID=" + filepath.Join(f.Dir, "dws.pid"),
	}
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			data, _ := os.ReadFile(logPath)
			require.NoError(t, err, "%s", data)
			if t.Failed() {
				t.Logf("DWS Trigger log:\n%s", data)
			}
		case <-time.After(8 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("Trigger did not stop")
		}
		require.NoError(t, log.Close())
		t.Logf("DWS Trigger process released pid=%d", cmd.Process.Pid)
	})
	var startup struct{ StatusEndpoint string }
	require.Eventually(t, func() bool {
		raw, _ := os.ReadFile(logPath)
		first, _, ok := strings.Cut(string(raw), "\n")
		return ok && json.Unmarshal([]byte(first), &startup) == nil && startup.StatusEndpoint != ""
	}, 6*time.Second, 50*time.Millisecond)
	return startup.StatusEndpoint
}
