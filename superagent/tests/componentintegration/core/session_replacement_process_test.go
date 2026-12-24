package core_test

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestAutomaticSessionReplacementWithoutClose(t *testing.T) {
	for _, role := range []string{"issue", "ticket"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			testAutomaticSessionReplacementWithoutClose(t, role)
		})
	}
}

func testAutomaticSessionReplacementWithoutClose(t *testing.T, role string) {
	t.Helper()
	peer := newNativeSubmitPeer(t)
	relay := corefixture.BuildCodexRelay(t)
	massEndpoint, mass, _ := corefixture.StartNativeMASSD(t, corefixture.BuildMASSD(t), resource.RuntimeSpec{
		Type: "codex", Config: runtime.Config{"launch": map[string]any{
			"executable": relay, "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.listener.Addr().String()}),
		}},
	})
	var failRecovery, dropCreate atomic.Bool
	var failed, createCalls, closeCalls, historyFailures atomic.Int32
	createResponse, releaseResponse := make(chan struct{}), make(chan struct{})
	isolating, releaseIsolation := make(chan struct{}), make(chan struct{})
	unblockIsolation := sync.OnceFunc(func() { close(releaseIsolation) })
	defer unblockIsolation()
	var isolationReads atomic.Int32
	release := sync.OnceFunc(func() { close(releaseResponse) })
	defer release()
	dropProxy := corefixture.DropRPCResponse(t, massEndpoint, func(method string) bool {
		if method == "session/close" {
			closeCalls.Add(1)
		}
		return method == "session/create" && dropCreate.Load() && createCalls.Add(1) == 1
	}, func() {
		close(createResponse)
		<-releaseResponse
	})
	proxy := corefixture.ControlRPC(t, dropProxy, func(method string) (string, string, bool) {
		if failRecovery.Load() {
			switch method {
			case "session/unarchive", "session/resume":
				failed.Add(1)
				return "conflict", runtime.ResumeReasonRuntimeUnavailable, true
			case "session/history":
				historyFailures.Add(1)
				return "unavailable", "fixture_native_history_unavailable", true
			}
		}
		return "", "", false
	}, func(method string) {
		if method == "runtime/get" && dropCreate.Load() && isolationReads.Add(1) == 2 {
			close(isolating)
			<-releaseIsolation
		}
	})
	fixture, operatorFile := corefixture.EventFixture(t, proxy)
	config, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, fixture.Config, strings.Replace(string(config), "idleReminderDelay: 20ms", "idleReminderDelay: 1m", 1))
	operator, err := os.ReadFile(operatorFile)
	require.NoError(t, err)
	process := fixture.Start()
	companion := corefixture.WaitBinding(t, process, "router", "", "ready")
	router := startRoleMCP(t, fixture, companion)
	owner, message := nativeWorkIssue(t, fixture, process, peer, router, "replacement-"+role)
	original := owner
	oldID := corefixture.WaitDelivered(t, process, message.MessageID, "issue", owner.OwnerID)
	var ticket ticketpkg.Ticket
	if role == "ticket" {
		ownerToken := corefixture.RoleToken(t, fixture, owner)
		request := corefixture.TicketInput(fixture.Dir, "replacement-work")
		request.Content = corefixture.WorkContent("Continue the Ticket checks")
		work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, ownerToken, "create_ticket", request)
		require.NotNil(t, work.SessionBinding)
		original = corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
		start := peer.next(t, "turn/start")
		require.Equal(t, original.SessionID, start.session)
		start.answer <- nativeSubmitAnswer{complete: true}
		oldID, ticket = work.NotificationEventID, work.Ticket
		waitInternalEvent(t, fixture, oldID, "sent")
	}
	previousToken := corefixture.RoleToken(t, fixture, original)
	require.Eventually(t, func() bool {
		var observed resource.Session
		return mass.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &observed) == nil && observed.Status.State == "idle"
	}, 5*time.Second, 50*time.Millisecond)
	process.Stop(t, false)
	closeReleasedIssueSession(t, mass, original)
	if role == "ticket" {
		var archived resource.Session
		require.NoError(t, mass.ArchiveSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, &archived))
		require.True(t, archived.Spec.Archived)
	}
	var running resource.Runtime
	require.NoError(t, mass.GetRuntime(t.Context(), original.RuntimeRef, &running))
	require.Equal(t, "running", running.Status.State)
	require.Equal(t, original.RuntimeUID, running.Metadata.UID)
	db := issueRecoveryDB(t, fixture)
	const firstID, secondID, unknownID = "evt-new-first", "evt-new-second", "evt-unknown-side-effect"
	for _, id := range []string{unknownID, firstID, secondID} {
		result, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs,attempts)
 SELECT ?1,kind,sender_kind,sender_id,receiver_kind,receiver_id,?2,1,CASE WHEN ?1=?3 THEN 'dispatching' ELSE 'pending' END,content,refs,
 CASE WHEN ?1=?3 THEN json_array(json_object('id','lost','bindingId',?4,'sessionId',?5,'sessionUid',?6,'outcome','transport_unknown')) ELSE '[]' END
 FROM internal_events WHERE event_id=?7`, id, model.Now(), unknownID, original.ID, original.SessionID, original.SessionUID, oldID)
		require.NoError(t, err)
		changed, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, changed)
	}
	failRecovery.Store(true)
	process = fixture.Start()
	var startedAt string
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		if current.Recovery == nil || current.Recovery.ResumeStartedAt == "" || failed.Load() == 0 {
			return false
		}
		startedAt = current.Recovery.ResumeStartedAt
		return true
	}, 10*time.Second, 50*time.Millisecond)
	process.Stop(t, false)
	process = fixture.Start()
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return strings.HasPrefix(current.LastError, "session_writer_isolation_unconfirmed")
	}, 23*time.Second, 100*time.Millisecond, "owner release alone must not authorize replacement")
	current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
	require.Nil(t, current.Close)
	require.Empty(t, current.RetiredAt)
	require.Equal(t, startedAt, current.Recovery.ResumeStartedAt)
	waitInternalEvent(t, fixture, firstID, "pending")
	require.Zero(t, closeCalls.Load(), "no Close without a verified native owner")
	var sibling resource.Session
	require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: companion.SessionID}, &sibling))
	require.Equal(t, companion.SessionUID, sibling.Metadata.UID)
	require.Equal(t, "idle", string(sibling.Status.State), "Core must not stop a shared Runtime just to replace one Session")

	var stopped resource.Runtime
	require.NoError(t, mass.StopRuntime(t.Context(), original.RuntimeRef, &stopped))
	require.Equal(t, "stopped", stopped.Status.State)
	require.Equal(t, running.Metadata.UID, stopped.Metadata.UID)
	dropCreate.Store(true)
	select {
	case <-isolating:
	case <-time.After(25 * time.Second):
		t.Fatal("Core did not recheck runtime isolation")
	}
	status, reply := corefixture.Request(t, http.MethodPost, process.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/recoveries",
		strings.TrimSpace(string(operator)), map[string]any{
			"operationId": "concurrent-manual", "mode": "replace",
			"acceptPossibleDuplicate": true, "reconciliation": "reviewed while automatic recovery owns the binding",
		})
	errorCode(t, status, reply, http.StatusConflict, "conflict")
	require.Contains(t, string(reply), "in flight")
	unblockIsolation()
	select {
	case <-createResponse:
	case <-time.After(27 * time.Second):
		t.Fatal("Core did not create the replacement after observing confirmed release")
	}
	process.Stop(t, true)
	release()
	if role == "ticket" {
		result, err := db.ExecContext(t.Context(), `DELETE FROM internal_events WHERE kind='session_handoff' AND receiver_kind='ticket' AND receiver_id=?`, ticket.ID)
		require.NoError(t, err)
		deleted, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
	}
	process = fixture.Start()
	retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
	require.Equal(t, "revoked", retired.State)
	require.NotNil(t, retired.Close)
	require.Contains(t, retired.Close.Method, "runtime_stopped_uid:")
	require.NotNil(t, retired.Recovery)
	identity := original.OwnerID
	if role == "ticket" {
		identity = retired.Recovery.ReplacementSessionBindingID
	}
	ready := corefixture.WaitBinding(t, process, role, identity, "ready")
	require.Equal(t, retired.Recovery.ReplacementSessionBindingID, ready.ID)
	require.Equal(t, retired.Recovery.ReplacementName, ready.Name)
	require.NotEqual(t, original.SessionUID, ready.SessionUID)
	require.Equal(t, original.ID, ready.PreviousSessionBindingID)
	require.EqualValues(t, 1, createCalls.Load(), "lost Create must be looked up by the reserved name")
	var sessions resource.SessionPage
	require.NoError(t, mass.ListSessions(t.Context(), resource.SessionQuery{Namespace: ready.Namespace, Limit: 30}, &sessions))
	var replacements int
	for _, item := range sessions.Items {
		if item.Metadata.Name == ready.Name {
			replacements++
			require.Equal(t, ready.SessionUID, item.Metadata.UID)
		}
	}
	require.Equal(t, 1, replacements)

	first := peer.next(t, "turn/start")
	require.Equal(t, ready.SessionID, first.session)
	decodeInternalBatch(t, first, firstID, secondID)
	for _, expected := range []string{
		"你正在接替前一个 Session 继续处理", "revision", "已确认接收", oldID, "待核实副作用", unknownID,
		"list_internal_events({})", `{"cursor":"…"}`, `get_internal_event({"event_id":"…"})`,
	} {
		require.Contains(t, first.text, expected)
	}
	if role == "ticket" {
		require.Contains(t, first.text, "Core 历史存在缺失或不可读记录")
	}
	require.LessOrEqual(t, len(first.text), 64*1024)
	for _, private := range []string{"previousBindingId", "previousSessionBindingId", "currentBindingId", "currentSessionBindingId", "generation", original.ID, ready.ID} {
		require.NotContains(t, first.text, private)
	}
	first.answer <- nativeSubmitAnswer{complete: true}
	for _, id := range []string{firstID, secondID} {
		waitInternalEvent(t, fixture, id, "sent")
	}
	status, body := corefixture.Request(t, http.MethodGet, process.Endpoint, "/apis/core/v1/session-bindings/"+original.ID+"/history", "", nil)
	require.NotEqual(t, http.StatusOK, status, string(body))
	require.Positive(t, historyFailures.Load())
	checkReplacementHistoryTools(t, fixture, process, ready, oldID)
	tool, args := "create_ticket", any(corefixture.TicketInput(fixture.Dir, "denied-old-writer"))
	if role == "ticket" {
		tool, args = "reply_issue", map[string]any{"operationId": "denied-old-writer", "ticketId": ticket.ID}
	}
	status, reply = corefixture.RequestMCPTool(t, process.Endpoint, tool, previousToken, args)
	errorCode(t, status, reply, http.StatusConflict, "stale_binding")

	const followup = "evt-after-first-handoff"
	_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs)
 SELECT ?,kind,sender_kind,sender_id,receiver_kind,receiver_id,?,1,'pending',content,refs
 FROM internal_events WHERE event_id=?`, followup, model.Now(), oldID)
	require.NoError(t, err)
	later := peer.next(t, "turn/start")
	require.Equal(t, ready.SessionID, later.session)
	decodeInternalBatch(t, later, followup)
	require.NotContains(t, later.text, "你正在接替前一个 Session")
	require.NotContains(t, later.text, unknownID)
	later.answer <- nativeSubmitAnswer{complete: true}
	waitInternalEvent(t, fixture, followup, "sent")
	process.Stop(t, false)
}

func checkReplacementHistoryTools(t *testing.T, fixture *corefixture.Fixture, process *corefixture.Process, binding sessionpkg.SessionBinding, oldID string) {
	t.Helper()
	token := corefixture.RoleToken(t, fixture, binding)
	discovery, err := corefixture.NewMCPRequest(t.Context(), process.Endpoint, token, "tools/list", "schema", nil)
	require.NoError(t, err)
	status, body := corefixture.SendMCPRequest(t, discovery)
	require.Equal(t, http.StatusOK, status, string(body))
	response := corefixture.DecodeMCPResponse(t, body, `"schema"`)
	require.Nil(t, response.Error)
	var schema struct {
		Tools []struct {
			Name        string
			InputSchema struct{ Properties map[string]json.RawMessage }
		}
	}
	require.NoError(t, json.Unmarshal(response.Result, &schema))
	properties := map[string]map[string]json.RawMessage{}
	for _, tool := range schema.Tools {
		properties[tool.Name] = tool.InputSchema.Properties
	}
	require.Contains(t, properties["list_internal_events"], "limit")
	require.Contains(t, properties["list_internal_events"], "cursor")
	require.Contains(t, properties["get_internal_event"], "event_id")
	status, body = corefixture.RequestMCPTool(t, process.Endpoint, "list_internal_events", token, struct{}{})
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), "events")
	var ids []string
	args := map[string]any{"limit": 1}
	for range 15 {
		pageStatus, pageBody := corefixture.RequestMCPTool(t, process.Endpoint, "list_internal_events", token, args)
		require.Equal(t, http.StatusOK, pageStatus, string(pageBody))
		var page struct {
			Result struct {
				Events     []corefixture.InternalEvent
				NextCursor string
			}
		}
		require.NoError(t, json.Unmarshal(pageBody, &page))
		require.Len(t, page.Result.Events, 1)
		ids = append(ids, page.Result.Events[0].ID)
		if page.Result.NextCursor == "" {
			break
		}
		args["cursor"] = page.Result.NextCursor
	}
	require.Greater(t, len(ids), 1)
	require.Contains(t, ids, oldID)
	status, body = corefixture.RequestMCPTool(t, process.Endpoint, "get_internal_event", token, map[string]any{"event_id": oldID})
	require.Equal(t, http.StatusOK, status, string(body))
	require.Contains(t, string(body), `"event_id":"`+oldID+`"`)
	require.NotContains(t, string(body), "internal_info")
	status, body = corefixture.RequestMCPTool(t, process.Endpoint, "get_internal_event", token, map[string]any{"event_id": "missing-event"})
	errorCode(t, status, body, http.StatusNotFound, "not_found")
}
