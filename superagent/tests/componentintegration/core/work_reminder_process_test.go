package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

const replyReminder = "reply_reminder"

type bindingObservation struct {
	core.SessionBinding
	ReminderScheduled   bool                        `json:"reminderScheduled"`
	ReminderEligibility string                      `json:"reminderEligibility"`
	Reminder            corefixture.WorkEventRecord `json:"reminder"`
}

func waitTicketObservation(t *testing.T, p *corefixture.Process, x *core.SessionBinding, state string) bindingObservation {
	t.Helper()
	var observed bindingObservation
	require.Eventually(t, func() bool {
		observed = corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+x.ID)
		return observed.WorkObservation != nil && observed.WorkObservation.State == state
	}, 5*time.Second, 20*time.Millisecond, "waiting for %s on %s", state, x.ID)
	return observed
}

func startReminderIssue(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer) (*roleMCPClient, core.SessionBinding) {
	t.Helper()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	b, _ := nativeWorkIssue(t, f, p, peer, router, "missing-reply")
	return startRoleMCP(t, f, b), b
}

func startReminderWorker(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient) (core.WorkReceipt, core.SessionBinding, nativeSubmitCall) {
	t.Helper()
	req := corefixture.TicketInput(f.Dir, "work")
	req.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := mcpWork[core.WorkReceipt](t, issue, "create_ticket", req)
	b := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	first := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, first.session)
	decodeInternalBatch(t, first, work.SessionBinding.StartEventID)
	return work, b, first
}

func watchNative(t *testing.T, massd *client.Client, b core.SessionBinding) *client.Subscription {
	t.Helper()
	sub, err := massd.Subscribe(t.Context(), resource.SessionRef{SessionID: b.SessionID})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })
	return sub
}

func nextNativeMethod(t *testing.T, sub *client.Subscription, method string, kind agent.EventType, unexpected ...string) events.SessionEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		ev, err := sub.Next(ctx)
		require.NoError(t, err, "waiting for %s", method)
		if ev.Type() != string(kind) {
			continue
		}
		m, _ := ev.Meta["codex"].(map[string]any)
		nativeMethod, _ := m["method"].(string)
		require.False(t, slices.Contains(unexpected, nativeMethod), "received %s before %s", nativeMethod, method)
		if nativeMethod == method {
			return ev
		}
	}
}

func checkReminderCall(t *testing.T, peer *nativeSubmitPeer, b core.SessionBinding, observed bindingObservation) nativeSubmitCall {
	t.Helper()
	require.True(t, observed.ReminderScheduled)
	require.NotEmpty(t, observed.ReminderEventID)
	require.Equal(t, observed.ReminderEventID, observed.Reminder.ID)
	call := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, call.session)
	ev := decodeInternalBatch(t, call, observed.ReminderEventID)[0]
	require.Equal(t, replyReminder, ev.Kind)
	require.Contains(t, call.text, "Your session appears to have gone idle, and Core has not received a reply for the current request.")
	require.Contains(t, call.text, "reply_issue")
	require.Contains(t, call.text, "Summarize what you have already done without repeating the work.")
	require.Equal(t, []nativeSubmitBlock{{Type: "text", Text: call.text}}, call.blocks)
	require.Empty(t, ev.InternalInfo)
	require.Empty(t, ev.Refs)
	return call
}

func updateReminderWork(t *testing.T, issue *roleMCPClient, work core.WorkReceipt) core.WorkReceipt {
	t.Helper()
	return mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", core.TicketRequest{
		OperationID: "update", TicketID: work.Ticket.ID, ExpectedRevision: work.Ticket.Revision,
		Content: corefixture.WorkContent("Also verify the amended sample."),
	})
}

func TestReplyReminderTicketIdle(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	gate := t.TempDir()
	const stage = "ticket_before_rpc"
	release := filepath.Join(gate, "release")
	corefixture.WriteFile(t, release, "")
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	issue, issueBinding := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	// These frames share a native connection. The first turn's start bounds
	// the check that the earlier unscoped Idle produced no state update.
	first.idle()
	first.answer <- nativeSubmitAnswer{workID: "work-one"}
	started := nextNativeMethod(t, sub, "turn/started", agent.EventSessionStateUpdate, "thread/status/changed")
	require.Equal(t, "work-one", started.Meta["codex"].(map[string]any)["turnId"])
	require.Equal(t, events.Running, started.Payload().(events.StateUpdate).State)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	initial := waitTicketObservation(t, p, work.SessionBinding, "observing")
	require.Equal(t, "work-one", initial.WorkObservation.WorkID)
	require.True(t, initial.WorkObservation.Continuous)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	require.Equal(t, "awaiting_correlated_end", corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID).ReminderEligibility)
	peer.quiet(t, 300*time.Millisecond)

	// A queued update cannot consume a reply, even when the caller replays
	// the same operation after dispatch begins.
	require.NoError(t, os.Remove(release))
	require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	update := updateReminderWork(t, issue, work)
	waitWorkGate(t, gate, stage)
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
	reply := submitObservationReply(t, f, p, b, "Finished the first request")
	current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation
	require.Equal(t, work.SessionBinding.StartEventID, current.WorkEventID)
	require.Equal(t, "received", current.ReplyState)
	require.Equal(t, reply.EventID, current.ReplyEventID)
	afterReply := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID)
	require.Greater(t, afterReply.UpdatedAt, update.Ticket.UpdatedAt)
	require.Equal(t, update.Ticket.Revision, afterReply.Revision)
	deliverReminderTestReply(t, p, peer, issueBinding)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	corefixture.WriteFile(t, release, "")
	second := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, second.session)
	decodeInternalBatch(t, second, update.NotificationEventID)
	require.Equal(t, reply, submitObservationReply(t, f, p, b, "Finished the first request"))
	first.end("work-one")
	ev := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, "completed", ev.Payload().(events.StateUpdate).StopReason)
	require.Equal(t, "work-one", ev.Meta["codex"].(map[string]any)["turnId"])
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	second.answer <- nativeSubmitAnswer{workID: "work-two"}
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
	nextNativeMethod(t, sub, "turn/started", agent.EventSessionStateUpdate)
	proof := waitTicketObservation(t, p, work.SessionBinding, "observing").WorkObservation
	require.Equal(t, "work-two", proof.WorkID)
	require.Equal(t, update.NotificationEventID, proof.WorkEventID)
	require.Equal(t, "waiting", proof.ReplyState)
	require.Empty(t, proof.ReplyEventID)
	require.NotEqual(t, initial.WorkObservation.AttemptID, proof.AttemptID)

	second.notify("thread/started", map[string]any{"thread": map[string]string{"id": "child", "parentThreadId": b.SessionID}})
	child := second
	child.session = "child"
	child.end("child-work")
	ev = nextNativeMethod(t, sub, "turn/completed", agent.EventSessionNativeEvent)
	childNative := ev.Native
	require.NotNil(t, childNative)
	require.Equal(t, "codex", childNative.AgentType)
	require.Equal(t, "child", ev.Meta["codex"].(map[string]any)["sourceThreadId"])
	require.Contains(t, string(childNative.Raw), `"threadId":"child"`)
	require.Contains(t, string(childNative.Raw), `"id":"child-work"`)
	require.False(t, ev.Persistent())
	first.end("work-one")
	ev = nextNativeMethod(t, sub, "turn/completed", agent.EventSessionError)
	require.Equal(t, "stale_native_turn", ev.Payload().(events.SessionError).Reason)
	require.Equal(t, "work-one", ev.Meta["codex"].(map[string]any)["turnId"])
	peer.quiet(t, 300*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))

	second.notify("item/completed", map[string]any{
		"threadId":      b.SessionID,
		"turnId":        "work-two",
		"completedAtMs": time.Now().UnixMilli(),
		"item":          map[string]string{"type": "futureNativeItem", "id": "future-1"},
	})
	ev = nextNativeMethod(t, sub, "item/completed", agent.EventSessionNativeEvent)
	require.Equal(t, agent.NativeEventUnsupported, ev.Payload().(events.NativeEventPayload).Reason)
	native := ev.Native
	require.NotNil(t, native)
	require.Equal(t, "codex", native.AgentType)
	require.Contains(t, string(native.Raw), `"type":"futureNativeItem"`)
	require.False(t, ev.Persistent())
	unsupportedEventID := ev.EventID
	require.Equal(t, b.SessionID, ev.SessionID)
	require.Equal(t, "work-two", ev.Meta["codex"].(map[string]any)["turnId"])

	second.notify("thread/status/changed", map[string]any{
		"threadId": b.SessionID, "status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}},
	})
	waiting := nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.RequiresAction, waiting.Payload().(events.StateUpdate).State)
	peer.quiet(t, 300*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	second.idle()
	ev = nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, ev.Payload().(events.StateUpdate).State)
	ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
	require.Equal(t, ev.EventID, ended.WorkObservation.End.EventID)
	require.Equal(t, "idle", ended.WorkObservation.End.Reason)
	require.Equal(t, b.ID, ended.WorkObservation.SessionBindingID)
	require.Equal(t, b.Generation, ended.WorkObservation.Generation)
	require.Equal(t, b.SessionUID, ended.WorkObservation.SessionUID)
	require.Equal(t, b.SessionID, ended.WorkObservation.SessionID)
	require.True(t, ended.WorkObservation.Continuous)
	require.Empty(t, ended.WorkObservation.ObservationGap)
	require.Equal(t, "already_scheduled", ended.ReminderEligibility)
	reminder := checkReminderCall(t, peer, b, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "reminder-turn", complete: true}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	ev = nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, "reminder-turn", ev.Meta["codex"].(map[string]any)["turnId"])
	checkMissingReply(t, p, peer, issueBinding)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	saved := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID)
	require.Equal(t, "missing", saved.WorkObservation.ReplyState)
	require.Equal(t, ended.ReminderEventID, saved.WorkObservation.ExecutionEventID)
	require.Equal(t, "sent", saved.Reminder.Status)
	var history store.HistoryPage
	require.NoError(t, massd.History(t.Context(), resource.SessionRef{SessionID: b.SessionID}, store.HistoryQuery{}, &history))
	for _, historical := range history.Events {
		require.NotEqual(t, ended.WorkObservation.End.EventID, historical.EventID)
		require.NotEqual(t, unsupportedEventID, historical.EventID)
	}
	require.Equal(t, afterReply, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID))
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+issueBinding.OwnerID).Status)
	t.Log("Ticket observation continued after the unsupported item. Current Session idle scheduled one reminder.")
}

func TestReplyReminderNativeBurstBeforeReceipt(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, issueBinding := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	const workID = "burst-turn"
	for i := range 33 {
		delta := fmt.Sprintf("step-%02d", i)
		first.notify("item/plan/delta", map[string]any{
			"threadId": b.SessionID,
			"turnId":   workID,
			"itemId":   "work-plan",
			"delta":    delta,
		})
		ev := nextNativeMethod(t, sub, "item/plan/delta", agent.EventSessionNativeEvent)
		require.NotNil(t, ev.Native)
		require.Equal(t, "codex", ev.Native.AgentType)
		require.Equal(t, agent.NativeEventConsumed, ev.Payload().(events.NativeEventPayload).Reason)
		require.Contains(t, string(ev.Native.Raw), `"delta":"`+delta+`"`)
	}
	before := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID)
	require.Nil(t, before.WorkObservation, "only accepted work starts observation")
	first.answer <- nativeSubmitAnswer{workID: workID, endBeforeReply: true}
	ev := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, ev.Payload().(events.StateUpdate).State)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	var observed bindingObservation
	require.Eventually(t, func() bool {
		observed = corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID)
		return observed.WorkObservation != nil &&
			(observed.WorkObservation.State == "ended" || observed.WorkObservation.State == "unknown")
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "ended", observed.WorkObservation.State, "work observation: %+v", *observed.WorkObservation)
	require.True(t, observed.WorkObservation.Continuous)
	require.Equal(t, workID, observed.WorkObservation.WorkID)
	require.NotNil(t, observed.WorkObservation.End)
	require.Equal(t, ev.EventID, observed.WorkObservation.End.EventID)
	reminder := checkReminderCall(t, peer, b, observed)
	reminder.answer <- nativeSubmitAnswer{workID: "reminder-turn", complete: true}
	corefixture.WaitWorkEvent(t, p, observed.ReminderEventID, "sent")
	checkMissingReply(t, p, peer, issueBinding)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
}

func TestReplyReminderAfterCrashAndDuplicate(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	corefixture.WriteFile(t, release, "")
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=ticket_before_claim", "SUPERAGENT_TEST_GATE_DIR="+gate)
	issue, issueBinding := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	require.NoError(t, os.Remove(release))
	first.answer <- nativeSubmitAnswer{workID: "early-finish", endBeforeReply: true}
	ev := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
	require.Equal(t, ev.EventID, ended.WorkObservation.End.EventID)
	require.True(t, ended.ReminderScheduled)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending").SentAt)
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, true)

	settleGate := t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+settleGate)
	require.Equal(t, ended.WorkObservation, corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID).WorkObservation)
	firstReminder := checkReminderCall(t, peer, b, ended)
	firstReminder.answer <- nativeSubmitAnswer{workID: "first-reminder", complete: true}
	waitWorkGate(t, settleGate, "internal_event_before_settlement")
	require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "dispatching").SentAt)
	p.Stop(t, true)

	p = f.Start()
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "dispatching")
	retry := checkReminderCall(t, peer, b, ended)
	require.Equal(t, firstReminder.text, retry.text)
	retry.answer <- nativeSubmitAnswer{workID: "duplicate-reminder", complete: true}
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent").SentAt)
	checkMissingReply(t, p, peer, issueBinding)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	t.Log("The CLI sent turn completion before its prompt response. SIGKILL after scheduling preserved the pending Event. SIGKILL after native reminder acceptance retained the same Event and wire batch on retry.")
}

func TestReplyReminderObservationGaps(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	sockets := make(chan func(), 8)
	proxy := corefixture.ProxyRPC(t, endpoint, func(method string, disconnect func()) bool {
		if method == "session.subscribe" {
			sockets <- disconnect
		}
		return false
	}, func() {})
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, issueBinding := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	first.answer <- nativeSubmitAnswer{workID: "work-before-disconnect"}
	waitTicketObservation(t, p, work.SessionBinding, "observing")
	select {
	case cut := <-sockets:
		cut()
	case <-time.After(4 * time.Second):
		t.Fatal("Core subscription was not intercepted")
	}
	select {
	case <-sockets:
	case <-time.After(6 * time.Second):
		t.Fatal("Core did not resubscribe")
	}
	first.end("work-before-disconnect")
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
	require.False(t, ended.WorkObservation.Continuous)
	reminder := checkReminderCall(t, peer, b, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "recovered-reminder"}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	require.Eventually(t, func() bool {
		return corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation.ActivityObserved
	}, 5*time.Second, 20*time.Millisecond)
	p.Stop(t, true)
	reminder.end("recovered-reminder")
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	p = f.Start()
	checkMissingReply(t, p, peer, issueBinding)
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"), 1)
	require.Equal(t, "missing", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation.ReplyState)
	peer.quiet(t, 350*time.Millisecond)
}

func checkMissingReply(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, issue core.SessionBinding) {
	t.Helper()
	call := peer.next(t, "turn/start")
	require.Equal(t, issue.SessionID, call.session)
	ev := decodeInternalBatch(t, call)[0]
	require.Equal(t, "ticket_reply_missing", ev.Kind)
	call.answer <- nativeSubmitAnswer{workID: "review-silence", complete: true}
	corefixture.WaitWorkEvent(t, p, ev.ID, "sent")
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"), 1)
}

func TestTicketReplyReminderReplyAndCancellationFences(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"reply-first", "reopen-with-work", "reminder-first", "cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			endpoint, massd := startEventTestMassd(t, peer)
			f, _ := corefixture.EventFixture(t, endpoint)
			gate := t.TempDir()
			stage := "ticket_before_rpc"
			release := filepath.Join(gate, "release")
			corefixture.WriteFile(t, release, "")
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
			issue, issueBinding := startReminderIssue(t, f, p, peer)
			work, b, first := startReminderWorker(t, f, p, peer, issue)
			sub := watchNative(t, massd, b)
			first.answer <- nativeSubmitAnswer{workID: "work-with-reply-race"}
			waitTicketObservation(t, p, work.SessionBinding, "observing")
			req := core.ReplyIssueRequest{OperationID: "reply", Content: corefixture.MarkdownReply("Done")}
			token := corefixture.RoleToken(t, f, b)
			if scenario == "reply-first" || scenario == "reopen-with-work" {
				reply := corefixture.RoleWork[core.ReplyReceipt](t, p, token, "reply_issue", req)
				first.end("work-with-reply-race")
				nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
				deliverReminderTestReply(t, p, peer, issueBinding)
				ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
				require.False(t, ended.ReminderScheduled)
				require.Equal(t, "reply_received", ended.ReminderEligibility)
				require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
				done := mcpWork[core.WorkReceipt](t, issue, "complete_ticket", acceptance("accept", work.Ticket, reply.EventID))
				require.Equal(t, "completed", done.Ticket.Status)
				stop := corefixture.WaitObservedStop(t, p, "session-bindings", b.ID)
				require.Equal(t, "noActiveWork", stop.Receipt.Result)
				require.Equal(t, "already_ended", stop.WorkState)
				require.Empty(t, stop.ObservationGap)
				code, body := corefixture.Request(t, http.MethodGet, p.Endpoint, "/status", "", nil)
				require.Equal(t, http.StatusOK, code)
				var status struct{ Core core.CoreStatus }
				require.NoError(t, json.Unmarshal(body, &status))
				require.Zero(t, status.Core.UnknownStops)
				require.Nil(t, corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).Close)
				oldAuth, ok := peer.nativeAuth.Load(b.SessionID)
				require.True(t, ok && oldAuth == "Bearer "+token)
				request := corefixture.StartRequest("again", done.Ticket)
				tool := "reopen_ticket"
				if scenario == "reply-first" {
					pending := mcpWork[core.WorkReceipt](t, issue, tool, reopenRequest("pure", done.Ticket))
					require.Equal(t, "pending", pending.Ticket.Status)
					require.Empty(t, pending.Ticket.CurrentSessionBindingID)
					request = corefixture.StartRequest("again", pending.Ticket)
					tool = "send_to_ticket"
				}
				gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
				peer.resumeGates.Store(b.SessionID, gate)
				next := mcpWork[core.WorkReceipt](t, issue, tool, request)
				select {
				case <-gate.entered:
				case <-time.After(6 * time.Second):
					close(gate.release)
					t.Fatal("resume did not start")
				}
				var opening resource.Session
				openErr := massd.GetSession(t.Context(), resource.SessionRef{SessionID: b.SessionID}, &opening)
				crash := scenario == "reopen-with-work"
				if crash {
					p.Stop(t, true)
				}
				retired, readErr := os.ReadFile(corefixture.CapabilityPath(f, b))
				currentFile, newErr := os.ReadFile(corefixture.CapabilityPath(f, *next.SessionBinding))
				if crash {
					close(gate.release)
					p = f.Start()
					issue = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", issueBinding.OwnerID, "ready"))
				} else {
					func() {
						defer close(gate.release)
						require.Eventually(t, func() bool {
							record := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+next.SessionBinding.ID)
							return record.State == "pending" && strings.HasPrefix(record.LastError, "session_prepare_")
						}, 10*time.Second, 25*time.Millisecond)
					}()
				}
				require.NoError(t, openErr)
				require.Equal(t, "opening", string(opening.Status.State))
				require.Equal(t, b.SessionUID, opening.Metadata.UID)
				require.Equal(t, corefixture.CapabilityPath(f, *next.SessionBinding), (*opening.Spec.MCPServers)[0].Headers[0].ValueFrom.FileKeyRef.Path)
				require.NoError(t, newErr)
				if readErr == nil && bytes.Equal(retired, currentFile) {
					t.Errorf("retired path exposed the next credential during resume (Core killed=%v)", crash)
				} else if readErr != nil {
					require.ErrorIs(t, readErr, os.ErrNotExist)
				}
				require.Equal(t, next, mcpWork[core.WorkReceipt](t, issue, tool, request))
				request.Content = corefixture.WorkContent("Different request")
				mcpWorkError(t, issue, tool, "conflict", request)
				fresh := corefixture.WaitBinding(t, p, "ticket", next.SessionBinding.ID, "ready")
				require.Equal(t, b.SessionID, fresh.SessionID)
				require.Equal(t, b.SessionUID, fresh.SessionUID)
				require.Equal(t, b.Generation+1, fresh.Generation)
				require.Equal(t, b.ID, fresh.PreviousSessionBindingID)
				require.Nil(t, fresh.Stop)
				require.Nil(t, fresh.Close)
				second := peer.next(t, "turn/start")
				require.Equal(t, b.SessionID, second.session)
				decodeInternalBatch(t, second, next.NotificationEventID)
				second.accept()
				corefixture.WaitWorkEvent(t, p, next.NotificationEventID, "sent")
				newToken := corefixture.RoleToken(t, f, fresh)
				newAuth, ok := peer.nativeAuth.Load(b.SessionID)
				require.True(t, ok && newAuth == "Bearer "+newToken && newAuth != oldAuth)
				require.NoFileExists(t, corefixture.CapabilityPath(f, b))
				statusCode, data := corefixture.RequestMCPTool(t, p.Endpoint, "get_ticket", token, struct{}{})
				errorCode(t, statusCode, data, http.StatusConflict, "stale_binding")
				current := corefixture.RoleWork[core.WorkReceipt](t, p, newToken, "get_ticket", struct{}{})
				require.Equal(t, fresh.ID, current.Ticket.CurrentSessionBindingID)
				require.Equal(t, b.OwnerID, current.Ticket.ID)
				bindings := ticketBindings(t, p)
				require.Len(t, bindings, 2)
				for _, binding := range bindings {
					if binding.ID != fresh.ID {
						require.Equal(t, "revoked", binding.State)
					}
				}
				return
			}
			require.NoError(t, os.Remove(release))
			require.NoError(t, os.Remove(filepath.Join(gate, stage)))
			first.end("work-with-reply-race")
			ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
			require.True(t, ended.ReminderScheduled)
			waitWorkGate(t, gate, stage)
			corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending")
			if scenario == "reminder-first" {
				reply := corefixture.RoleWork[core.ReplyReceipt](t, p, token, "reply_issue", req)
				require.NotEmpty(t, reply.EventID)
			} else {
				canceled := mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-reminder", work.Ticket))
				require.Equal(t, "canceled", canceled.Ticket.Status)
				require.Equal(t, "revoked", canceled.SessionBinding.State)
			}
			corefixture.WriteFile(t, release, "")
			require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "superseded").SentAt)
			if scenario == "reminder-first" {
				deliverReminderTestReply(t, p, peer, issueBinding)
				ended.ReminderEventID = ""
			}
			peer.quiet(t, 300*time.Millisecond)
			require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
			require.Equal(t, ended.ReminderEventID, corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID).ReminderEventID)
		})
	}
}

func deliverReminderTestReply(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, issue core.SessionBinding) {
	t.Helper()
	reply := peer.next(t, "turn/start")
	require.Equal(t, issue.SessionID, reply.session)
	ev := decodeInternalBatch(t, reply)[0]
	require.Equal(t, "ticket_reply", ev.Kind)
	reply.answer <- nativeSubmitAnswer{workID: "review-ticket-reply", complete: true}
	corefixture.WaitWorkEvent(t, p, ev.ID, "sent")
}

func TestObservationReplyCommitRecovery(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	corefixture.WriteFile(t, release, "")
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=issue_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
	issue, owner := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	first.answer <- nativeSubmitAnswer{workID: "A"}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	update := updateReminderWork(t, issue, work)
	second := peer.next(t, "turn/start")
	second.answer <- nativeSubmitAnswer{workID: "B"}
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
	supplement := func(id string, ticket core.Ticket, state string) core.Ticket {
		t.Helper()
		receipt := mcpWork[core.WorkReceipt](t, issue, "supplement_ticket", corefixture.TicketLifecycle(id, ticket))
		call := peer.next(t, "thread/inject_items")
		decodeInternalBatch(t, call, receipt.NotificationEventID)
		call.accept()
		corefixture.WaitWorkEvent(t, p, receipt.NotificationEventID, "sent")
		o := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation
		require.Equal(t, update.NotificationEventID, o.WorkEventID)
		require.Equal(t, state, o.ReplyState)
		if state == "received" {
			require.NotEmpty(t, o.ReplyEventID)
		}
		return receipt.Ticket
	}
	updated := supplement("before", update.Ticket, "waiting")
	require.NoError(t, os.Remove(release))
	req := core.ReplyIssueRequest{OperationID: "answer", Content: corefixture.MarkdownReply("A and B checked")}
	reply := corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "pending")
	p.Stop(t, true)
	second.end("B")
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	deliverReminderTestReply(t, p, peer, owner)
	issue = startRoleMCP(t, f, owner)
	require.Equal(t, reply, corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req))
	supplement("after", updated, "received")
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 1)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	peer.quiet(t, 350*time.Millisecond)
}

func TestObservationOfflineIdleAndLateReply(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, mass, b)
	first.answer <- nativeSubmitAnswer{workID: "offline"}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	p.Stop(t, true)
	first.end("offline")
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	gate := t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE=issue_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
	ended := waitTicketObservation(t, p, &b, "ended")
	require.Equal(t, "reminded", ended.WorkObservation.ReplyState)
	require.False(t, ended.WorkObservation.Continuous)
	require.Empty(t, ended.WorkObservation.End.EventID)
	reminder := checkReminderCall(t, peer, b, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "reminding"}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	reminder.end("reminding")
	reminder.idle()
	reminder.idle()
	waitWorkGate(t, gate, "issue_before_rpc")
	notices := corefixture.WorkEvents(t, p, "ticket_reply_missing")
	require.Len(t, notices, 1)
	require.Equal(t, "pending", notices[0].Status)
	p.Stop(t, true)
	p = f.Start()
	checkMissingReply(t, p, peer, owner)
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	reply := corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", core.ReplyIssueRequest{Content: corefixture.MarkdownReply("Late results")})
	deliverReminderTestReply(t, p, peer, owner)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID)
	require.Equal(t, "received", current.WorkObservation.ReplyState)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"), 1)
}

func commitTicketInputBeforeSettlement(t *testing.T, mass *client.Client, b core.SessionBinding, gate string, call nativeSubmitCall, id string) {
	t.Helper()
	recordRunningTicketInput(t, mass, b, gate, call, id)
	call.end(id)
}

func recordRunningTicketInput(t *testing.T, mass *client.Client, b core.SessionBinding, gate string, call nativeSubmitCall, id string) {
	t.Helper()
	const stage = "internal_event_before_settlement"
	call.answer <- nativeSubmitAnswer{workID: id}
	waitWorkGate(t, gate, stage)
	call.notify("item/completed", map[string]any{
		"threadId": call.session, "turnId": id, "completedAtMs": time.Now().UnixMilli(),
		"item": map[string]any{"type": "userMessage", "id": id, "content": []any{map[string]any{"type": "text", "text": call.text, "text_elements": []any{}}}},
	})
	require.Eventually(t, func() bool {
		var page store.HistoryPage
		if mass.History(t.Context(), resource.SessionRef{SessionID: b.SessionID}, store.HistoryQuery{Limit: 20}, &page) != nil {
			return false
		}
		for _, event := range page.Events {
			m, ok := event.Payload().(events.UserMessage)
			if ok && len(m.Content) == 1 && m.Content[0].Text != nil && m.Content[0].Text.Text == call.text {
				return true
			}
		}
		return false
	}, 5*time.Second, 25*time.Millisecond)
}

func TestObservationReplyBeforeFirstSettlement(t *testing.T) {
	for _, scenario := range []string{"normal", "restart"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			endpoint, mass := startEventTestMassd(t, peer)
			f, _ := corefixture.EventFixture(t, endpoint)
			gate := t.TempDir()
			release := filepath.Join(gate, "release")
			corefixture.WriteFile(t, release, "")
			const stage = "internal_event_before_settlement"
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			issue, owner := startReminderIssue(t, f, p, peer)
			work, b, first := startReminderWorker(t, f, p, peer, issue)
			require.NoError(t, os.Remove(release))
			require.NoError(t, os.Remove(filepath.Join(gate, stage)))

			commitTicketInputBeforeSettlement(t, mass, b, gate, first, "early")
			corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "dispatching")
			req := core.ReplyIssueRequest{OperationID: "early-reply", Content: corefixture.MarkdownReply("Work complete")}
			reply := corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req)
			require.NotEmpty(t, reply.EventID)
			if scenario == "restart" {
				p.Stop(t, true)
				p = f.Start()
			} else {
				corefixture.WriteFile(t, release, "")
			}
			corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
			current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID)
			require.NotNil(t, current.WorkObservation)
			require.Equal(t, work.NotificationEventID, current.WorkObservation.WorkEventID)
			require.Equal(t, "received", current.WorkObservation.ReplyState)
			require.Equal(t, reply.EventID, current.WorkObservation.ReplyEventID)
			if scenario == "restart" {
				require.Equal(t, "confirmed_by_history", current.WorkObservation.ObservationGap)
			} else {
				ended := waitTicketObservation(t, p, &b, "ended")
				require.Equal(t, "received", ended.WorkObservation.ReplyState)
				require.Equal(t, reply.EventID, ended.WorkObservation.ReplyEventID)
			}
			require.Equal(t, reply, corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req))
			deliverReminderTestReply(t, p, peer, owner)
			corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
			peer.quiet(t, 350*time.Millisecond)
			require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 1)
			require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
		})
	}
}

func submitObservationReply(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, b core.SessionBinding, id string) core.ReplyReceipt {
	t.Helper()
	return corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue",
		core.ReplyIssueRequest{OperationID: id, Content: corefixture.MarkdownReply(id)})
}

func startAnsweredTicket(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient, owner core.SessionBinding) (core.WorkReceipt, core.SessionBinding, core.ReplyReceipt) {
	t.Helper()
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	first.answer <- nativeSubmitAnswer{workID: "A"}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	initial := submitObservationReply(t, f, p, b, "first")
	deliverReminderTestReply(t, p, peer, owner)
	first.end("A")
	previous := waitTicketObservation(t, p, &b, "ended").WorkObservation
	require.Equal(t, "received", previous.ReplyState)
	require.Equal(t, initial.EventID, previous.ReplyEventID)
	return work, b, initial
}

func TestObservationReplyBeforeUpdateSettlement(t *testing.T) {
	for _, scenario := range []string{"running", "ended", "restart", "rpc_in_flight"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			endpoint, mass := startEventTestMassd(t, peer)
			f, _ := corefixture.EventFixture(t, endpoint)
			gate := t.TempDir()
			release := filepath.Join(gate, "release")
			corefixture.WriteFile(t, release, "")
			const stage = "internal_event_before_settlement"
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			issue, owner := startReminderIssue(t, f, p, peer)
			work, b, initial := startAnsweredTicket(t, f, p, peer, issue, owner)
			require.NoError(t, os.Remove(release))
			require.NoError(t, os.Remove(filepath.Join(gate, stage)))
			update := updateReminderWork(t, issue, work)
			second := peer.next(t, "turn/start")
			require.Equal(t, b.SessionID, second.session)
			decodeInternalBatch(t, second, update.NotificationEventID)
			switch scenario {
			case "running":
				recordRunningTicketInput(t, mass, b, gate, second, "B")
			case "ended", "restart":
				commitTicketInputBeforeSettlement(t, mass, b, gate, second, "B")
			}
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "dispatching")
			answer := submitObservationReply(t, f, p, b, "second")
			require.NotEmpty(t, answer.EventID)
			require.NotEqual(t, initial.EventID, answer.EventID)
			before := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation
			require.Equal(t, work.NotificationEventID, before.WorkEventID)
			require.Equal(t, initial.EventID, before.ReplyEventID)
			if scenario == "rpc_in_flight" {
				second.answer <- nativeSubmitAnswer{workID: "B"}
				waitWorkGate(t, gate, stage)
			}
			if scenario == "restart" {
				p.Stop(t, true)
				p = f.Start()
			} else {
				corefixture.WriteFile(t, release, "")
			}
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
			current := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation
			require.Equal(t, update.NotificationEventID, current.WorkEventID)
			require.Equal(t, "received", current.ReplyState)
			require.Equal(t, answer.EventID, current.ReplyEventID)
			if scenario == "restart" {
				require.Equal(t, "confirmed_by_history", current.ObservationGap)
			} else {
				if scenario == "running" || scenario == "rpc_in_flight" {
					second.end("B")
				}
				require.Equal(t, "received", waitTicketObservation(t, p, &b, "ended").WorkObservation.ReplyState)
			}
			require.Equal(t, answer, submitObservationReply(t, f, p, b, "second"))
			deliverReminderTestReply(t, p, peer, owner)
			corefixture.WaitWorkEvent(t, p, answer.EventID, "sent")
			require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 2)
			require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
			require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
		})
	}
}

func TestObservationReplyAfterCrashBeforeHistory(t *testing.T) {
	for _, scenario := range []string{"ended", "running", "earlier_attempt"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			endpoint, mass := startEventTestMassd(t, peer)
			var pause atomic.Bool
			reached := make(chan struct{})
			resume := make(chan struct{})
			defer close(resume)
			method := "session.history"
			if scenario == "earlier_attempt" {
				method = "session.prompt"
			}
			proxy := corefixture.ControlRPC(t, endpoint, func(name string) (string, string, bool) {
				if name != method || !pause.Swap(false) {
					return "", "", false
				}
				close(reached)
				select {
				case <-resume:
				case <-t.Context().Done():
				}
				return "conflict", "input_in_flight", name == "session.prompt"
			}, nil)
			f, _ := corefixture.EventFixture(t, proxy)
			gate := t.TempDir()
			release := filepath.Join(gate, "release")
			corefixture.WriteFile(t, release, "")
			const stage = "internal_event_before_settlement"
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			issue, owner := startReminderIssue(t, f, p, peer)
			work, b, initial := startAnsweredTicket(t, f, p, peer, issue, owner)
			require.NoError(t, os.Remove(release))
			require.NoError(t, os.Remove(filepath.Join(gate, stage)))
			update := updateReminderWork(t, issue, work)
			second := peer.next(t, "turn/start")
			decodeInternalBatch(t, second, update.NotificationEventID)
			switch scenario {
			case "ended":
				commitTicketInputBeforeSettlement(t, mass, b, gate, second, "B")
			case "running":
				recordRunningTicketInput(t, mass, b, gate, second, "B")
			case "earlier_attempt":
				// History lags the receipt. Let recovery admit a second attempt.
				second.answer <- nativeSubmitAnswer{workID: "turn-" + second.session}
				waitWorkGate(t, gate, stage)
			}
			p.Stop(t, true)
			pause.Store(true)
			p = f.Start()
			select {
			case <-reached:
			case <-time.After(8 * time.Second):
				t.Fatalf("recovery did not reach %s", method)
			}
			require.Equal(t, initial, submitObservationReply(t, f, p, b, "first"))
			answer := submitObservationReply(t, f, p, b, "second")
			require.NotEmpty(t, answer.EventID)
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "dispatching")
			before := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation
			require.Equal(t, initial.EventID, before.ReplyEventID)
			if scenario == "earlier_attempt" {
				commitNativeHistory(t, mass, second)
			}
			resume <- struct{}{}
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
			deliverReminderTestReply(t, p, peer, owner)
			corefixture.WaitWorkEvent(t, p, answer.EventID, "sent")
			require.Equal(t, answer, submitObservationReply(t, f, p, b, "second"))
			if scenario == "running" {
				waitTicketObservation(t, p, &b, "observing")
				second.end("B")
			}
			ended := waitTicketObservation(t, p, &b, "ended")
			require.Equal(t, update.NotificationEventID, ended.WorkObservation.WorkEventID)
			require.Equal(t, "confirmed_by_history", ended.WorkObservation.ObservationGap)
			require.Equal(t, "received", ended.WorkObservation.ReplyState)
			require.Equal(t, answer.EventID, ended.WorkObservation.ReplyEventID)
			require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 2)
			require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
			require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
			require.Empty(t, corefixture.WorkEvents(t, p, "ticket_execution_unconfirmed"))
		})
	}
}

func TestReminderRecoveryWithCommittedInputHistory(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	corefixture.WriteFile(t, release, "")
	const stage = "internal_event_before_settlement"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	issue, owner := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	require.NoError(t, os.Remove(release))
	require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	acceptThenCrash := func(call nativeSubmitCall, id string) {
		t.Helper()
		commitTicketInputBeforeSettlement(t, mass, b, gate, call, id)
		p.Stop(t, true)
		require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	}
	acceptThenCrash(first, "accepted-work")
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	ended := waitTicketObservation(t, p, &b, "ended")
	reminder := checkReminderCall(t, peer, b, ended)
	acceptThenCrash(reminder, "accepted-reminder")
	p = f.Start()
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	call := peer.next(t, "turn/start")
	require.Equal(t, owner.SessionID, call.session)
	ev := decodeInternalBatch(t, call)[0]
	require.Equal(t, "ticket_execution_unconfirmed", ev.Kind)
	call.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitWorkEvent(t, p, ev.ID, "sent")
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	require.Equal(t, "unconfirmed", corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation.ReplyState)
	peer.quiet(t, 300*time.Millisecond)
}

func TestObservationRecoveryRunningThenBlock(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, mass, b)
	first.answer <- nativeSubmitAnswer{workID: "busy"}
	nextNativeMethod(t, sub, "turn/started", agent.EventSessionStateUpdate)
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	p.Stop(t, true)
	gate := t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE=ticket_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
	recovered := waitTicketObservation(t, p, &b, "observing")
	require.True(t, recovered.WorkObservation.ActivityObserved)
	require.False(t, recovered.WorkObservation.Continuous)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	first.end("busy")
	ended := waitTicketObservation(t, p, &b, "ended")
	waitWorkGate(t, gate, "ticket_before_rpc")
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending")
	p.Stop(t, true)
	gate = t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE=ticket_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
	waitWorkGate(t, gate, "ticket_before_rpc")
	issue = startRoleMCP(t, f, owner)
	blocked := mcpWork[core.WorkReceipt](t, issue, "block_ticket", corefixture.TicketLifecycle("blocked", work.Ticket))
	require.Equal(t, "blocked", blocked.Ticket.Status)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "")
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "superseded")
	require.Nil(t, corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID).WorkObservation)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	peer.quiet(t, 350*time.Millisecond)
}

func TestObservationMissingSessionBeforeDelivery(t *testing.T) {
	for _, scenario := range []string{"received", "no-observation", "reply_during_failed_attempt"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			endpoint, _ := startEventTestMassd(t, peer)
			var missing atomic.Pointer[core.SessionBinding]
			var reads atomic.Int32
			proxy := corefixture.MissingSessionRPC(t, endpoint, func(id string) bool {
				if target := missing.Load(); target != nil && id == target.SessionID {
					reads.Add(1)
					return true
				}
				return false
			})
			var reject atomic.Bool
			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			if scenario == "reply_during_failed_attempt" {
				proxy = corefixture.ControlRPC(t, proxy, func(method string) (string, string, bool) {
					if method != "session.prompt" || !reject.Swap(false) {
						return "", "", false
					}
					close(started)
					select {
					case <-release:
					case <-t.Context().Done():
					}
					return "conflict", "input_in_flight", true
				}, nil)
			}
			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			issue, owner := startReminderIssue(t, f, p, peer)
			work, b, first := startReminderWorker(t, f, p, peer, issue)
			first.answer <- nativeSubmitAnswer{workID: "A"}
			corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
			if scenario != "no-observation" {
				corefixture.RoleWork[core.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", core.ReplyIssueRequest{Content: corefixture.MarkdownReply("A complete")})
				deliverReminderTestReply(t, p, peer, owner)
			} else {
				work = mcpWork[core.WorkReceipt](t, issue, "block_ticket", corefixture.TicketLifecycle("block", work.Ticket))
			}
			first.end("A")
			if scenario == "reply_during_failed_attempt" {
				reject.Store(true)
			} else {
				missing.Store(&b)
			}
			update := updateReminderWork(t, issue, work)
			var reply core.ReplyReceipt
			if scenario == "reply_during_failed_attempt" {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("update did not reach MASS")
				}
				reply = submitObservationReply(t, f, p, b, "second")
				deliverReminderTestReply(t, p, peer, owner)
				corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "dispatching")
				missing.Store(&b)
				release <- struct{}{}
			}
			var pending core.SessionBinding
			require.Eventually(t, func() bool {
				pending = corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+b.ID)
				return pending.State == "pending" && pending.LastError == "session_missing"
			}, 6*time.Second, 25*time.Millisecond)
			require.Nil(t, pending.Close)
			if scenario != "no-observation" {
				require.Equal(t, "received", pending.WorkObservation.ReplyState)
				require.Equal(t, work.NotificationEventID, pending.WorkObservation.WorkEventID)
			} else {
				require.Nil(t, pending.WorkObservation)
			}
			const kind = "ticket_execution_unconfirmed"
			notices := corefixture.WorkEvents(t, p, kind)
			require.Len(t, notices, 1, "pending work %s needs its own notice", update.NotificationEventID)
			require.Len(t, notices[0].Refs, 2)
			require.JSONEq(t, fmt.Sprintf(`{"kind":"internal_event","id":%q}`, update.NotificationEventID), string(notices[0].Refs[1]))
			notice := peer.next(t, "turn/start")
			require.Equal(t, owner.SessionID, notice.session)
			decodeInternalBatch(t, notice, notices[0].ID)
			notice.answer <- nativeSubmitAnswer{complete: true}
			corefixture.WaitWorkEvent(t, p, notices[0].ID, "sent")
			p.Stop(t, true)
			reads.Store(0)
			p = f.Start()
			require.Eventually(t, func() bool { return reads.Load() >= 2 }, 7*time.Second, 25*time.Millisecond)
			require.Len(t, corefixture.WorkEvents(t, p, kind), 1)
			require.Len(t, ticketBindings(t, p), 1)
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
			missing.Store(nil)
			next := peer.next(t, "turn/start")
			require.Equal(t, b.SessionID, next.session)
			decodeInternalBatch(t, next, update.NotificationEventID)
			next.answer <- nativeSubmitAnswer{workID: "B"}
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
			restored := corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
			require.Equal(t, b.SessionUID, restored.SessionUID)
			require.Equal(t, update.NotificationEventID, restored.WorkObservation.WorkEventID)
			if scenario == "reply_during_failed_attempt" {
				require.Equal(t, "received", restored.WorkObservation.ReplyState)
				require.Equal(t, reply.EventID, restored.WorkObservation.ReplyEventID)
			} else {
				require.Equal(t, "waiting", restored.WorkObservation.ReplyState)
			}
			require.Len(t, corefixture.WorkEvents(t, p, kind), 1)
			require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
		})
	}
}

func TestTicketReopenDrainsLateStop(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, owner := startReminderIssue(t, f, p, peer)
	work, old, first := startReminderWorker(t, f, p, peer, issue)
	first.accept()
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	gate := &nativeOpenGate{entered: make(chan struct{}), release: make(chan struct{})}
	peer.interruptGate.Store(gate)
	t.Cleanup(func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	})
	done := mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", work.Ticket))
	select {
	case <-gate.entered:
	case <-time.After(4 * time.Second):
		t.Fatal("old interrupt did not start")
	}
	issueToken := corefixture.RoleToken(t, f, owner)
	statuses := make(chan int, 2)
	for _, op := range []string{"again-a", "again-b"} {
		go func() {
			status, _ := corefixture.RequestMCPTool(t, p.Endpoint, "reopen_ticket", issueToken, corefixture.StartRequest(op, done.Ticket))
			statuses <- status
		}()
	}
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{<-statuses, <-statuses})
	next := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID)
	require.Len(t, ticketBindings(t, p), 2)
	pending := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+next.CurrentSessionBindingID)
	require.Equal(t, "pending", pending.State)
	require.False(t, pending.PreparationStarted)
	peer.quiet(t, 150*time.Millisecond)
	close(gate.release)
	corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
	fresh := corefixture.WaitBinding(t, p, "ticket", pending.ID, "ready")
	require.Equal(t, old.SessionUID, fresh.SessionUID)
	require.Nil(t, fresh.Stop)
	second := peer.next(t, "turn/start")
	require.Equal(t, old.SessionID, second.session)
	decodeInternalBatch(t, second, fresh.StartEventID)
	second.accept()
	corefixture.WaitWorkEvent(t, p, fresh.StartEventID, "sent")
	require.Equal(t, fresh.ID, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID).CurrentSessionBindingID)
}
