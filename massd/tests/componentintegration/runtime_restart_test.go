package componentintegration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type restartPeer struct {
	work             string
	mu               sync.Mutex
	requests         map[string][]string
	answers          chan string
	holdStart        bool
	afterPrompt      chan struct{}
	afterCancel      chan struct{}
	releaseAfterIdle chan struct{}
	nativeMarkers    bool
}

func (peer *restartPeer) record(method, id string) int {
	peer.mu.Lock()
	defer peer.mu.Unlock()
	peer.requests[method] = append(peer.requests[method], id)
	return len(peer.requests[method])
}

func (peer *restartPeer) listen(t *testing.T, network, address string, restarted bool) (string, func()) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	require.NoError(t, err)
	server := &http.Server{ReadHeaderTimeout: time.Second}
	server.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		peer.serve(t, conn, restarted)
	})
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	stop := sync.OnceFunc(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	t.Cleanup(stop)
	return listener.Addr().String(), stop
}

func (peer *restartPeer) serve(t *testing.T, conn *websocket.Conn, restarted bool) {
	type object = map[string]any
	var pendingStart object
	nextTurn := false
	for {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params struct{ ThreadID, TurnID, Cwd string }
			Result struct{ Decision string }
		}
		if conn.ReadJSON(&frame) != nil {
			return
		}
		id := frame.Params.ThreadID
		if frame.Method == "thread/start" {
			id = filepath.Base(frame.Params.Cwd)
		}
		sequence := peer.record(frame.Method, id)
		turn := object{"id": "turn-" + id, "items": []any{}, "status": "inProgress"}
		notify := func(method string, params object) {
			params["threadId"] = id
			assert.NoError(t, conn.WriteJSON(object{"method": method, "params": params}))
		}
		approval := func() {
			assert.NoError(t, conn.WriteJSON(object{"id": "approval", "method": "item/commandExecution/requestApproval", "params": object{
				"threadId": id, "turnId": turn["id"], "itemId": "cmd", "command": "echo hello", "startedAtMs": 1234,
				"cwd": filepath.Join(peer.work, id), "availableDecisions": []string{"accept", "decline"},
			}}))
		}
		result := object{}
		switch frame.Method {
		case "initialize":
			result = object{"userAgent": "controlled", "codexHome": peer.work, "platformFamily": "unix", "platformOs": "linux"}
		case "initialized":
			continue
		case "config/read":
			result = testpeer.CodexConfigReadResult()
		case "thread/start", "thread/resume", "thread/read":
			if frame.Method == "thread/resume" && restarted && id == "failed" {
				if err := conn.WriteJSON(object{"id": frame.ID, "error": object{"code": -32602, "message": "unknown thread"}}); err != nil {
					t.Errorf("reject resume: %v", err)
					return
				}
				continue
			}
			cwd := filepath.Join(peer.work, id)
			status := object{"type": "idle"}
			result = object{
				"thread": object{
					"id": id, "sessionId": id, "cliVersion": "0.162.1", "createdAt": 1, "updatedAt": 1,
					"cwd": cwd, "ephemeral": false, "modelProvider": "test", "preview": "", "projectId": nil, "source": "appServer", "status": status, "turns": []any{},
				},
				"approvalPolicy": "never", "approvalsReviewer": "user", "cwd": cwd, "model": "test", "modelProvider": "test", "sandbox": object{"type": "dangerFullAccess"},
			}
			if frame.Method == "thread/read" {
				result = object{"thread": result["thread"]}
				break
			}
			if restarted && (id == "active" || id == "approval") {
				if id == "approval" {
					status["type"], status["activeFlags"] = "active", []string{"waitingOnApproval"}
					approval()
				} else {
					turn["status"] = "completed"
					turn["itemsView"] = "full"
					turn["items"] = []object{{"id": "msg", "type": "agentMessage", "text": "revised"}}
				}
				result["initialTurnsPage"] = object{"data": []object{turn}}
			}
		case "turn/start":
			notify("thread/status/changed", object{"status": object{"type": "active", "activeFlags": []string{}}})
			if peer.nativeMarkers {
				turn["id"] = fmt.Sprintf("turn-%d", sequence)
				notify("turn/started", object{"turn": turn})
				notify("future/notification", object{"marker": standaloneNativeMarker})
				for i := range 2 {
					notify("item/completed", object{"turnId": turn["id"], "completedAtMs": 1234, "item": object{
						"type": "agentMessage", "id": fmt.Sprintf("msg-%d-%d", sequence, i), "text": fmt.Sprintf("message %d", i),
						"futureField": attachedNativeMarker,
					}})
				}
				result["turn"] = turn
				break
			}
			if nextTurn {
				turn["id"] = "turn-next"
				notify("turn/started", object{"turn": turn})
				result["turn"] = turn
				break
			}
			approvalFirst := peer.afterPrompt != nil || peer.afterCancel != nil
			if !approvalFirst {
				notify("turn/started", object{"turn": turn})
			}
			if id == "approval" || approvalFirst {
				notify("thread/status/changed", object{"status": object{"type": "active", "activeFlags": []string{"waitingOnApproval"}}})
				approval()
			} else {
				notify("item/completed", object{"turnId": turn["id"], "completedAtMs": 1234, "item": object{"type": "agentMessage", "id": "msg", "text": "original"}})
			}
			result["turn"] = turn
			if peer.holdStart {
				if err := conn.SetReadDeadline(time.Now().Add(6 * time.Second)); err != nil {
					t.Errorf("set read deadline while holding turn/start: %v", err)
					return
				}
				pendingStart = object{"id": frame.ID, "result": result}
				continue
			}
		case "turn/interrupt":
			peer.record("interruptTarget", frame.Params.TurnID)
			if pendingStart != nil {
				if peer.releaseAfterIdle != nil {
					notify("thread/status/changed", object{"status": object{"type": "idle"}})
					if peer.afterPrompt != nil {
						turn["status"] = "interrupted"
						notify("turn/completed", object{"turn": turn})
					}
					select {
					case <-peer.releaseAfterIdle:
					case <-time.After(6 * time.Second):
						return
					}
				}
				if err := conn.SetReadDeadline(time.Time{}); err != nil {
					t.Errorf("clear read deadline: %v", err)
					return
				}
				if peer.afterCancel != nil {
					if err := conn.WriteJSON(object{"id": frame.ID, "result": result}); err != nil {
						t.Errorf("reply to interrupt: %v", err)
						return
					}
					select {
					case <-peer.afterCancel:
					case <-time.After(6 * time.Second):
						return
					}
				}
				if err := conn.WriteJSON(pendingStart); err != nil {
					t.Errorf("reply to held turn/start: %v", err)
					return
				}
				pendingStart = nil
				if peer.afterCancel != nil {
					continue
				}
				if peer.afterPrompt != nil {
					select {
					case <-peer.afterPrompt:
					case <-time.After(6 * time.Second):
						return
					}
					nextTurn = peer.releaseAfterIdle != nil
				}
			} else if !restarted && !peer.holdStart {
				return
			}
		case "thread/unsubscribe":
			result["status"] = "unsubscribed"
		case "":
			assert.JSONEq(t, `"approval"`, string(frame.ID))
			select {
			case peer.answers <- frame.Result.Decision:
			default:
				t.Error("unexpected repeated approval answer")
			}
			continue
		default:
			t.Errorf("unexpected native method %q", frame.Method)
			return
		}
		if conn.WriteJSON(object{"id": frame.ID, "result": result}) != nil {
			return
		}
		if frame.Method == "turn/start" && peer.nativeMarkers {
			notify("thread/status/changed", object{"status": object{"type": "idle"}})
			notify("turn/completed", object{"turn": object{"id": turn["id"], "items": []any{}, "status": "completed"}})
		}
	}
}

func setupControlledRuntime(t *testing.T, peer *restartPeer) *service.Service {
	t.Helper()
	address, _ := peer.listen(t, "tcp", "127.0.0.1:0", false)
	svc, _ := setup(t, nil)
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{
		Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": "ws://" + address}},
	}})
	require.NoError(t, err)
	return svc
}

func openControlledSession(t *testing.T, ctx context.Context, svc *service.Service, peer *restartPeer) resource.SessionRef {
	t.Helper()
	_, err := svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	cwd := filepath.Join(peer.work, "held")
	require.NoError(t, os.Mkdir(cwd, 0o700))
	session, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "held"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
	})
	require.NoError(t, err)
	return resource.SessionRef{SessionID: session.Status.SessionID}
}

func TestPromptFrameLimitBeforeWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	peer := &restartPeer{work: t.TempDir(), requests: map[string][]string{}}
	svc := setupControlledRuntime(t, peer)
	ref := openControlledSession(t, ctx, svc, peer)
	input := (runtime.Input{Content: []events.ContentBlock{events.Text(strings.Repeat("x", 8<<20))}}).WithID()
	receipt, err := svc.SendPrompt(ctx, ref, input)
	var problem *runtime.OperationError
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "unavailable", problem.Code)
	require.Equal(t, agent.InputNotApplied, receipt.Result)
	require.Equal(t, runtime.Acceptance{Sent: runtime.Bool(false)}, receipt.Acceptance)
	require.Equal(t, input.InputID, receipt.InputID)
	_, err = svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	resumeCtx, cancelResume := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancelResume()
	initial := (runtime.Input{Content: input.Content}).WithID()
	resumed, err := svc.ResumeSessionWithOptions(resumeCtx, ref, resource.SessionResume{InitialInput: &initial})
	require.NoError(t, err)
	require.Equal(t, ref.SessionID, resumed.Status.SessionID)
	require.NotNil(t, resumed.InitialInputError)
	require.Equal(t, "unavailable", resumed.InitialInputError.Code, "resume input: %+v", resumed.InitialInputError)
	receipt.InputID = initial.InputID
	require.Equal(t, &receipt, resumed.InitialInputReceipt)
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, []string{"held"}, peer.requests["thread/resume"])
	require.Empty(t, peer.requests["turn/start"])
}

func TestCancelBeforeStartReply(t *testing.T) {
	for _, scenario := range []string{"active", "inactive", "approval-start-first", "approval-interrupt-first", "approval-next-turn"} {
		t.Run(scenario, func(t *testing.T) {
			testCancelBeforeStartReply(t, scenario)
		})
	}
}

func testCancelBeforeStartReply(t *testing.T, scenario string) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	peer := &restartPeer{work: t.TempDir(), requests: map[string][]string{}, holdStart: true}
	nextTurn := scenario == "approval-next-turn"
	waitFor := "agent.message"
	if scenario == "inactive" || nextTurn {
		peer.releaseAfterIdle = make(chan struct{})
	}
	switch scenario {
	case "approval-start-first", "approval-next-turn":
		waitFor = "session.interaction_requested"
		peer.afterPrompt = make(chan struct{})
	case "approval-interrupt-first":
		waitFor = "session.interaction_requested"
		peer.afterCancel = make(chan struct{})
	}
	svc := setupControlledRuntime(t, peer)
	ref := openControlledSession(t, ctx, svc, peer)
	sub, err := svc.SubscribeChatEvents(ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })
	require.Empty(t, sub.TakeInitial())
	done := make(chan error, 1)
	go func() {
		_, err := svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("work")}})
		if peer.afterPrompt != nil {
			close(peer.afterPrompt)
		}
		done <- err
	}()
	for {
		event, err := nextSubscription(sub.Subscription, ctx)
		require.NoError(t, err)
		if event.Type() == waitFor {
			break
		}
	}
	type outcome struct {
		receipt runtime.CancelReceipt
		err     error
	}
	canceled := make(chan outcome, 1)
	go func() {
		first, err := svc.Cancel(ctx, ref)
		if peer.afterCancel != nil {
			close(peer.afterCancel)
		}
		canceled <- outcome{first, err}
	}()
	if peer.releaseAfterIdle != nil {
		release := sync.OnceFunc(func() { close(peer.releaseAfterIdle) })
		defer release()
		for {
			idle, err := nextSubscription(sub.Subscription, ctx)
			require.NoError(t, err)
			if state, ok := idle.Payload().(events.StateUpdate); ok && state.State == events.Idle {
				break
			}
		}
		release()
	}
	result := <-canceled
	first, err := result.receipt, result.err
	require.NoError(t, err)
	require.Equal(t, "controlAcknowledged", first.Result)
	require.NoError(t, <-done)
	targets := []string{"turn-held"}
	if nextTurn {
		_, err := svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("next")}})
		require.NoError(t, err)
		targets = append(targets, "turn-next")
	}
	again, err := svc.Cancel(ctx, ref)
	require.NoError(t, err)
	if nextTurn {
		require.Equal(t, "controlAcknowledged", again.Result)
	} else if scenario == "inactive" {
		require.Equal(t, runtime.CancelReceipt{Result: "noActiveWork", Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, again)
	} else {
		require.Equal(t, first, again)
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	require.Equal(t, targets, peer.requests["interruptTarget"])
}

func TestRuntimeRestart(t *testing.T) {
	for _, network := range []string{"unix", "tcp"} {
		t.Run(network, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			peer := &restartPeer{work: t.TempDir(), requests: map[string][]string{}, answers: make(chan string, 4)}
			address, scheme := "127.0.0.1:0", "ws://"
			if network == "unix" {
				t.Setenv("TMPDIR", "/tmp")
				address, scheme = filepath.Join(t.TempDir(), "peer.sock"), "unix://"
			}
			address, stop := peer.listen(t, network, address, false)
			svc, _ := setup(t, nil)
			_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{
				Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": scheme + address}},
			}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(ctx, "agent")
			require.NoError(t, err)
			open := func(name string) resource.SessionRef {
				t.Helper()
				require.NoError(t, os.Mkdir(filepath.Join(peer.work, name), 0o700))
				session, err := svc.CreateSession(ctx, resource.Session{
					Metadata: resource.Metadata{Namespace: "default", Name: name},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: filepath.Join(peer.work, name)}},
				})
				require.NoError(t, err)
				require.Equal(t, name, session.Status.NativeID)
				require.Equal(t, session.Metadata.UID, session.Status.SessionID)
				require.NotEqual(t, name, session.Status.SessionID)
				return resource.SessionRef{SessionID: session.Status.SessionID}
			}
			active, approval, idle, failed := open("active"), open("approval"), open("idle"), open("failed")
			subscribe := func(ref resource.SessionRef) func(string) events.SessionEvent {
				sub, err := svc.SubscribeChatEvents(ref)
				require.NoError(t, err)
				require.Empty(t, sub.TakeInitial())
				t.Cleanup(func() { require.NoError(t, sub.Close()) })
				return func(kind string) events.SessionEvent {
					t.Helper()
					for {
						event, err := nextSubscription(sub.Subscription, ctx)
						require.NoError(t, err, "%s waiting for %s", ref.SessionID, kind)
						require.Equal(t, ref.SessionID, event.SessionID)
						deliver, err := sub.Deliver(event)
						require.NoError(t, err)
						if deliver && event.Type() == kind {
							return event
						}
					}
				}
			}
			message, interaction, idleMessage := subscribe(active), subscribe(approval), subscribe(idle)
			input := runtime.Input{Content: []events.ContentBlock{events.Text("work")}}
			_, err = svc.SendPrompt(ctx, active, input)
			require.NoError(t, err)
			first := message("agent.message")
			awaitServiceHistory(t, svc, active, first.EventID)
			_, err = svc.SendPrompt(ctx, approval, input)
			require.NoError(t, err)
			old := interaction("session.interaction_requested").Payload().(events.InteractionRequested)
			stop()
			lost, err := svc.Cancel(ctx, active)
			require.Error(t, err)
			assert.Equal(t, runtime.Acceptance{Sent: runtime.Bool(true)}, lost.Acceptance)
			expired := interaction("session.interaction_closed").Payload().(events.InteractionClosed)
			require.Equal(t, old.Interaction, expired.Interaction)
			unsent, err := svc.Cancel(ctx, approval)
			require.Error(t, err)
			assert.Equal(t, runtime.Bool(false), unsent.Acceptance.Sent)
			_, stopRestarted := peer.listen(t, network, address, true)
			fresh := interaction("session.interaction_requested").Payload().(events.InteractionRequested)
			require.NotEqual(t, old.Interaction, fresh.Interaction)
			answer := map[string]any{"outcome": "selected", "optionId": "allow-once"}
			_, err = svc.AnswerInteraction(ctx, approval, string(old.Interaction), answer)
			require.Error(t, err)
			_, err = svc.AnswerInteraction(ctx, approval, string(fresh.Interaction), answer)
			require.NoError(t, err)
			select {
			case decision := <-peer.answers:
				require.Equal(t, "accept", decision)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			retry, err := svc.Cancel(ctx, approval)
			require.NoError(t, err)
			require.Equal(t, runtime.Bool(true), retry.Acceptance.Sent)
			require.Equal(t, runtime.Bool(true), retry.Acceptance.NativeAccepted)
			revised := message("agent.message")
			require.True(t, first.Source().SameRun(revised.Source()))
			require.Equal(t, first.ItemID, revised.ItemID)
			require.NotEqual(t, first.EventID, revised.EventID)
			require.Equal(t, events.Text("revised"), revised.Payload().(events.AgentMessage).Content[0])
			require.Eventually(t, func() bool {
				session, err := svc.GetSession(failed)
				return err == nil && session.Status.Reason == resource.SessionReasonOwnerReleased
			}, 4*time.Second, 10*time.Millisecond)
			for {
				receipt, sendErr := svc.SendPrompt(ctx, idle, input)
				if sendErr == nil {
					break
				}
				require.Equal(t, runtime.Bool(false), receipt.Acceptance.Sent, "cannot retry uncertain work: %v", sendErr)
				require.NoError(t, ctx.Err(), "idle session unavailable: %v", sendErr)
				time.Sleep(10 * time.Millisecond)
			}
			idleMessage("agent.message")
			closed, err := svc.CloseSession(ctx, active)
			require.NoError(t, err)
			require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
			page := awaitServiceHistory(t, svc, active, revised.EventID)
			var ids []string
			for _, event := range page.Events {
				if _, ok := event.Payload().(events.AgentMessage); ok {
					ids = append(ids, event.EventID)
				}
			}
			require.Equal(t, []string{revised.EventID}, ids)
			stopped, err := svc.StopRuntime(ctx, "agent")
			require.NoError(t, err)
			require.Equal(t, "stopped", stopped.Status.State)
			stopRestarted()
			peer.mu.Lock()
			defer peer.mu.Unlock()
			for _, method := range []string{"thread/start", "thread/resume"} {
				require.ElementsMatch(t, []string{"active", "approval", "idle", "failed"}, peer.requests[method])
			}
			require.Equal(t, []string{"active", "approval", "idle"}, peer.requests["turn/start"])
			require.Equal(t, []string{"active", "approval"}, peer.requests["turn/interrupt"])
			require.Len(t, peer.requests[""], 1)
		})
	}
}
