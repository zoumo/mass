package core_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func mcpWork[T any](t *testing.T, c *roleMCPClient, name string, request any) T {
	t.Helper()
	response := c.call("tools/call", map[string]any{"name": name, "arguments": request})
	require.Empty(t, response["error"], "%s", response["error"])
	var out struct {
		Result  T    `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	require.NoError(t, json.Unmarshal(response["result"], &out))
	require.False(t, out.IsError, "%s", response["result"])
	return out.Result
}

func mcpWorkError(t *testing.T, c *roleMCPClient, name, want string, request any) model.Error {
	t.Helper()
	response := c.call("tools/call", map[string]any{"name": name, "arguments": request})
	if raw := response["error"]; len(raw) != 0 {
		var out struct {
			Error model.Error `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Equal(t, want, out.Error.Code, "%s", raw)
		return out.Error
	}
	var result corefixture.MCPTestToolResult
	require.NoError(t, json.Unmarshal(response["result"], &result))
	e := corefixture.DecodeMCPToolError(t, result)
	require.Equal(t, want, e.Code, "%s", result.StructuredContent)
	return e
}

func reopenRequest(op string, t ticketpkg.Ticket) ticketpkg.TicketRequest {
	return ticketpkg.TicketRequest{OperationID: op, TicketID: t.ID, ExpectedRevision: t.Revision}
}

func acceptance(op string, t ticketpkg.Ticket, event string) ticketpkg.TicketRequest {
	return ticketpkg.TicketRequest{OperationID: op, TicketID: t.ID, ExpectedRevision: t.Revision, Content: corefixture.WorkContent("Reviewed the checks"), Refs: []ticketpkg.EventReference{{Kind: "internal_event", ID: event}}}
}

func block(t *testing.T, issue *roleMCPClient, ticket ticketpkg.Ticket, op, reason string) ticketpkg.Ticket {
	t.Helper()
	return mcpWork[ticketpkg.WorkReceipt](t, issue, "block_ticket", ticketpkg.TicketRequest{OperationID: op, TicketID: ticket.ID, ExpectedRevision: ticket.Revision, Content: corefixture.WorkContent(reason)}).Ticket
}

func nativeWorkIssue(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, router *roleMCPClient, name string) (sessionpkg.SessionBinding, model.Receipt) {
	t.Helper()
	msg := corefixture.TriggerInput(name)
	msg.Message.ThreadID, msg.ReplyTarget = corefixture.FixtureThreadID(name), nil
	source := corefixture.SubmitTriggerInput(t, p, f, msg)
	start := peer.next(t, "turn/start")
	decodeInternalBatch(t, start, source.EventID)
	// The Router only prepares the Issue. Finish its turn while the fixture owns it.
	start.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, source.EventID, "sent")
	route := corefixture.NewRoute(name, f.Dir, source)
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", route)
	summary := mcpListIssuesFixture(t, router, decision.Targets[0].IssueID)
	require.Equal(t, route.Targets[0].Create.Title, summary.Title)
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	first := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, issue.SessionID), first.session)
	first.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", issue.OwnerID)
	return issue, source
}

func workBoundaryIssue(t *testing.T, f *corefixture.Fixture, p *corefixture.Process) (sessionpkg.SessionBinding, string) {
	t.Helper()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	m := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("work-boundary"))
	decision := corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), corefixture.NewRoute("work-boundary", f.Dir, m))
	issue := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, m.MessageID, "issue", issue.OwnerID)
	return issue, corefixture.RoleToken(t, f, issue)
}

func waitWorkGate(t *testing.T, dir, stage string) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, stage)); return err == nil }, 10*time.Second, 20*time.Millisecond)
}

func TestTicketCompleteFencesUnclaimedStart(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=ticket_before_claim", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
	_, token := workBoundaryIssue(t, f, p)
	create := corefixture.TicketInput(f.Dir, "create-active")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", create)
	waitWorkGate(t, gate, "ticket_before_claim")
	updated := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "update-before-claim", TicketID: work.Ticket.ID, ExpectedRevision: work.Ticket.Revision,
		Content: corefixture.WorkContent("An update before the first Ticket Session claim"),
	})
	complete := acceptance("complete", updated.Ticket, work.NotificationEventID)
	done := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "complete_ticket", complete)
	require.Nil(t, done.SessionBinding.Stop)
	require.Equal(t, "dormant", done.SessionBinding.State)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "release")
	require.Empty(t, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "superseded").SentAt)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "superseded").SentAt)
	p.Stop(t, false)
	p = f.Start()
	require.Empty(t, corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "superseded").SentAt)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, updated.NotificationEventID, "superseded").SentAt)
	require.Equal(t, done.SessionBinding.ID, corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "dormant").ID)
	t.Log("prepared but unclaimed startup and requirements update remained superseded on restart, with no native input attempt or stop request")
}

func TestTicketStopDispatchCrashStaysUnknown(t *testing.T) {
	for _, phase := range []string{"before_rpc", "after_native_receipt"} {
		t.Run(phase, func(t *testing.T) {
			testTicketStopDispatchCrash(t, phase)
		})
	}
}

func testTicketStopDispatchCrash(t *testing.T, phase string) {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	f := corefixture.New(t)
	var cancels atomic.Int32
	native := newReconciliationGate(t, 1)
	defer native.open()
	proxy := corefixture.ProxyRPC(t, boundary.URL, func(method string, _ func()) bool {
		return method == "session/cancel" && cancels.Add(1) == 1 && phase == "after_native_receipt"
	}, func() { native.enter("cancel") })
	f.ConfigureExecution(proxy)
	gate := t.TempDir()
	var env []string
	if phase == "before_rpc" {
		env = []string{"SUPERAGENT_TEST_GATE_STAGE=stop_before_rpc", "SUPERAGENT_TEST_GATE_DIR=" + gate}
		t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "release") })
	}
	p := f.Start(env...)
	owner, token := workBoundaryIssue(t, f, p)
	create := corefixture.TicketInput(f.Dir, "create-stop")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "create_ticket", create)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	complete := acceptance("complete-stop", work.Ticket, work.NotificationEventID)
	receipt := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "complete_ticket", complete)
	require.Equal(t, "requested", receipt.SessionBinding.Stop.Status)
	binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+work.SessionBinding.ID)
	var calls int32
	if phase == "before_rpc" {
		waitWorkGate(t, gate, "stop_before_rpc")
	} else {
		require.Equal(t, "cancel", native.next(t))
		calls = 1
	}
	dispatch := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+binding.ID).Stop
	require.Equal(t, "dispatching", dispatch.Status)
	p.Stop(t, true)
	native.open()
	saved, err := boundary.Svc.ArchiveSession(resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonOwnerReleased, saved.Status.Reason)
	p = f.Start()
	var stop *sessionpkg.StopRequest
	require.Eventually(t, func() bool {
		stop = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+binding.ID).Stop
		return stop != nil && stop.ObservationGap == "stop_quiescent_work_unconfirmed"
	}, 5*time.Second, 25*time.Millisecond)
	require.Equal(t, "unknown", stop.Status)
	require.Equal(t, "stop_response_unconfirmed", stop.ErrorCode)
	require.Equal(t, "offline", stop.SessionState)
	require.Equal(t, dispatch.RequestedAt, stop.RequestedAt)
	require.Equal(t, dispatch.DispatchedAt, stop.DispatchedAt)
	require.Nil(t, stop.Receipt)
	corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready")
	require.Equal(t, receipt, corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "complete_ticket", complete))
	require.Equal(t, receipt.Ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+receipt.Ticket.ID))
	reopened := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, token, "reopen_ticket", corefixture.StartRequest("reopen-stop", receipt.Ticket))
	corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "sent")
	current := corefixture.WaitBinding(t, p, "ticket", binding.ID, "ready")
	require.Equal(t, binding.Namespace+"/"+binding.Name, current.Namespace+"/"+current.Name)
	require.Equal(t, stop, current.Stop)
	require.Equal(t, calls, cancels.Load(), "the original Stop must not interrupt reopened work")
}
