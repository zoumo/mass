package codex

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestRuntimeListenerPeer(t *testing.T) {
	if os.Getenv("MASS_LISTENER_PEER") != "1" {
		return
	}
	index := slices.Index(os.Args, "--listen")
	require.Positive(t, index)
	endpoint, err := url.Parse(os.Args[index+1])
	require.NoError(t, err)
	network, address := "tcp", endpoint.Host
	if endpoint.Scheme == "unix" {
		network, address = "unix", endpoint.Path
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	require.NoError(t, err)
	server := http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var message struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		for conn.ReadJSON(&message) == nil {
			var result map[string]any
			switch message.Method {
			case "initialize":
				result = map[string]any{"userAgent": "synthetic", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux"}
			case "config/read":
				result = testpeer.CodexConfigReadResult()
			case "thread/start":
				cwd := os.Getenv("MASS_LISTENER_REMOTE_CWD")
				if message.Params["cwd"] != cwd {
					return
				}
				result = map[string]any{
					"thread": codexPeerThread(cwd), "cwd": cwd, "model": "synthetic", "modelProvider": "synthetic",
					"approvalPolicy": "never", "approvalsReviewer": "user", "sandbox": map[string]any{"type": "dangerFullAccess"},
				}
			case "thread/unsubscribe":
				result = map[string]any{"status": "unsubscribed"}
			default:
				continue
			}
			if conn.WriteJSON(map[string]any{"id": message.ID, "result": result}) != nil {
				return
			}
		}
	})}
	require.NoError(t, server.Serve(listener))
}

func TestLaunchAndConnectOwnership(t *testing.T) {
	for _, network := range []string{"unix", "ws"} {
		t.Run(network, func(t *testing.T) {
			t.Setenv("TMPDIR", "/tmp")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			remoteCwd := filepath.Join(dir, "remote-only")
			address := "unix://" + filepath.Join(dir, "agent.sock")
			if network == "ws" {
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				address = "ws://" + listener.Addr().String()
				require.NoError(t, listener.Close())
			}
			executable, err := os.Executable()
			require.NoError(t, err)
			factory := Factory{}
			owner, err := factory.New("owner", runtime.Config{"launch": map[string]any{
				"executable": executable, "listen": address, "dir": dir,
				"args": []string{"-test.run=^TestRuntimeListenerPeer$"},
				"env":  testpeer.RuntimeEnv(map[string]string{"MASS_LISTENER_PEER": "1", "MASS_LISTENER_REMOTE_CWD": remoteCwd}),
			}})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, owner.Stop(context.Background())) })
			_, err = owner.Start(ctx)
			require.NoError(t, err)
			process, ok := owner.(agent.LocalProcessOwner).LocalProcess()
			require.True(t, ok)
			t.Setenv("PATH", "")
			for range 2 {
				client, err := factory.New("client", runtime.Config{"connect": map[string]any{"url": address}})
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, client.Stop(context.Background())) })
				_, err = client.Start(ctx)
				require.NoError(t, err)
				_, owned := client.(agent.LocalProcessOwner).LocalProcess()
				assert.False(t, owned)
				session := client.NewSession(runtime.Address{Namespace: "one", SessionName: "connected"})
				info, err := session.Open(ctx, runtime.OpenRequest{
					Spec: runtime.SessionSpec{Cwd: remoteCwd}, RequireLocalCwd: true,
				})
				require.NoError(t, err)
				require.Equal(t, "native-thread", info.SessionID)
				require.Empty(t, info.LocalCwd)
				require.NoDirExists(t, remoteCwd)
				require.NoError(t, session.Close(ctx))
				require.NoError(t, client.Stop(ctx))
			}
			require.NoError(t, owner.Stop(ctx))
			require.NoError(t, process.WaitRelease(ctx))
		})
	}
}
