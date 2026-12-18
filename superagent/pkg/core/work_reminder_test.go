package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestTicketSubmissionReceipt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		result     string
		acceptance runtime.Acceptance
		err        error
		attempt    string
		state      string
	}{
		{"written", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "delivered", "delivered"},
		{"not applied", "not_applied", runtime.Acceptance{Sent: runtime.Bool(true)}, nil, "blocked", "unknown"},
		{"native rejection", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}, nil, "blocked", "unknown"},
		{"not sent", "applied_best_effort", runtime.Acceptance{Sent: runtime.Bool(false)}, nil, "pending", "unknown"},
		{"no write evidence", "applied_best_effort", runtime.Acceptance{}, nil, "blocked", "unknown"},
		{"lost response", "", runtime.Acceptance{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}, "transport_unknown", "unknown"},
		{"native outcome unknown", "", runtime.Acceptance{}, &runtime.OperationError{Code: "outcome_unknown", Reason: "native_timeout"}, "blocked_unknown", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := classifyAttempt(Attempt{}, tc.acceptance, tc.result, true, tc.err)
			require.Equal(t, tc.attempt, attempt.Status)
			watch := ticketWatch{evidence: WorkObservation{Provider: "claude"}}
			watch.recordReceipt(attempt, agent.InputResult(tc.result), "")
			require.Equal(t, tc.state, watch.evidence.State)
			require.Nil(t, watch.evidence.End)
		})
	}
}

func TestTicketDeliveredWithoutLiveObservation(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			watch := ticketWatch{evidence: WorkObservation{Provider: provider}}
			watch.recordReceipt(Attempt{Status: "delivered"}, agent.InputAppliedNewWork, "")
			require.Equal(t, "delivered", watch.evidence.State)
			require.Equal(t, "live_subscription_unavailable", watch.evidence.ObservationGap)
			require.False(t, watch.evidence.Continuous)
			require.Nil(t, watch.evidence.End)
		})
	}
}

func TestObservationStaleCallbacksAndLostSession(t *testing.T) {
	server, _ := startCoreResourceFixture(t)
	ctx := t.Context()
	store := server.store
	_, err := store.db.ExecContext(ctx, `INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES('now','{"id":"mass-i1","status":"active"}','issue','');
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'now','{"id":"mass-i1-t1","issueId":"mass-i1","status":"active","currentSessionBindingId":"current"}','ticket','')`)
	require.NoError(t, err)
	o := WorkObservation{SessionBindingID: "current", Generation: 2, SessionID: "session", SessionUID: "uid", WorkEventID: "B", ExecutionEventID: "B", AttemptID: "second", State: "observing", ReplyState: "waiting"}
	b := SessionBinding{ID: "current", Role: "ticket", OwnerID: "mass-i1-t1", IssueID: "mass-i1", TicketID: "mass-i1-t1", State: "ready", SessionID: o.SessionID, SessionUID: o.SessionUID, Generation: o.Generation, WorkObservation: &o}
	body, err := json.Marshal(b)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES('current','ticket','mass-i1-t1',2,'now','current','{}','ready',?)`, string(body))
	require.NoError(t, err)
	for _, change := range []func(*WorkObservation){
		func(old *WorkObservation) { old.SessionUID = "previous" },
		func(old *WorkObservation) { old.Generation-- },
		func(old *WorkObservation) { old.SessionBindingID = "retired" },
		func(old *WorkObservation) { old.WorkEventID = "A" },
		func(old *WorkObservation) { old.AttemptID = "first" },
	} {
		stale := o
		change(&stale)
		stale.State, stale.End = "ended", &WorkEnd{Reason: "idle"}
		require.NoError(t, store.recordTicketObservation(ctx, b, stale))
	}
	saved, err := store.readyTicketBinding(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, &o, saved.WorkObservation)
	b.State, b.LastError = "pending", "session_missing"
	for range 2 {
		require.NoError(t, store.updateBinding(ctx, b))
	}
	var count int
	require.NoError(t, store.db.QueryRowContext(ctx, "SELECT count(*) FROM internal_events").Scan(&count))
	require.Equal(t, 1, count)
	var kind, receiver, state string
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT kind,receiver_id FROM internal_events`).Scan(&kind, &receiver))
	require.Equal(t, uncertainReplyKind, kind)
	require.Equal(t, b.IssueID, receiver)
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT body->>'$.workObservation.replyState' FROM session_bindings WHERE id='current'`).Scan(&state))
	require.Equal(t, "unconfirmed", state)
}

func TestWorkReminderSharedTurnBystanderCannotSettleTicket(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result agent.InputResult
	}{
		{"new work", agent.InputAppliedNewWork},
		{"current work", agent.InputAppliedCurrentWork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const (
				subID     = "sub-shared-turn"
				sessionID = "shared-thread"
				namespace = "ns"
				name      = "ticket"
				ticketX   = "turn-x"
				bystander = "turn-y"
			)
			sendCh := make(chan events.SessionEvent, 16)
			subscribed := make(chan struct{})
			upgrader := websocket.Upgrader{}
			wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				for {
					var req struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
					}
					if conn.ReadJSON(&req) != nil {
						return
					}
					switch req.Method {
					case "initialize":
						if conn.WriteJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      req.ID,
							"result":  map[string]any{"protocolVersion": rpcwire.Version, "serverInfo": map[string]string{"name": rpcwire.ServerName, "version": "test"}},
						}) != nil {
							return
						}
					case "session/subscribe":
						if conn.WriteJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      req.ID,
							"result":  map[string]string{"subscriptionId": subID},
						}) != nil {
							return
						}
						close(subscribed)
						for {
							select {
							case ev, ok := <-sendCh:
								if !ok {
									return
								}
								if conn.WriteJSON(map[string]any{
									"jsonrpc": "2.0",
									"method":  "session/event",
									"params":  map[string]any{"subscriptionId": subID, "event": ev},
								}) != nil {
									return
								}
							case <-ctx.Done():
								return
							}
						}
					default:
						return
					}
				}
			}))
			t.Cleanup(wsServer.Close)

			config := testStoreConfig(t)
			store, err := OpenStore(ctx, config, TelemetryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			config.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(wsServer.URL, "http") + "/jsonrpc"}
			server := &Server{store: store, config: config}

			_, err = store.db.ExecContext(ctx, `
INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES('now','{"id":"mass-i1","status":"active"}','issue','');
INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'now','{"id":"mass-i1-t1","issueId":"mass-i1","status":"active","currentSessionBindingId":"current"}','ticket','');
INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('evt-x','ticket_session_started','issue','mass-i1','ticket','mass-i1-t1','now',1,'sent',
 '[{"id":"att-1","bindingId":"current","sessionId":"shared-thread","sessionUid":"uid","outcome":"delivered"}]')`)
			require.NoError(t, err)

			b := SessionBinding{
				ID: "current", Role: "ticket", OwnerID: "mass-i1-t1", IssueID: "mass-i1", TicketID: "mass-i1-t1",
				State: "ready", RuntimeType: "codex", Namespace: namespace, Name: name,
				SessionID: sessionID, SessionUID: "uid", Generation: 1, StartEventID: "evt-x",
			}
			body, err := json.Marshal(b)
			require.NoError(t, err)
			_, err = store.db.ExecContext(ctx, `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES('current','ticket','mass-i1-t1',1,'now','current','{}','ready',?)`, string(body))
			require.NoError(t, err)

			watch := server.prepareTicketWatch(ctx, b, Attempt{ID: "att-1"})
			require.NotNil(t, watch.sub)
			<-subscribed
			watch.evidence.ExecutionEventID = "evt-x"
			watch.dispatchedAt = time.Now().Add(-time.Second)
			watch.recordReceipt(Attempt{ID: "att-1", Status: "delivered"}, tc.result, ticketX)

			tx, err := store.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			require.NoError(t, settleTicketObservation(ctx, tx, &watch.evidence))
			require.NoError(t, tx.Commit())

			life, cancelLife := context.WithCancel(ctx)
			t.Cleanup(func() {
				cancelLife()
				server.stopTicketWatch(b.ID)
				server.ticketWatchGroup.Wait()
			})
			server.startTicketWatch(life, b, watch, true)

			makeEvent := func(payload events.Payload, work *agent.WorkEvidence, itemID string) events.SessionEvent {
				t.Helper()
				ev, err := events.NewEvent(events.EventBase{
					EventID:     uuid.NewString(),
					Namespace:   namespace,
					SessionName: name,
					SessionID:   sessionID,
					Time:        time.Now().UTC(),
					ItemID:      itemID,
					Work:        work,
				}, payload, events.Source{})
				require.NoError(t, err)
				return ev
			}

			// Bystander Y runs to completion, plus child-thread and anonymous idle events.
			sendCh <- makeEvent(events.MessageChunk{MessageID: "msg-y", Content: []events.ContentBlock{events.Text("bystander delta")}}, &agent.WorkEvidence{ID: bystander}, uuid.NewString())
			sendCh <- makeEvent(events.StateUpdate{PreviousState: events.Idle, State: events.Running}, &agent.WorkEvidence{ID: bystander, Status: agent.WorkActive}, "")
			sendCh <- makeEvent(events.StateUpdate{PreviousState: events.Running, State: events.Idle, StopReason: "completed"}, &agent.WorkEvidence{ID: bystander, Status: agent.WorkTerminal}, "")
			sendCh <- makeEvent(events.StateUpdate{PreviousState: events.Running, State: events.Idle, StopReason: "completed"}, &agent.WorkEvidence{ID: ticketX, Child: true}, "")
			sendCh <- makeEvent(events.StateUpdate{PreviousState: events.Running, State: events.Idle}, &agent.WorkEvidence{Status: agent.WorkInactive}, "")

			// Give consume loop time to process all bystander events.
			time.Sleep(150 * time.Millisecond)

			mid, err := store.readyTicketBinding(ctx, b.ID)
			require.NoError(t, err)
			require.NotNil(t, mid.WorkObservation)
			require.Equal(t, "observing", mid.WorkObservation.State, "bystander Y terminal state must not end Ticket observation")
			require.Nil(t, mid.WorkObservation.End, "bystander Y must not record Ticket WorkEnd")
			require.Equal(t, tc.result == agent.InputAppliedCurrentWork, mid.WorkObservation.ActivityObserved, "bystander Y activity must not mark Ticket activity observed")
			require.False(t, store.writerReleased(ctx, mid), "bystander Y terminal state must not count as Ticket writer release")
			var reminderCount int
			require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM internal_events WHERE kind=?`, replyReminderKind).Scan(&reminderCount))
			require.Equal(t, 0, reminderCount, "bystander Y must not enqueue reply_reminder")

			// Now Ticket's own turn X runs and reaches terminal idle.
			sendCh <- makeEvent(events.StateUpdate{PreviousState: events.Idle, State: events.Running}, &agent.WorkEvidence{ID: ticketX, Status: agent.WorkActive}, "")
			endX := makeEvent(events.StateUpdate{PreviousState: events.Running, State: events.Idle, StopReason: "completed"}, &agent.WorkEvidence{ID: ticketX, Status: agent.WorkTerminal}, "")
			sendCh <- endX

			require.Eventually(t, func() bool {
				saved, getErr := store.readyTicketBinding(ctx, b.ID)
				return getErr == nil && saved.WorkObservation != nil && saved.WorkObservation.State == "ended"
			}, 3*time.Second, 10*time.Millisecond)

			final, err := store.readyTicketBinding(ctx, b.ID)
			require.NoError(t, err)
			require.NotNil(t, final.WorkObservation.End)
			require.Equal(t, endX.EventID, final.WorkObservation.End.EventID)
			require.True(t, final.WorkObservation.Continuous)
			require.True(t, store.writerReleased(ctx, final))
			require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM internal_events WHERE kind=?`, replyReminderKind).Scan(&reminderCount))
			require.Equal(t, 1, reminderCount)
		})
	}
}
