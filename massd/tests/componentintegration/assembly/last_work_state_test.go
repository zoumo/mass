package componentintegration_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type assemblyLWSPeer struct {
	work string
}

func (p *assemblyLWSPeer) listen(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{ReadHeaderTimeout: time.Second}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, upgradeErr := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if !assert.NoError(t, upgradeErr) {
			return
		}
		defer conn.Close()
		p.serve(conn)
	})
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		require.NoError(t, srv.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	return ln.Addr().String()
}

func (p *assemblyLWSPeer) serve(conn *websocket.Conn) {
	type object = map[string]any
	for {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params struct {
				ThreadID string `json:"threadId"`
				Cwd      string `json:"cwd"`
			}
		}
		if conn.ReadJSON(&frame) != nil {
			return
		}
		id := frame.Params.ThreadID
		if frame.Method == "thread/start" {
			id = filepath.Base(frame.Params.Cwd)
		}
		notify := func(method string, params object) {
			params["threadId"] = id
			_ = conn.WriteJSON(object{"method": method, "params": params})
		}
		var result object
		switch frame.Method {
		case "initialize":
			result = object{"userAgent": "controlled", "codexHome": p.work, "platformFamily": "unix", "platformOs": "linux"}
		case "initialized":
			continue
		case "config/read":
			result = testpeer.CodexConfigReadResult()
		case "thread/start", "thread/resume", "thread/read":
			cwd := filepath.Join(p.work, id)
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
			}
		case "turn/start":
			turnID := "turn-" + id
			turn := object{"id": turnID, "items": []any{}, "status": "inProgress"}
			notify("thread/status/changed", object{"status": object{"type": "active", "activeFlags": []string{}}})
			notify("turn/started", object{"turn": turn})
			if id == "action" {
				notify("thread/status/changed", object{"status": object{"type": "active", "activeFlags": []string{"waitingOnApproval"}}})
				_ = conn.WriteJSON(object{"id": "approval-" + id, "method": "item/commandExecution/requestApproval", "params": object{
					"threadId": id, "turnId": turnID, "itemId": "cmd", "command": "echo hi", "startedAtMs": 1234,
					"cwd": filepath.Join(p.work, id), "availableDecisions": []string{"accept", "decline"},
				}})
			}
			result = object{"turn": turn}
			_ = conn.WriteJSON(object{"id": frame.ID, "result": result})
			if id == "idle" {
				notify("thread/status/changed", object{"status": object{"type": "idle"}})
				notify("turn/completed", object{"turn": object{"id": turnID, "items": []any{}, "status": "completed"}})
			}
			continue
		case "turn/interrupt":
			result = object{}
		case "thread/unsubscribe":
			result = object{"status": "unsubscribed"}
		default:
			result = object{}
		}
		if len(frame.ID) != 0 {
			_ = conn.WriteJSON(object{"id": frame.ID, "result": result})
		}
	}
}

func TestAssemblyLastWorkStateShutdownRestartAndResume(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			peer := &assemblyLWSPeer{work: t.TempDir()}
			address := peer.listen(t)
			dataDir := t.TempDir()
			opts := massd.Options{
				ExplicitRuntimesOnly: true,
				DataDir:              dataDir,
				MetaStore:            metastore.Config{Backend: backendName},
				Runtimes: []massd.RuntimeDeclaration{{
					Name:   "agent",
					Type:   "codex",
					Config: runtime.Config{"connect": map[string]any{"url": "ws://" + address}},
				}},
				Transport: transport.Options{WriteTimeout: 2 * time.Second},
			}

			start := func() (*massd.Instance, *client.Client) {
				inst, err := massd.Start(t.Context(), opts)
				require.NoError(t, err)
				rpc, err := client.NewInProcess(inst.Handler().Connect, client.Options{
					WriteTimeout: 2 * time.Second, SubscriptionQueueCapacity: 64,
				})
				require.NoError(t, err)
				t.Cleanup(func() {
					_ = rpc.Close()
					_ = inst.Shutdown(context.Background())
				})
				return inst, rpc
			}

			inst1, rpc1 := start()
			sessions := map[string]rpcwire.SessionV7{}
			for _, name := range []string{"running", "action", "idle"} {
				cwd := filepath.Join(peer.work, name)
				require.NoError(t, os.MkdirAll(cwd, 0o700))
				var s rpcwire.SessionV7
				require.NoError(t, rpcfixture.SaveResult(&s)(rpc1.CreateSessionV7(t.Context(), resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: name},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
				})))
				sessions[name] = s
				var receipt rpcwire.PromptReceipt
				require.NoError(t, rpcfixture.SaveResult(&receipt)(rpc1.SendPromptV7(t.Context(), resource.SessionRef{NativeID: s.Status.Agent.SessionID}, (runtime.PromptInput{
					Content: []events.ContentBlock{events.Text("start")},
				}).WithID(), nil)))
			}

			want := map[string]struct {
				state events.SessionState
				last  events.SessionState
			}{
				"running": {state: events.Running, last: events.Running},
				"action":  {state: events.RequiresAction, last: events.RequiresAction},
				"idle":    {state: events.Idle, last: ""},
			}
			for name, expect := range want {
				ref := resource.SessionRef{NativeID: sessions[name].Status.Agent.SessionID}
				require.Eventually(t, func() bool {
					var cur rpcwire.SessionV7
					return rpcfixture.SaveResult(&cur)(rpc1.GetSessionV7(t.Context(), ref)) == nil && cur.Status.State == expect.state
				}, 5*time.Second, 10*time.Millisecond, name)
			}

			require.NoError(t, rpc1.Close())
			var shutOnce sync.Once
			shutOnce.Do(func() {
				require.NoError(t, inst1.Shutdown(t.Context()))
			})

			// Restart and verify persisted values through GetSession and ListSessions.
			_, rpc2 := start()
			var page rpcwire.SessionPageV7
			require.NoError(t, rpc2.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo"}, &page))
			require.Len(t, page.Items, 3)
			listed := map[string]rpcwire.SessionV7{}
			for _, item := range page.Items {
				listed[item.Metadata.Name] = item
			}
			for name, expect := range want {
				var byID, byName rpcwire.SessionV7
				require.NoError(t, rpcfixture.SaveResult(&byID)(rpc2.GetSessionV7(t.Context(), resource.SessionRef{NativeID: sessions[name].Status.Agent.SessionID})))
				require.NoError(t, rpcfixture.SaveResult(&byName)(rpc2.GetSessionV7(t.Context(), resource.SessionRef{Namespace: "demo", Name: name})))
				for _, got := range []rpcwire.SessionV7{byID, byName, listed[name]} {
					require.Equal(t, events.SessionState("offline"), got.Status.State, name)
					require.Equal(t, expect.last, got.Status.LastWorkState, name)
				}
			}

			// Resume confirms online state (idle from fixture) and clears lastWorkState.
			ref := resource.SessionRef{NativeID: sessions["running"].Status.Agent.SessionID}
			var resumed rpcwire.SessionV7
			require.NoError(t, rpcfixture.SaveResult(&resumed)(rpc2.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})))
			require.Equal(t, events.Idle, resumed.Status.State)
			require.Empty(t, resumed.Status.LastWorkState)

			// Close again from idle omits lastWorkState.
			var reclosed rpcwire.SessionV7
			require.NoError(t, rpcfixture.SaveResult(&reclosed)(rpc2.CloseSessionV7(t.Context(), ref, nil)))
			require.Equal(t, events.SessionState("offline"), reclosed.Status.State)
			require.Empty(t, reclosed.Status.LastWorkState)
		})
	}
}
