package core_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func drainInterrupts(ch <-chan string) []string {
	var seen []string
	for {
		select {
		case target := <-ch:
			seen = append(seen, target)
		default:
			return seen
		}
	}
}

func assertNoInterrupt(t *testing.T, ch <-chan string, wait time.Duration) {
	t.Helper()
	select {
	case target := <-ch:
		t.Fatalf("unexpected native turn/interrupt for %s", target)
	case <-time.After(wait):
	}
}

func startTicketWorker(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient, op, workID string) (core.WorkReceipt, core.SessionBinding, nativeSubmitCall) {
	t.Helper()
	req := corefixture.TicketInput(f.Dir, op)
	req.Content = corefixture.WorkContent("Run the checks for " + op + ".")
	work := mcpWork[core.WorkReceipt](t, issue, "create_ticket", req)
	b := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	call := peer.next(t, "turn/start")
	require.Equal(t, b.SessionID, call.session)
	decodeInternalBatch(t, call, work.SessionBinding.StartEventID)
	call.answer <- nativeSubmitAnswer{workID: workID}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	return work, b, call
}

func TestSessionChatDelayedCancelBoundary(t *testing.T) {
	for _, mode := range []string{"onlyHTTP", "onlyDisconnect", "onlyRestart", "both"} {
		t.Run(mode, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			endpoint, mass := startEventTestMassd(t, peer)
			var armed atomic.Bool
			var forwarded atomic.Int32
			hit, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			proxy := corefixture.ProxyRPC(t, endpoint, func(method string, drop func()) bool {
				if method == "session/cancel" && armed.CompareAndSwap(true, false) {
					if mode == "onlyDisconnect" || mode == "both" {
						drop()
					}
					close(hit)
					<-release
					forwarded.Add(1)
				}
				return false
			}, func() {})

			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			issue, owner := startReminderIssue(t, f, p, peer)
			work, old, _ := startTicketWorker(t, f, p, peer, issue, "primary", "old-turn")
			_, sibling, _ := startTicketWorker(t, f, p, peer, issue, "sibling", "sibling-turn")
			require.NotEqual(t, old.SessionID, sibling.SessionID)
			require.NotEqual(t, old.SessionUID, sibling.SessionUID)

			var before, after resource.Session
			ref := resource.SessionRef{SessionID: old.SessionID}
			require.NoError(t, mass.GetSession(t.Context(), ref, &before))

			path := "/apis/core/v1/session-bindings/" + old.ID + "/chat"
			armed.Store(true)
			done := make(chan int, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint+path, strings.NewReader(`{"action":"cancel"}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					done <- 0
					return
				}
				defer resp.Body.Close()
				done <- resp.StatusCode
			}()
			select {
			case <-hit:
			case status := <-done:
				t.Fatalf("cancel not intercepted; HTTP %d", status)
			case <-time.After(6 * time.Second):
				t.Fatal("cancel not intercepted")
			}

			switch mode {
			case "onlyHTTP":
				cancel()
			case "onlyRestart":
				p.Stop(t, true)
			}
			oldHTTPStatus := <-done
			if mode == "onlyDisconnect" || mode == "both" {
				require.Equal(t, http.StatusServiceUnavailable, oldHTTPStatus)
			}
			if mode == "both" {
				p.Stop(t, true)
			}
			if mode == "both" || mode == "onlyRestart" {
				p = f.Start()
				issue = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready"))
			}

			canceled := mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", work.Ticket))
			corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
			for _, target := range drainInterrupts(peer.interrupts) {
				require.Equal(t, old.SessionID+"/old-turn", target)
			}

			reopened := mcpWork[core.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("again", canceled.Ticket))
			if mode == "onlyHTTP" {
				// Normal handoff mutex must hold while Core's in-flight cancel RPC stays open.
				time.Sleep(400 * time.Millisecond)
				pending := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+reopened.SessionBinding.ID)
				require.Equal(t, "pending", pending.State)
				unblock()
			}

			fresh := corefixture.WaitBinding(t, p, "ticket", reopened.SessionBinding.ID, "ready")
			require.Equal(t, old.OwnerID, fresh.OwnerID)
			require.Equal(t, old.SessionUID, fresh.SessionUID)
			require.Equal(t, old.SessionID, fresh.SessionID)
			require.NotEqual(t, old.ID, fresh.ID)
			require.Equal(t, old.Generation+1, fresh.Generation)

			// Revoked binding cannot issue new chat commands even when the new binding reuses the Session.
			for _, command := range []map[string]any{
				{"action": "cancel"},
				{"action": "prompt", "text": "revoked prompt"},
				{"action": "answer", "interaction": "revoked-interaction", "answer": true},
			} {
				status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, path, "", command)
				errorCode(t, status, data, http.StatusNotFound, "not_found")
			}

			second := peer.next(t, "turn/start")
			require.Equal(t, old.SessionID, second.session)
			decodeInternalBatch(t, second, fresh.StartEventID)
			second.answer <- nativeSubmitAnswer{workID: "fresh-turn"}
			corefixture.WaitWorkEvent(t, p, fresh.StartEventID, "sent")
			require.NoError(t, mass.GetSession(t.Context(), ref, &after))
			t.Logf("mode=%s same Session=%s UID=%s binding gen %d->%d MASS gen %d->%d",
				mode, old.SessionID, old.SessionUID, old.Generation, fresh.Generation, before.Metadata.Generation, after.Metadata.Generation)

			assertNoInterrupt(t, peer.interrupts, 250*time.Millisecond)
			if mode == "onlyHTTP" {
				require.EqualValues(t, 1, forwarded.Load())
				return
			}

			unblock()
			select {
			case target := <-peer.interrupts:
				require.Equal(t, fresh.SessionID+"/fresh-turn", target)
			case <-time.After(4 * time.Second):
				t.Fatal("delayed in-flight cancel did not reach the reopened work before SDK target selection")
			}
			// Best-effort delayed cancel fires once, never touches another Ticket/Session,
			// and never triggers an implicit resend of accepted work. After fresh-turn
			// stops idle without reply_issue, Core sends only reply_reminder.
			require.EqualValues(t, 1, forwarded.Load())
			assertNoInterrupt(t, peer.interrupts, 300*time.Millisecond)
			reminder := peer.next(t, "turn/start")
			require.Equal(t, fresh.SessionID, reminder.session)
			reminderEvents := decodeInternalBatch(t, reminder)
			require.Len(t, reminderEvents, 1)
			require.Equal(t, replyReminder, reminderEvents[0].Kind)
			require.NotEqual(t, fresh.StartEventID, reminderEvents[0].ID)
			reminder.answer <- nativeSubmitAnswer{workID: "reminder-turn", complete: true}
			corefixture.WaitWorkEvent(t, p, reminderEvents[0].ID, "sent")
			missing := peer.next(t, "turn/start")
			require.Equal(t, owner.SessionID, missing.session)
			missingEvents := decodeInternalBatch(t, missing)
			require.Len(t, missingEvents, 1)
			require.Equal(t, "ticket_reply_missing", missingEvents[0].Kind)
			missing.answer <- nativeSubmitAnswer{workID: "missing-turn", complete: true}
			peer.quiet(t, 200*time.Millisecond)
			require.Equal(t, "sent", corefixture.WaitWorkEvent(t, p, fresh.StartEventID, "sent").Status)

			// Ticket keeps its active business state and continues with a follow-up instruction.
			ticket := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID)
			require.Equal(t, "active", ticket.Status)
			require.Equal(t, fresh.ID, ticket.CurrentSessionBindingID)
			followUp := mcpWork[core.WorkReceipt](t, issue, "send_to_ticket", core.TicketRequest{
				OperationID: "continue-after-delayed-cancel", TicketID: ticket.ID, ExpectedRevision: ticket.Revision,
				Content: corefixture.WorkContent("Continue after delayed cancel."),
			})
			third := peer.next(t, "turn/start")
			require.Equal(t, fresh.SessionID, third.session)
			decodeInternalBatch(t, third, followUp.NotificationEventID)
			third.answer <- nativeSubmitAnswer{workID: "continued-turn", complete: true}
			corefixture.WaitWorkEvent(t, p, followUp.NotificationEventID, "sent")
			assertNoInterrupt(t, peer.interrupts, 200*time.Millisecond)

			// Sibling Ticket remains active and untouched on its own Session.
			var siblingSession resource.Session
			require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: sibling.SessionID}, &siblingSession))
			require.Equal(t, sibling.SessionUID, siblingSession.Metadata.UID)
		})
	}
}

func TestSessionChatCancelAfterTargetSelectionRecovery(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	endpoint, mass := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	p := f.Start()
	issue, _ := startReminderIssue(t, f, p, peer)
	work, old, _ := startTicketWorker(t, f, p, peer, issue, "selected-target", "old-turn")

	// Drop the native Codex connection right after SDK selects old-turn and writes turn/interrupt.
	gate := &nativeOpenGate{entered: make(chan struct{}), drop: true}
	peer.interruptGate.Store(gate)
	path := "/apis/core/v1/session-bindings/" + old.ID + "/chat"
	done := make(chan int, 1)
	go func() {
		status, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, path, "", map[string]string{"action": "cancel"})
		done <- status
	}()
	select {
	case <-gate.entered:
		require.Equal(t, old.SessionID+"/old-turn", gate.observed)
	case status := <-done:
		t.Fatalf("cancel finished with HTTP %d before reaching native peer", status)
	case <-time.After(6 * time.Second):
		t.Fatal("native turn/interrupt did not reach peer")
	}
	require.Equal(t, http.StatusServiceUnavailable, <-done)

	// Wait for massd to settle the dropped native Codex connection offline.
	ref := resource.SessionRef{SessionID: old.SessionID}
	require.Eventually(t, func() bool {
		var current resource.Session
		return mass.GetSession(t.Context(), ref, &current) == nil && current.Status.State == "offline"
	}, 6*time.Second, 20*time.Millisecond)
	drainInterrupts(peer.interrupts)

	canceled := mcpWork[core.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-after-select", work.Ticket))
	require.Eventually(t, func() bool {
		b := corefixture.ReadRecord[core.SessionBinding](t, p, "session-bindings/"+old.ID)
		return b.Stop != nil && b.Stop.Status != "requested" && b.Stop.Status != "dispatching"
	}, 6*time.Second, 20*time.Millisecond)

	reopened := mcpWork[core.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("reopen-after-select", canceled.Ticket))
	fresh := corefixture.WaitBinding(t, p, "ticket", reopened.SessionBinding.ID, "ready")
	require.Equal(t, old.SessionID, fresh.SessionID)
	require.Equal(t, old.SessionUID, fresh.SessionUID)
	require.NotEqual(t, old.ID, fresh.ID)

	second := peer.next(t, "turn/start")
	require.Equal(t, fresh.SessionID, second.session)
	decodeInternalBatch(t, second, fresh.StartEventID)
	second.answer <- nativeSubmitAnswer{workID: "fresh-turn"}
	corefixture.WaitWorkEvent(t, p, fresh.StartEventID, "sent")

	// Recovery after target selection must never replay the old interrupt onto fresh-turn.
	assertNoInterrupt(t, peer.interrupts, 400*time.Millisecond)
	second.end("fresh-turn")
	second.idle()

	ticket := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID)
	require.Equal(t, "active", ticket.Status)
	require.Equal(t, fresh.ID, ticket.CurrentSessionBindingID)
}
