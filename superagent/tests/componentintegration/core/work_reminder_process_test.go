package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

const replyReminder = "reply_reminder"

type bindingObservation struct {
	sessionpkg.SessionBinding
	ReminderScheduled   bool                        `json:"reminderScheduled"`
	ReminderEligibility string                      `json:"reminderEligibility"`
	Reminder            corefixture.WorkEventRecord `json:"reminder"`
}

func waitReminder(t *testing.T, p *corefixture.Process, value any) bindingObservation {
	t.Helper()
	var id string
	switch x := value.(type) {
	case *sessionpkg.SessionBinding:
		id = x.ID
	case sessionpkg.SessionBinding:
		id = x.ID
	default:
		t.Fatalf("unsupported binding type %T", value)
	}
	var observed bindingObservation
	require.Eventually(t, func() bool {
		observed = corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+id)
		return observed.ReminderScheduled
	}, 5*time.Second, 20*time.Millisecond, "waiting for reminder on %s", id)
	return observed
}

func startReminderIssue(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer) (*roleMCPClient, sessionpkg.SessionBinding) {
	t.Helper()
	router := startRoleMCP(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	b, _ := nativeWorkIssue(t, f, p, peer, router, "missing-reply")
	return startRoleMCP(t, f, b), b
}

func startReminderWorker(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient) (ticketpkg.WorkReceipt, sessionpkg.SessionBinding, nativeSubmitCall) {
	t.Helper()
	req := corefixture.TicketInput(f.Dir, "work")
	req.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", req)
	b := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	first := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, b.SessionID), first.session)
	decodeInternalBatch(t, first, work.SessionBinding.StartEventID)
	return work, b, first
}

func watchNative(t *testing.T, massd *client.Client, b sessionpkg.SessionBinding) *client.Subscription {
	t.Helper()
	sub, err := massd.SubscribeChatV7(t.Context(), resource.SessionRef{Namespace: b.Namespace, Name: b.Name})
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

func checkReminderCall(t *testing.T, peer *nativeSubmitPeer, b sessionpkg.SessionBinding, observed bindingObservation) nativeSubmitCall {
	t.Helper()
	require.True(t, observed.ReminderScheduled)
	require.NotEmpty(t, observed.ReminderEventID)
	require.Equal(t, observed.ReminderEventID, observed.Reminder.ID)
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, b.SessionID), call.session)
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

func updateReminderWork(t *testing.T, issue *roleMCPClient, work ticketpkg.WorkReceipt) ticketpkg.WorkReceipt {
	t.Helper()
	return mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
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
	first.idle()
	idle := nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, idle.Payload().(events.StateUpdate).State)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	first.answer <- nativeSubmitAnswer{workID: "work-one"}
	active := nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate, "turn/started")
	require.Equal(t, events.Running, active.Payload().(events.StateUpdate).State)
	started := nextNativeMethod(t, sub, "turn/started", agent.EventSessionStateUpdate, "thread/status/changed")
	require.Equal(t, "work-one", started.Meta["codex"].(map[string]any)["turnId"])
	require.Equal(t, events.Running, started.Payload().(events.StateUpdate).State)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	require.Equal(t, "awaiting_idle", corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID).ReminderEligibility)
	peer.quiet(t, 300*time.Millisecond)

	// A queued update cannot consume a reply, even when the caller replays
	// the same operation after dispatch begins.
	require.NoError(t, os.Remove(release))
	require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	update := updateReminderWork(t, issue, work)
	waitWorkGate(t, gate, stage)
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "pending")
	reply := submitObservationReply(t, f, p, b, "Finished the first request")
	afterReply := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+work.Ticket.ID)
	require.Greater(t, afterReply.UpdatedAt, update.Ticket.UpdatedAt)
	require.Equal(t, update.Ticket.Revision, afterReply.Revision)
	deliverReminderTestReply(t, p, peer, issueBinding)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	corefixture.WriteFile(t, release, "")
	second := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, b.SessionID), second.session)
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

	second.notify("thread/started", map[string]any{"thread": map[string]string{"id": "child", "parentThreadId": second.session}})
	child := second
	child.session = "child"
	child.completeTurn("child-work")
	ev = nextNativeMethod(t, sub, "turn/completed", agent.EventSessionNativeEvent)
	childNative := ev.Native
	require.NotNil(t, childNative)
	require.Equal(t, "codex", childNative.AgentType)
	require.Equal(t, "child", ev.Meta["codex"].(map[string]any)["sourceThreadId"])
	require.Contains(t, string(childNative.Raw), `"threadId":"child"`)
	require.Contains(t, string(childNative.Raw), `"id":"child-work"`)
	require.False(t, ev.Persistent())
	first.completeTurn("work-one")
	ev = nextNativeMethod(t, sub, "turn/completed", agent.EventSessionError)
	require.Equal(t, "stale_native_turn", ev.Payload().(events.SessionError).Reason)
	require.Equal(t, "work-one", ev.Meta["codex"].(map[string]any)["turnId"])
	peer.quiet(t, 300*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))

	second.notify("item/completed", map[string]any{
		"threadId":      second.session,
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
	require.Equal(t, b.Namespace, ev.Namespace)
	require.Equal(t, b.Name, ev.SessionName)
	require.Equal(t, &events.AgentOrigin{RuntimeName: b.RuntimeRef, SessionID: second.session}, ev.Agent)
	require.Equal(t, "work-two", ev.Meta["codex"].(map[string]any)["turnId"])

	second.notify("thread/status/changed", map[string]any{
		"threadId": second.session, "status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}},
	})
	waiting := nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.RequiresAction, waiting.Payload().(events.StateUpdate).State)
	peer.quiet(t, 300*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	second.idle()
	ev = nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, ev.Payload().(events.StateUpdate).State)
	ended := waitReminder(t, p, work.SessionBinding)
	require.Equal(t, "already_scheduled", ended.ReminderEligibility)
	reminder := checkReminderCall(t, peer, b, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "reminder-turn", complete: true}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	ev = nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, "reminder-turn", ev.Meta["codex"].(map[string]any)["turnId"])
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	saved := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID)
	require.Equal(t, "sent", saved.Reminder.Status)
	history, err := massd.HistoryV7(t.Context(), resource.SessionRef{Namespace: b.Namespace, Name: b.Name}, store.HistoryQuery{})
	require.NoError(t, err)
	for _, historical := range history.Events {
		require.NotEqual(t, unsupportedEventID, historical.EventID)
	}
	require.Equal(t, afterReply, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+work.Ticket.ID))
	require.Equal(t, "active", corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+issueBinding.OwnerID).Status)
	t.Log("Ticket observation continued after the unsupported item. Current Session idle scheduled one reminder.")
}

func TestSharedTurnIdleReminderAfterLateReceipt(t *testing.T) {
	for _, answered := range []bool{false, true} {
		t.Run(fmt.Sprintf("answered=%t", answered), func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			endpoint, massd := startEventTestMassd(t, peer)
			fixture, _ := corefixture.EventFixture(t, endpoint)
			process := fixture.Start()
			issue, owner := startReminderIssue(t, fixture, process, peer)
			work, binding, call := startReminderWorker(t, fixture, process, peer, issue)
			sub := watchNative(t, massd, binding)
			start := func(id string) {
				call.active()
				call.notify("turn/started", map[string]any{"threadId": call.session, "turn": map[string]any{"id": id, "status": "inProgress", "items": []any{}}})
				nextNativeMethod(t, sub, "turn/started", agent.EventSessionStateUpdate)
			}
			start("X")
			call.idle()
			nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
			start("Y")
			call.completeTurn("X")
			state := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
			require.Equal(t, events.Running, state.Payload().(events.StateUpdate).State)
			call.answer <- nativeSubmitAnswer{workID: "X"}
			corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "sent")
			peer.quiet(t, 300*time.Millisecond)
			require.Empty(t, corefixture.WorkEvents(t, process, replyReminder))
			if answered {
				submitObservationReply(t, fixture, process, binding, "shared")
				deliverReminderTestReply(t, process, peer, owner)
			}
			call.end("Y")
			if !answered {
				record := waitReminder(t, process, &binding)
				reminder := checkReminderCall(t, peer, binding, record)
				reminder.answer <- nativeSubmitAnswer{workID: "reminder", complete: true}
				corefixture.WaitWorkEvent(t, process, record.ReminderEventID, "sent")
				require.Len(t, corefixture.WorkEvents(t, process, replyReminder), 1)
			}
			peer.quiet(t, 500*time.Millisecond)
			if answered {
				require.Empty(t, corefixture.WorkEvents(t, process, replyReminder))
			}
		})
	}
}

func TestReminderAfterNewDispatchAndRestart(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	fixture, _ := corefixture.EventFixture(t, endpoint)
	process := fixture.Start()
	issue, _ := startReminderIssue(t, fixture, process, peer)
	work, binding, first := startReminderWorker(t, fixture, process, peer, issue)
	first.answer <- nativeSubmitAnswer{workID: "first", complete: true}
	previous := waitReminder(t, process, &binding)
	reminder := checkReminderCall(t, peer, binding, previous)
	reminder.answer <- nativeSubmitAnswer{workID: "reminding", complete: true}
	corefixture.WaitWorkEvent(t, process, previous.ReminderEventID, "sent")
	update := updateReminderWork(t, issue, work)
	next := peer.next(t, "turn/start")
	decodeInternalBatch(t, next, update.NotificationEventID)
	next.answer <- nativeSubmitAnswer{workID: "next"}
	corefixture.WaitWorkEvent(t, process, update.NotificationEventID, "sent")
	require.Empty(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+binding.ID).ReminderEventID)
	sub := watchNative(t, massd, binding)
	process.Stop(t, true)
	next.end("next")
	idle := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, idle.Payload().(events.StateUpdate).State)
	process = fixture.Start()
	current := waitReminder(t, process, &binding)
	require.NotEqual(t, previous.ReminderEventID, current.ReminderEventID)
	call := checkReminderCall(t, peer, binding, current)
	call.answer <- nativeSubmitAnswer{workID: "second-reminder", complete: true}
	corefixture.WaitWorkEvent(t, process, current.ReminderEventID, "sent")
	require.Len(t, corefixture.WorkEvents(t, process, replyReminder), 2)
	peer.quiet(t, 300*time.Millisecond)
}

func TestReplyReminderNativeBurstBeforeReceipt(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	const workID = "burst-turn"
	for i := range 33 {
		delta := fmt.Sprintf("step-%02d", i)
		first.notify("item/plan/delta", map[string]any{
			"threadId": first.session,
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
	require.False(t, before.ReminderScheduled)
	first.answer <- nativeSubmitAnswer{workID: workID, endBeforeReply: true}
	ev := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, ev.Payload().(events.StateUpdate).State)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	observed := waitReminder(t, p, &b)
	reminder := checkReminderCall(t, peer, b, observed)
	reminder.answer <- nativeSubmitAnswer{workID: "reminder-turn", complete: true}
	corefixture.WaitWorkEvent(t, p, observed.ReminderEventID, "sent")
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
}

func TestReplyReminderTicketIdleWhenSubscriptionSetupFails(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	var dropSubscription atomic.Bool
	var droppedResponse atomic.Bool
	proxy := corefixture.ProxyRPC(t, endpoint, func(method string, _ func()) bool {
		return method == "session/subscribe" && dropSubscription.CompareAndSwap(false, true)
	}, func() { droppedResponse.Store(true) })
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	require.Eventually(t, droppedResponse.Load, 2*time.Second, 10*time.Millisecond)
	first.accept()
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
	active := nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Running, active.Payload().(events.StateUpdate).State)
	first.idle()
	idle := nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	require.Equal(t, events.Idle, idle.Payload().(events.StateUpdate).State)
	observed := waitReminder(t, p, &b)
	reminder := checkReminderCall(t, peer, b, observed)
	reminder.answer <- nativeSubmitAnswer{workID: "reminder", complete: true}
	corefixture.WaitWorkEvent(t, p, observed.ReminderEventID, "sent")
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
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	require.NoError(t, os.Remove(release))
	first.answer <- nativeSubmitAnswer{workID: "early-finish", endBeforeReply: true}
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	ended := waitReminder(t, p, work.SessionBinding)
	require.True(t, ended.ReminderScheduled)
	require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending").SentAt)
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, true)

	settleGate := t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+settleGate)
	firstReminder := checkReminderCall(t, peer, b, ended)
	firstReminder.answer <- nativeSubmitAnswer{workID: "first-reminder", complete: true}
	waitWorkGate(t, settleGate, "internal_event_before_settlement")
	require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "dispatching").SentAt)
	p.Stop(t, true)

	p = f.Start()
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "dispatching")
	peer.quiet(t, 350*time.Millisecond)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
}

func TestReplyReminderObservationGaps(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	sockets := make(chan func(), 8)
	proxy := corefixture.ProxyRPC(t, endpoint, func(method string, disconnect func()) bool {
		if method == "session/subscribe" {
			sockets <- disconnect
		}
		return false
	}, func() {})
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	first.answer <- nativeSubmitAnswer{workID: "work-before-disconnect"}
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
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
	ended := waitReminder(t, p, work.SessionBinding)
	reminder := checkReminderCall(t, peer, b, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "recovered-reminder"}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	p.Stop(t, true)
	reminder.end("recovered-reminder")
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	p = f.Start()
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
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
			corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")
			req := ticketpkg.ReplyIssueRequest{OperationID: "reply", Content: corefixture.MarkdownReply("Done")}
			token := corefixture.RoleToken(t, f, b)
			if scenario == "reply-first" || scenario == "reopen-with-work" {
				reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, token, "reply_issue", req)
				first.end("work-with-reply-race")
				nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
				deliverReminderTestReply(t, p, peer, issueBinding)
				ended := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID)
				require.False(t, ended.ReminderScheduled)
				require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
				done := mcpWork[ticketpkg.WorkReceipt](t, issue, "complete_ticket", acceptance("accept", work.Ticket, reply.EventID))
				require.Equal(t, "completed", done.Ticket.Status)
				stop := corefixture.WaitObservedStop(t, p, "session-bindings", b.ID)
				require.Equal(t, "noActiveWork", stop.Receipt.Result)

				require.Empty(t, stop.ObservationGap)
				code, body := corefixture.Request(t, http.MethodGet, p.Endpoint, "/status", "", nil)
				require.Equal(t, http.StatusOK, code)
				var status struct{ Core coreserver.CoreStatus }
				require.NoError(t, json.Unmarshal(body, &status))
				require.Zero(t, status.Core.UnknownStops)
				require.Nil(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID).Close)
				oldAuth, ok := peer.nativeAuth.Load(peer.nativeID(t, b.SessionID))
				require.True(t, ok && oldAuth == "Bearer "+token)
				request := corefixture.StartRequest("again", done.Ticket)
				tool := "reopen_ticket"
				if scenario == "reply-first" {
					pending := mcpWork[ticketpkg.WorkReceipt](t, issue, tool, reopenRequest("pure", done.Ticket))
					require.Equal(t, "pending", pending.Ticket.Status)
					require.Equal(t, b.ID, pending.Ticket.CurrentSessionBindingID)
					request = corefixture.StartRequest("again", pending.Ticket)
					tool = "send_to_ticket"
				}
				next := mcpWork[ticketpkg.WorkReceipt](t, issue, tool, request)
				requireBlockedCodexHandoff(t, p, b, next)
				if scenario == "reopen-with-work" {
					p.Stop(t, true)
					p = f.Start()
					issue = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", issueBinding.OwnerID, "ready"))
					requireBlockedCodexHandoff(t, p, b, next)
				}
				require.Equal(t, next, mcpWork[ticketpkg.WorkReceipt](t, issue, tool, request))
				request.Content = corefixture.WorkContent("Different request")
				mcpWorkError(t, issue, tool, "conflict", request)
				require.Equal(t, corefixture.CapabilityPath(f, b), corefixture.CapabilityPath(f, *next.SessionBinding))
				require.Equal(t, token, corefixture.RoleToken(t, f, b))
				statusCode, data := corefixture.RequestMCPTool(t, p.Endpoint, "get_ticket", token, struct{}{})
				errorCode(t, statusCode, data, http.StatusConflict, "stale_binding")
				require.Len(t, ticketBindings(t, p), 1)
				peer.quiet(t, 300*time.Millisecond)
				return
			}
			require.NoError(t, os.Remove(release))
			require.NoError(t, os.Remove(filepath.Join(gate, stage)))
			first.end("work-with-reply-race")
			ended := waitReminder(t, p, work.SessionBinding)
			require.True(t, ended.ReminderScheduled)
			waitWorkGate(t, gate, stage)
			corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending")
			if scenario == "reminder-first" {
				reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, token, "reply_issue", req)
				require.NotEmpty(t, reply.EventID)
			} else {
				canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-reminder", work.Ticket))
				require.Equal(t, "canceled", canceled.Ticket.Status)
				require.Equal(t, "dormant", canceled.SessionBinding.State)
			}
			corefixture.WriteFile(t, release, "")
			require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "superseded").SentAt)
			if scenario == "reminder-first" {
				deliverReminderTestReply(t, p, peer, issueBinding)
			}
			peer.quiet(t, 300*time.Millisecond)
			require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
			require.Empty(t, corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID).ReminderEventID)
		})
	}
}

func deliverReminderTestReply(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, issue sessionpkg.SessionBinding) {
	t.Helper()
	reply := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, issue.SessionID), reply.session)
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
	supplement := func(id string, ticket ticketpkg.Ticket, state string) ticketpkg.Ticket {
		t.Helper()
		receipt := mcpWork[ticketpkg.WorkReceipt](t, issue, "supplement_ticket", corefixture.TicketLifecycle(id, ticket))
		call := peer.next(t, "thread/inject_items")
		decodeInternalBatch(t, call, receipt.NotificationEventID)
		call.accept()
		corefixture.WaitWorkEvent(t, p, receipt.NotificationEventID, "sent")
		return receipt.Ticket
	}
	updated := supplement("before", update.Ticket, "waiting")
	require.NoError(t, os.Remove(release))
	req := ticketpkg.ReplyIssueRequest{OperationID: "answer", Content: corefixture.MarkdownReply("A and B checked")}
	reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "pending")
	p.Stop(t, true)
	second.end("B")
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	deliverReminderTestReply(t, p, peer, owner)
	issue = startRoleMCP(t, f, owner)
	require.Equal(t, reply, corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req))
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
	ended := waitReminder(t, p, &b)
	reminder := checkReminderCall(t, peer, b, ended)
	reminder.answer <- nativeSubmitAnswer{workID: "reminding"}
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "sent")
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	reminder.end("reminding")
	reminder.idle()
	reminder.idle()
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, true)
	p = f.Start()
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("Late results")})
	deliverReminderTestReply(t, p, peer, owner)
	corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
}

func commitTicketInputBeforeSettlement(t *testing.T, mass *client.Client, b sessionpkg.SessionBinding, gate string, call nativeSubmitCall, id string) {
	t.Helper()
	recordRunningTicketInput(t, mass, b, gate, call, id)
	call.end(id)
}

func recordRunningTicketInput(t *testing.T, mass *client.Client, b sessionpkg.SessionBinding, gate string, call nativeSubmitCall, id string) {
	t.Helper()
	const stage = "internal_event_before_settlement"
	call.answer <- nativeSubmitAnswer{workID: id}
	waitWorkGate(t, gate, stage)
	observeNativeUser(t, mass, b.SessionID, call, id, id)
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
			req := ticketpkg.ReplyIssueRequest{OperationID: "early-reply", Content: corefixture.MarkdownReply("Work complete")}
			reply := corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req)
			require.NotEmpty(t, reply.EventID)
			if scenario == "restart" {
				p.Stop(t, true)
				p = f.Start()
			} else {
				corefixture.WriteFile(t, release, "")
			}
			corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
			require.Equal(t, reply, corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", req))
			deliverReminderTestReply(t, p, peer, owner)
			corefixture.WaitWorkEvent(t, p, reply.EventID, "sent")
			peer.quiet(t, 350*time.Millisecond)
			require.Len(t, corefixture.WorkEvents(t, p, "ticket_reply"), 1)
			require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
		})
	}
}

func submitObservationReply(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, b sessionpkg.SessionBinding, id string) ticketpkg.ReplyReceipt {
	t.Helper()
	return corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue",
		ticketpkg.ReplyIssueRequest{OperationID: id, Content: corefixture.MarkdownReply(id)})
}

func startAnsweredTicket(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient, owner sessionpkg.SessionBinding) (ticketpkg.WorkReceipt, sessionpkg.SessionBinding, ticketpkg.ReplyReceipt) {
	t.Helper()
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	first.answer <- nativeSubmitAnswer{workID: "A"}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	initial := submitObservationReply(t, f, p, b, "first")
	deliverReminderTestReply(t, p, peer, owner)
	first.end("A")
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
			require.Equal(t, peer.nativeID(t, b.SessionID), second.session)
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
			if scenario == "running" || scenario == "rpc_in_flight" {
				second.end("B")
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

func TestObservationReplyAfterCrashBeforePromptRetry(t *testing.T) {
	for _, scenario := range []string{"ended", "running", "earlier_attempt"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			endpoint, mass := startEventTestMassd(t, peer)
			var recovering atomic.Bool
			var reads atomic.Int32
			history := newReconciliationGate(t, 1)
			defer history.open()
			pauseAt := int32(1)
			if scenario == "earlier_attempt" {
				pauseAt = 2
			}
			proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
				if method == "session/prompt" && recovering.Load() {
					count := reads.Add(1)
					if count < pauseAt {
						return "outcome_unknown", "fixture_prompt_acceptance_unconfirmed", true
					}
					if count == pauseAt {
						history.enter(method)
					}
				}
				return "", "", false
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
				second.answer <- nativeSubmitAnswer{workID: "turn-" + second.session}
				waitWorkGate(t, gate, stage)
			}
			db := issueRecoveryDB(t, f)
			p.Stop(t, true)
			recovering.Store(true)
			p = f.Start()
			require.Equal(t, "session/prompt", history.next(t))
			if scenario == "earlier_attempt" {
				peer.quiet(t, 250*time.Millisecond)
			}
			require.Equal(t, initial, submitObservationReply(t, f, p, b, "first"))
			answer := submitObservationReply(t, f, p, b, "second")
			require.NotEmpty(t, answer.EventID)
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "dispatching")
			if scenario == "earlier_attempt" {
				commitNativeHistory(t, mass, b.SessionID, second)
			}
			history.open()
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
			requirePromptRetrySettlement(t, db, update.NotificationEventID, b)
			deliverReminderTestReply(t, p, peer, owner)
			corefixture.WaitWorkEvent(t, p, answer.EventID, "sent")
			require.Equal(t, answer, submitObservationReply(t, f, p, b, "second"))
			if scenario == "running" {
				second.end("B")
			}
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
	type promptExchange struct {
		params json.RawMessage
		reply  json.RawMessage
	}
	var ticket atomic.Pointer[rpcwire.SessionRefV7]
	exchanges := make(chan promptExchange, 16)
	proxy := corefixture.ProxyRPCWithResponses(t, endpoint, func(string, json.RawMessage, func()) bool { return false }, func() {},
		func(method string, params, response json.RawMessage) {
			ref := ticket.Load()
			if method != "session/prompt" || ref == nil {
				return
			}
			var target struct {
				SessionRef rpcwire.SessionRefV7 `json:"sessionRef"`
			}
			if json.Unmarshal(params, &target) == nil && target.SessionRef == *ref {
				select {
				case exchanges <- promptExchange{params, response}:
				case <-t.Context().Done():
				}
			}
		})
	f, _ := corefixture.EventFixture(t, proxy)
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	defer corefixture.WriteFile(t, release, "")
	corefixture.WriteFile(t, release, "")
	const stage = "internal_event_before_settlement"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	ticket.Store(&rpcwire.SessionRefV7{Namespace: b.Namespace, Name: b.Name})
	nextPrompt := func(call nativeSubmitCall) rpcwire.PromptReceipt {
		t.Helper()
		var exchange promptExchange
		select {
		case exchange = <-exchanges:
		case <-time.After(5 * time.Second):
			t.Fatal("missing ticket Prompt response")
		}
		var request struct {
			SessionRef   rpcwire.SessionRefV7       `json:"sessionRef"`
			Precondition rpcwire.PromptPrecondition `json:"precondition"`
			PromptID     string                     `json:"promptId"`
			Purpose      string                     `json:"purpose"`
			Content      []events.ContentBlock      `json:"content"`
		}
		require.NoError(t, json.Unmarshal(exchange.params, &request))
		require.Equal(t, *ticket.Load(), request.SessionRef)
		require.Equal(t, rpcwire.PromptPrecondition{
			Namespace: b.Namespace, Name: b.Name,
			Agent: rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: b.RuntimeRef}, SessionID: call.session},
		}, request.Precondition)
		require.Equal(t, string(agent.UserInputPurposeInternal), request.Purpose)
		require.Equal(t, []events.ContentBlock{events.Text(call.text)}, request.Content)
		var response struct {
			Result rpcwire.PromptReceipt `json:"result"`
			Error  json.RawMessage       `json:"error"`
		}
		require.NoError(t, json.Unmarshal(exchange.reply, &response))
		require.Empty(t, response.Error)
		require.NotEmpty(t, request.PromptID)
		require.Equal(t, request.PromptID, response.Result.PromptID)
		require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}, response.Result.Evidence)
		t.Logf("MASS Prompt %s on %s/%s native=%s evidence=%+v", response.Result.PromptID, b.Namespace, b.Name, call.session, response.Result.Evidence)
		return response.Result
	}
	require.NoError(t, os.Remove(release))
	require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	acceptThenCrash := func(call nativeSubmitCall, id string) {
		t.Helper()
		commitTicketInputBeforeSettlement(t, mass, b, gate, call, id)
		p.Stop(t, true)
		require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	}
	acceptThenCrash(first, "accepted-work")
	workReceipt := nextPrompt(first)
	db := issueRecoveryDB(t, f)
	attempts := func(eventID string) string {
		t.Helper()
		var saved string
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT attempts FROM internal_events WHERE event_id=?", eventID).Scan(&saved))
		return saved
	}
	require.Contains(t, attempts(work.NotificationEventID), workReceipt.PromptID)
	corefixture.WriteFile(t, release, "")
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent").SentAt)
	require.Equal(t, workReceipt, nextPrompt(first))
	require.Equal(t, workReceipt.PromptID, requirePromptRetrySettlement(t, db, work.NotificationEventID, b))
	ended := waitReminder(t, p, &b)
	reminder := checkReminderCall(t, peer, b, ended)
	require.NoError(t, os.Remove(release))
	require.NoError(t, os.Remove(filepath.Join(gate, stage)))
	acceptThenCrash(reminder, "accepted-reminder")
	reminderReceipt := nextPrompt(reminder)
	require.NotEqual(t, workReceipt.PromptID, reminderReceipt.PromptID)
	reminderAttempts := attempts(ended.ReminderEventID)
	var pending []struct {
		PromptID string          `json:"promptId"`
		Outcome  json.RawMessage `json:"outcome"`
	}
	require.NoError(t, json.Unmarshal([]byte(reminderAttempts), &pending))
	require.Len(t, pending, 1)
	require.Equal(t, reminderReceipt.PromptID, pending[0].PromptID)
	require.Empty(t, pending[0].Outcome)

	p = f.Start()
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID)
		return current.LastError == "dispatch_effect_unconfirmed"
	}, 5*time.Second, 25*time.Millisecond)
	peer.quiet(t, 300*time.Millisecond)
	require.Empty(t, exchanges, "recovery must not submit another reminder Prompt")
	unknown := corefixture.ReadRecord[corefixture.WorkEventRecord](t, p, "internal-events/"+ended.ReminderEventID)
	require.Equal(t, "dispatching", unknown.Status)
	require.Empty(t, unknown.SentAt)
	require.Equal(t, reminderAttempts, attempts(ended.ReminderEventID))
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent").SentAt)
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_reply_missing"))
	t.Logf("Core settled work %s after the confirmed retry; reminder %s remains unconfirmed without a durable Core receipt", work.NotificationEventID, ended.ReminderEventID)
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
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	first.end("busy")
	ended := waitReminder(t, p, &b)
	waitWorkGate(t, gate, "ticket_before_rpc")
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending")
	p.Stop(t, true)
	gate = t.TempDir()
	p = f.Start("SUPERAGENT_TEST_GATE_STAGE=ticket_before_rpc", "SUPERAGENT_TEST_GATE_DIR="+gate)
	waitWorkGate(t, gate, "ticket_before_rpc")
	corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready")
	issue = startRoleMCP(t, f, owner)
	blocked := mcpWork[ticketpkg.WorkReceipt](t, issue, "block_ticket", corefixture.TicketLifecycle("blocked", work.Ticket))
	require.Equal(t, "blocked", blocked.Ticket.Status)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "")
	corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "superseded")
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
			var missing atomic.Pointer[sessionpkg.SessionBinding]
			var reads atomic.Int32
			proxy := corefixture.MissingSessionRPC(t, endpoint, func(id string) bool {
				if target := missing.Load(); target != nil && id == target.Namespace+"/"+target.Name {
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
					if method != "session/prompt" || !reject.Swap(false) {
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
				corefixture.RoleWork[ticketpkg.ReplyReceipt](t, p, corefixture.RoleToken(t, f, b), "reply_issue", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("A complete")})
				deliverReminderTestReply(t, p, peer, owner)
			} else {
				work = mcpWork[ticketpkg.WorkReceipt](t, issue, "block_ticket", corefixture.TicketLifecycle("block", work.Ticket))
			}
			first.end("A")
			if scenario == "reply_during_failed_attempt" {
				reject.Store(true)
			} else {
				missing.Store(&b)
			}
			update := updateReminderWork(t, issue, work)
			if scenario == "reply_during_failed_attempt" {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("update did not reach MASS")
				}
				reply := submitObservationReply(t, f, p, b, "second")
				require.NotEmpty(t, reply.EventID)
				deliverReminderTestReply(t, p, peer, owner)
				corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "dispatching")
				missing.Store(&b)
				release <- struct{}{}
			}
			var pending sessionpkg.SessionBinding
			require.Eventually(t, func() bool {
				pending = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID)
				return pending.State == "pending" && pending.LastError == "session_missing"
			}, 6*time.Second, 25*time.Millisecond)
			require.Nil(t, pending.Close)
			const kind = "ticket_execution_unconfirmed"
			notices := corefixture.WorkEvents(t, p, kind)
			require.Len(t, notices, 1, "pending work %s needs its own notice", update.NotificationEventID)
			require.Len(t, notices[0].Refs, 2)
			require.JSONEq(t, fmt.Sprintf(`{"kind":"internal_event","id":%q}`, update.NotificationEventID), string(notices[0].Refs[1]))
			notice := peer.next(t, "turn/start")
			require.Equal(t, peer.nativeID(t, owner.SessionID), notice.session)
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
			require.Equal(t, peer.nativeID(t, b.SessionID), next.session)
			decodeInternalBatch(t, next, update.NotificationEventID)
			next.answer <- nativeSubmitAnswer{workID: "B"}
			corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
			restored := corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
			require.Equal(t, b.Namespace+"/"+b.Name, restored.Namespace+"/"+restored.Name)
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
	done := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", work.Ticket))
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
	next := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+work.Ticket.ID)
	require.Len(t, ticketBindings(t, p), 1)
	pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+next.CurrentSessionBindingID)
	require.Equal(t, "pending", pending.State)
	require.True(t, pending.HandoffPending)
	peer.quiet(t, 150*time.Millisecond)
	close(gate.release)
	corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
	requireBlockedCodexHandoff(t, p, old, ticketpkg.WorkReceipt{SessionBinding: func() *sessionpkg.SessionBinding { b := corefixture.TicketBinding(pending); return &b }(), NotificationEventID: pending.StartEventID})
	peer.quiet(t, 250*time.Millisecond)
}

func TestReplyReminderRestartsAfterSubscriptionGap(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	var allow atomic.Bool
	var dropped atomic.Int32
	recovered := make(chan time.Time, 1)
	proxy := corefixture.ProxyRPC(t, endpoint, func(method string, _ func()) bool {
		if method != "session/subscribe" {
			return false
		}
		if !allow.Load() {
			return true
		}
		select {
		case recovered <- time.Now():
		default:
		}
		return false
	}, func() { dropped.Add(1) })
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	work, b, first := startReminderWorker(t, f, p, peer, issue)
	sub := watchNative(t, massd, b)
	first.answer <- nativeSubmitAnswer{workID: "gap", endBeforeReply: true}
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	require.Positive(t, dropped.Load())
	first.active()
	nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)
	first.idle()
	nextNativeMethod(t, sub, "thread/status/changed", agent.EventSessionStateUpdate)

	// Keep the gap open through another recovery scan while the Session is idle.
	peer.quiet(t, 100*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	before := dropped.Load()
	require.Eventually(t, func() bool { return dropped.Load() > before }, 4*time.Second, 10*time.Millisecond)
	peer.quiet(t, 100*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, replyReminder))
	allow.Store(true)
	select {
	case since := <-recovered:
		peer.quiet(t, time.Until(since.Add(20*time.Millisecond)))
	case <-time.After(4 * time.Second):
		t.Fatal("Core did not resume observation")
	}
	observed := waitReminder(t, p, &b)
	reminder := checkReminderCall(t, peer, b, observed)
	reminder.answer <- nativeSubmitAnswer{workID: "reminder", complete: true}
	corefixture.WaitWorkEvent(t, p, observed.ReminderEventID, "sent")
	require.Len(t, corefixture.WorkEvents(t, p, replyReminder), 1)
}
