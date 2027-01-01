package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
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

func startTicketWorker(t *testing.T, f *corefixture.Fixture, p *corefixture.Process, peer *nativeSubmitPeer, issue *roleMCPClient, op, workID string) (ticketpkg.WorkReceipt, sessionpkg.SessionBinding, nativeSubmitCall) {
	t.Helper()
	req := corefixture.TicketInput(f.Dir, op)
	req.Content = corefixture.WorkContent("Run the checks for " + op + ".")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", req)
	b := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, b.SessionID), call.session)
	decodeInternalBatch(t, call, work.SessionBinding.StartEventID)
	call.answer <- nativeSubmitAnswer{workID: workID}
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	return work, b, call
}

func TestSessionChatDelayedCancelBoundary(t *testing.T) {
	t.Parallel()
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
			require.NotEqual(t, old.Namespace+"/"+old.Name, sibling.Namespace+"/"+sibling.Name)

			var before, after rpcwire.SessionV7
			ref := resource.SessionRef{Namespace: old.Namespace, Name: old.Name}
			require.NoError(t, rpcfixture.SaveResult(&before)(mass.GetSessionV7(t.Context(), ref)))

			path := "/apis/core/v1/session-bindings/" + old.ID + "/chat"
			armed.Store(true)
			type cancelResponse struct {
				status int
				body   []byte
				err    error
			}
			done := make(chan cancelResponse, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			payload, err := json.Marshal(map[string]any{"action": "cancel", "target": chatFixtureTarget(old)})
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint+path, bytes.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					done <- cancelResponse{err: err}
					return
				}
				defer resp.Body.Close()
				result := cancelResponse{status: resp.StatusCode}
				if mode == "onlyDisconnect" {
					result.body, result.err = io.ReadAll(resp.Body)
				}
				done <- result
			}()

			if mode == "onlyDisconnect" {
				deadline := time.NewTimer(6 * time.Second)
				defer deadline.Stop()
				select {
				case <-hit:
				case <-deadline.C:
					t.Fatal("cancel not intercepted")
				}
				select {
				case result := <-done:
					require.NoError(t, result.err)
					require.Equal(t, http.StatusServiceUnavailable, result.status)
					var failure struct {
						Error struct {
							Code      string `json:"code"`
							Retryable *bool  `json:"retryable"`
						} `json:"error"`
					}
					require.NoError(t, json.Unmarshal(result.body, &failure))
					require.Equal(t, "outcome_unknown", failure.Error.Code)
					require.NotNil(t, failure.Error.Retryable)
					require.False(t, *failure.Error.Retryable)
				case <-deadline.C:
					t.Fatal("cancel HTTP response did not complete")
				}
			} else {
				select {
				case <-hit:
				case result := <-done:
					t.Fatalf("cancel not intercepted; HTTP %d", result.status)
				case <-time.After(6 * time.Second):
					t.Fatal("cancel not intercepted")
				}

				switch mode {
				case "onlyHTTP":
					cancel()
				case "onlyRestart":
					p.Stop(t, true)
				}
				oldHTTP := <-done
				if mode == "both" {
					require.Equal(t, http.StatusServiceUnavailable, oldHTTP.status)
					p.Stop(t, true)
				}
			}
			if mode == "both" || mode == "onlyRestart" {
				p = f.Start()
				issue = startRoleMCP(t, f, corefixture.WaitBinding(t, p, "issue", owner.OwnerID, "ready"))
			}

			canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", work.Ticket))
			corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
			targets := drainInterrupts(peer.interrupts)
			if mode == "onlyHTTP" {
				require.Equal(t, []string{peer.nativeID(t, old.SessionID) + "/old-turn"}, targets)
				require.Zero(t, forwarded.Load())
			}
			for _, target := range targets {
				require.Equal(t, peer.nativeID(t, old.SessionID)+"/old-turn", target)
			}

			reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("again", canceled.Ticket))
			if mode == "onlyHTTP" {
				// Normal handoff mutex must hold while Core's in-flight cancel RPC stays open.
				time.Sleep(400 * time.Millisecond)
				pending := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+reopened.SessionBinding.ID)
				require.Equal(t, "pending", pending.State)
				unblock()
			}

			unblock()
			require.Eventually(t, func() bool { return forwarded.Load() == 1 }, 4*time.Second, 20*time.Millisecond)
			requireBlockedCodexHandoff(t, p, old, reopened)
			require.NoError(t, rpcfixture.SaveResult(&after)(mass.GetSessionV7(t.Context(), ref)))
			require.Equal(t, before.Metadata.CreatedAt, after.Metadata.CreatedAt)
			peer.quiet(t, 250*time.Millisecond)
			// Sibling Ticket remains active and untouched on its own Session.
			var siblingSession rpcwire.SessionV7
			require.NoError(t, rpcfixture.SaveResult(&siblingSession)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: sibling.Namespace, Name: sibling.Name})))
			require.Equal(t, sibling.Namespace+"/"+sibling.Name, siblingSession.Metadata.Namespace+"/"+siblingSession.Metadata.Name)
		})
	}
}

func TestSessionChatCancelAfterTargetSelectionRecovery(t *testing.T) {
	t.Parallel()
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
		status, _ := corefixture.Request(t, http.MethodPost, p.Endpoint, path, "", map[string]any{"action": "cancel", "target": chatFixtureTarget(old)})
		done <- status
	}()
	select {
	case <-gate.entered:
		require.Equal(t, peer.nativeID(t, old.SessionID)+"/old-turn", gate.observed)
	case status := <-done:
		t.Fatalf("cancel finished with HTTP %d before reaching native peer", status)
	case <-time.After(6 * time.Second):
		t.Fatal("native turn/interrupt did not reach peer")
	}
	require.Equal(t, http.StatusServiceUnavailable, <-done)

	// Wait for massd to settle the dropped native Codex connection offline.
	ref := resource.SessionRef{Namespace: old.Namespace, Name: old.Name}
	require.Eventually(t, func() bool {
		var current rpcwire.SessionV7
		return rpcfixture.SaveResult(&current)(mass.GetSessionV7(t.Context(), ref)) == nil && current.Status.State == "offline"
	}, 6*time.Second, 20*time.Millisecond)
	drainInterrupts(peer.interrupts)

	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel-after-select", work.Ticket))
	var stop *sessionpkg.StopRequest
	require.Eventually(t, func() bool {
		b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
		stop = b.Stop
		return stop != nil && stop.Status != "requested" && stop.Status != "dispatching"
	}, 6*time.Second, 20*time.Millisecond)
	require.Equal(t, "blocked", stop.Status)
	require.Equal(t, "offline", stop.SessionState)

	reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("reopen-after-select", canceled.Ticket))
	requireBlockedCodexHandoff(t, p, old, reopened)
	assertNoInterrupt(t, peer.interrupts, 400*time.Millisecond)
	peer.quiet(t, 200*time.Millisecond)
}

func requireBlockedCodexHandoff(t *testing.T, p *corefixture.Process, old sessionpkg.SessionBinding, reopened ticketpkg.WorkReceipt) {
	t.Helper()
	require.Equal(t, old.ID, reopened.SessionBinding.ID)
	require.Eventually(t, func() bool {
		b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
		return b.State == "pending" && b.HandoffPending && b.Namespace == old.Namespace && b.Name == old.Name && b.LastError != ""
	}, 6*time.Second, 25*time.Millisecond)
	corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "pending")
}
