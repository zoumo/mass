package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

const reportReminder = "report_reminder"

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
	b, _ := nativeWorkIssue(t, f, p, peer, router, "missing-report")
	return startRoleMCP(t, f, b), b
}

func startReminderWorker(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient) (core.WorkReceipt, core.SessionBinding, nativeSubmitCall) {
	t.Helper()
	req := corefixture.TicketInput(f.Dir, "work")
	req.Start = true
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
	require.Equal(t, reportReminder, ev.Kind)
	require.JSONEq(t, `{"events":[{"event_id":"`+observed.ReminderEventID+`","kind":"report_reminder"}]}`, internalBatchJSON(t, call.text))
	require.Equal(t, []nativeSubmitBlock{{Type: "text", Text: call.text}}, call.blocks)
	require.Empty(t, ev.Body)
	require.Empty(t, ev.Refs)
	return call
}

func updateReminderWork(t *testing.T, issue *roleMCPClient, work core.WorkReceipt) core.WorkReceipt {
	t.Helper()
	return mcpWork[core.WorkReceipt](t, issue, "ticket_update_requirements", core.UpdateRequirementsRequest{
		OperationID: "update", TicketID: work.Ticket.ID, ExpectedRevision: work.Ticket.Revision,
		Goal: "Also verify the amended sample.", NotifyTicketSession: true,
	})
}

func TestReportReminderTicketIdle(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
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
	require.Empty(t, corefixture.WorkEvents(t, p, reportReminder))
	require.Equal(t, "awaiting_correlated_end", corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID).ReminderEligibility)
	peer.quiet(t, 300*time.Millisecond)

	update := updateReminderWork(t, issue, work)
	second := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, second.session)
	decodeInternalBatch(t, second, update.NotificationEventID)
	// The older turn can still produce a real, eligible-shaped terminal fact
	// while the new native submit is waiting for its response.
	first.end("work-one")
	ev := nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	require.Equal(t, "completed", ev.Payload().(events.StateUpdate).StopReason)
	require.Equal(t, "work-one", ev.Meta["codex"].(map[string]any)["turnId"])
	require.Empty(t, corefixture.WorkEvents(t, p, reportReminder))
	second.answer <- nativeSubmitAnswer{workID: "work-two"}
	corefixture.WaitWorkEvent(t, p, update.NotificationEventID, "sent")
	nextNativeMethod(t, sub, "turn/started", agent.EventSessionStateUpdate)
	proof := waitTicketObservation(t, p, work.SessionBinding, "observing").WorkObservation
	require.Equal(t, "work-two", proof.WorkID)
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
	require.Empty(t, corefixture.WorkEvents(t, p, reportReminder))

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
	peer.quiet(t, 300*time.Millisecond)
	require.Len(t, corefixture.WorkEvents(t, p, reportReminder), 1)
	saved := corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+work.SessionBinding.ID)
	require.Equal(t, ended.WorkObservation, saved.WorkObservation)
	require.Equal(t, "sent", saved.Reminder.Status)
	var history store.HistoryPage
	require.NoError(t, massd.History(t.Context(), resource.SessionRef{SessionID: b.SessionID}, store.HistoryQuery{}, &history))
	for _, historical := range history.Events {
		require.NotEqual(t, ended.WorkObservation.End.EventID, historical.EventID)
		require.NotEqual(t, unsupportedEventID, historical.EventID)
	}
	require.Equal(t, update.Ticket, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID))
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+issueBinding.OwnerID).Status)
	t.Log("Ticket observation continued after the unsupported item. Current Session idle scheduled one reminder.")
}

func TestReportReminderNativeBurstBeforeReceipt(t *testing.T) {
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
	require.NotNil(t, before.WorkObservation)
	require.Equal(t, "awaiting_receipt", before.WorkObservation.State)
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
	require.Len(t, corefixture.WorkEvents(t, p, reportReminder), 1)
}

func TestReportReminderAfterCrashAndDuplicate(t *testing.T) {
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
	peer.quiet(t, 350*time.Millisecond)
	require.Len(t, corefixture.WorkEvents(t, p, reportReminder), 1)
	t.Log("The CLI sent turn completion before its prompt response. SIGKILL after scheduling preserved the pending Event. SIGKILL after native reminder acceptance retained the same Event and wire batch on retry.")
}

func TestReportReminderObservationGaps(t *testing.T) {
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
	issue, _ := startReminderIssue(t, f, p, peer)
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
	disconnected := waitTicketObservation(t, p, work.SessionBinding, "unknown")
	require.Equal(t, "live_subscription_interrupted", disconnected.WorkObservation.ObservationGap)
	require.Equal(t, "work-before-disconnect", disconnected.WorkObservation.WorkID)
	require.False(t, disconnected.WorkObservation.Continuous)
	first.end("work-before-disconnect")
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	peer.quiet(t, 300*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, reportReminder))
	select {
	case <-sockets:
		t.Fatal("Core reattached the interrupted observation")
	default:
	}

	update := updateReminderWork(t, issue, work)
	second := peer.next(t, "turn/start")
	decodeInternalBatch(t, second, update.NotificationEventID)
	second.answer <- nativeSubmitAnswer{workID: "work-before-offline"}
	live := waitTicketObservation(t, p, work.SessionBinding, "observing")
	require.Equal(t, "work-before-offline", live.WorkObservation.WorkID)
	p.Stop(t, true)
	second.end(live.WorkObservation.WorkID)
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", b.ID, "ready")
	restarted := waitTicketObservation(t, p, work.SessionBinding, "unknown")
	require.Equal(t, "core_observation_interrupted", restarted.WorkObservation.ObservationGap)
	require.Equal(t, live.WorkObservation.WorkID, restarted.WorkObservation.WorkID)
	require.False(t, restarted.ReminderScheduled)
	peer.quiet(t, 350*time.Millisecond)
	require.Empty(t, corefixture.WorkEvents(t, p, reportReminder))
	t.Log("An interrupted public WebSocket and a Core-offline completion each retained unknown. A later explicit submit obtained a fresh subscription and its own work reference.")
}

func TestReportReminderReportAndCancellationFences(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"report-first", "reminder-first", "cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			endpoint, massd := startEventTestMassd(t, peer)
			f, _ := corefixture.EventFixture(t, endpoint)
			gate := t.TempDir()
			stage := "ticket_before_rpc"
			release := filepath.Join(gate, "release")
			if scenario == "report-first" {
				stage = "report_before_notification"
			} else {
				corefixture.WriteFile(t, release, "")
			}
			p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
			issue, issueBinding := startReminderIssue(t, f, p, peer)
			work, b, first := startReminderWorker(t, f, p, peer, issue)
			sub := watchNative(t, massd, b)
			first.answer <- nativeSubmitAnswer{workID: "work-with-report-race"}
			waitTicketObservation(t, p, work.SessionBinding, "observing")
			req := core.ReportRequest{OperationID: "report", Kind: "ready", Summary: "Work was completed before a reminder was needed.", GoalRevision: work.SessionBinding.StartGoalRevision}
			token := corefixture.RoleToken(t, f, b)
			if scenario == "report-first" {
				report := submitConcurrentReport(t, p, token, req, gate, release, first, sub)
				deliverReminderTestReport(t, p, peer, issueBinding)
				ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
				require.False(t, ended.ReminderScheduled)
				require.Equal(t, "report_received", ended.ReminderEligibility)
				require.Empty(t, corefixture.WorkEvents(t, p, reportReminder))
				done := mcpWork[core.WorkReceipt](t, issue, "ticket_complete", core.CompleteTicketRequest{
					TicketID: work.Ticket.ID, CompleteRequest: acceptance("accept", work.Ticket.Revision, report.ID),
				})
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
				return
			}
			require.NoError(t, os.Remove(release))
			require.NoError(t, os.Remove(filepath.Join(gate, stage)))
			first.end("work-with-report-race")
			ended := waitTicketObservation(t, p, work.SessionBinding, "ended")
			require.True(t, ended.ReminderScheduled)
			waitWorkGate(t, gate, stage)
			corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "pending")
			if scenario == "reminder-first" {
				report := corefixture.RoleWork[core.Report](t, p, token, "submit_report", req)
				require.Equal(t, b.ID, report.SessionBindingID)
				require.False(t, report.Historical)
				deliverReminderTestReport(t, p, peer, issueBinding)
			} else {
				canceled := mcpWork[core.WorkReceipt](t, issue, "ticket_cancel", corefixture.TicketLifecycle("cancel-reminder", work.Ticket))
				require.Equal(t, "canceled", canceled.Ticket.Status)
				require.Equal(t, "revoked", canceled.SessionBinding.State)
			}
			corefixture.WriteFile(t, release, "")
			require.Empty(t, corefixture.WaitWorkEvent(t, p, ended.ReminderEventID, "superseded").SentAt)
			peer.quiet(t, 300*time.Millisecond)
			require.Len(t, corefixture.WorkEvents(t, p, reportReminder), 1)
			require.Equal(t, ended.ReminderEventID, corefixture.ReadRecord[bindingObservation](t, p, "session-bindings/"+b.ID).ReminderEventID)
		})
	}
}

func submitConcurrentReport(t *testing.T, p *corefixture.Process, token string, req core.ReportRequest, gate, release string, first nativeSubmitCall, sub *client.Subscription) core.Report {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	response := make(chan error, 1)
	go func() {
		response <- corefixture.PostReport(ctx, p, token, req)
	}()
	waitWorkGate(t, gate, "report_before_notification")
	first.end("work-with-report-race")
	nextNativeMethod(t, sub, "turn/completed", agent.EventSessionStateUpdate)
	corefixture.WriteFile(t, release, "")
	require.NoError(t, <-response)
	return corefixture.RoleWork[core.Report](t, p, token, "submit_report", req)
}

func deliverReminderTestReport(t *testing.T, p *corefixture.Process, peer *nativeSubmitPeer, issue core.SessionBinding) {
	t.Helper()
	report := peer.next(t, "turn/start")
	require.Equal(t, issue.SessionID, report.session)
	ev := decodeInternalBatch(t, report)[0]
	require.Equal(t, "report_submitted", ev.Kind)
	report.answer <- nativeSubmitAnswer{workID: "review-ticket-report", complete: true}
	corefixture.WaitWorkEvent(t, p, ev.ID, "sent")
}
