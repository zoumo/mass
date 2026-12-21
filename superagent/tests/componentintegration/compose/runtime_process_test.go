package compose_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func codexSocket(t *testing.T, id string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "peer.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		type object = map[string]any
		for {
			var frame struct {
				ID     json.RawMessage
				Method string
				Params struct{ Cwd string }
			}
			if conn.ReadJSON(&frame) != nil {
				return
			}
			var result object
			switch frame.Method {
			case "initialize":
				result = object{"userAgent": id, "codexHome": dir, "platformFamily": "unix", "platformOs": "linux"}
			case "initialized":
				continue
			case "config/read":
				result = testpeer.CodexConfigReadResult()
			case "thread/start":
				result = object{
					"thread": object{
						"id": id, "sessionId": id, "cliVersion": "0.162.1", "createdAt": 1, "updatedAt": 1,
						"cwd": frame.Params.Cwd, "ephemeral": false, "modelProvider": "test", "preview": "", "projectId": nil,
						"source": "appServer", "status": object{"type": "idle"}, "turns": []any{},
					},
					"approvalPolicy": "never", "approvalsReviewer": "user", "cwd": frame.Params.Cwd,
					"model": "test", "modelProvider": "test", "sandbox": object{"type": "dangerFullAccess"},
				}
			case "thread/unsubscribe":
				result = object{"status": "unsubscribed"}
			default:
				t.Errorf("unexpected request: %s", frame.Method)
				return
			}
			if conn.WriteJSON(object{"id": frame.ID, "result": result}) != nil {
				return
			}
		}
	}))
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return path
}

func TestComposeRuntimeSockets(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	binary := composeCoreExecutable(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\n: > \"$0.launched\"\nexit 1\n"), 0o700))
	issue, ticket := codexSocket(t, "issue"), codexSocket(t, "ticket")
	yaml := composeFixtureConfig("127.0.0.1:0", false, false) + fmt.Sprintf(`  runtimes:
    - {name: codex, type: codex, config: {connect: {url: "unix://%s"}}}
    - {name: worker, type: codex, config: {connect: {url: "unix://%s"}}}
  sessions:
    issue: {runtimeRef: codex}
    ticket:
      templates:
        - {name: coder, runtimeRef: worker, description: Fixture Ticket}
`, issue, ticket)
	process := startComposeProcess(t, binary, dir, yaml, "PATH="+dir)
	startup := process.startup(t)
	token := strings.TrimSpace(readComposeFile(t, composeTokenPath(dir, "admin.token")))
	rpc, err := client.New(startup.MassdEndpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rpc.Close()) })
	config, err := coreserver.LoadComposeConfig(filepath.Join(dir, "stack.yaml"), strings.NewReader(strings.TrimPrefix(yaml, "core:\n")))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for role, ref := range map[string]string{"issue": config.Sessions.Issue.RuntimeRef, "ticket": config.Sessions.Ticket.Templates[0].RuntimeRef} {
		var session resource.Session
		require.NoError(t, rpc.CreateSession(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: "default", Name: role},
			Spec:     resource.SessionSpec{RuntimeRef: ref, SessionSpec: runtime.SessionSpec{Cwd: dir}},
		}, &session))
		require.Equal(t, role, session.Status.SessionID)
		require.Equal(t, ref, session.Spec.RuntimeRef)
	}
	require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, process.wait(t), readComposeFile(t, process.logs))
	require.NoFileExists(t, filepath.Join(dir, "codex.launched"))
	for role, path := range map[string]string{"issue": issue, "ticket": ticket} {
		dialer := websocket.Dialer{HandshakeTimeout: time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}
		conn, response, err := dialer.DialContext(ctx, "ws://localhost/", nil)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		require.NoError(t, conn.WriteJSON(map[string]any{"id": 1, "method": "initialize"}))
		var reply struct{ Result struct{ UserAgent string } }
		require.NoError(t, conn.ReadJSON(&reply))
		require.Equal(t, role, reply.Result.UserAgent)
		require.NoError(t, conn.Close())
	}
}

func TestComposeRuntimeRejections(t *testing.T) {
	for _, tc := range []struct{ raw, field string }{
		{"[{name: abc, type: codex, config: {}}, {name: abc, type: claude, config: {}}]", "runtimes[1].name"},
		{"[{name: bad/name, type: codex, config: {}}]", "runtimes[0].name"},
		{"[{name: codex, type: unknown, config: {}}]", "runtimes[0].type"},
		{"[{name: codex, type: codex, config: {connect: {url: unix://private}, launch: {}}}]", "launch and connect"},
		{"[{name: codex, type: codex, config: {connect: {url: unix://private}}}]", "connect.url"},
		{"[{name: codex, type: codex, config: {launch: {listen: unix://private}}}]", "runtimes[0].config.launch.listen: requires an absolute Unix socket or ws://loopback-IP:port"},
		{"[{name: claude, type: claude, config: {connect: {url: unix:///tmp/private.sock}}}]", "runtimes[0].config.connect: claude does not support connect"},
		{"[{name: worker, type: claude, config: {launch: {dir: private}}}]", "runtimes[0].config.launch.dir: absolute launch directory required"},
		{"[{name: codex, type: codex, config: {launch: {private: true}}}]", "runtimes[0].config"},
		{"[]\n  massd: {endpoint: ws://127.0.0.1:9090/jsonrpc}", "mutually exclusive"},
	} {
		config := composeFixtureConfig("127.0.0.1:0", false, false) + "  runtimes: " + tc.raw + "\n"
		process := startComposeFixture(t, t.TempDir(), config)
		require.Error(t, process.wait(t))
		require.Empty(t, readComposeFile(t, process.stdout))
		logs := readComposeFile(t, process.logs)
		require.Contains(t, logs, tc.field)
		require.NotContains(t, logs, "private")
	}
}

func TestComposeRuntimeRestart(t *testing.T) {
	binary := composeCoreExecutable(t)
	dir := t.TempDir()
	base := composeFixtureConfig("127.0.0.1:0", false, false)
	config := base + `  runtimes:
    - name: worker
      type: codex
      config: {launch: {executable: /opt/codex, contextSampling: disabled}}
`
	start := func(yaml string) (*composeProcess, *client.Client, []resource.Runtime) {
		t.Helper()
		process := startComposeProcess(t, binary, dir, yaml, "PATH="+dir)
		startup := process.startup(t)
		token := strings.TrimSpace(readComposeFile(t, composeTokenPath(dir, "admin.token")))
		rpc, err := client.New(startup.MassdEndpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rpc.Close()) })
		var entries []resource.Runtime
		require.NoError(t, rpc.ListRuntimes(t.Context(), resource.RuntimeQuery{}, &entries))
		return process, rpc, entries
	}
	stop := func(process *composeProcess) {
		t.Helper()
		require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, process.wait(t), readComposeFile(t, process.logs))
	}
	first, _, initial := start(config)
	require.Len(t, initial, 3)
	stop(first)
	second, rpc, restarted := start(config)
	require.ElementsMatch(t, initial, restarted)
	var manual resource.Runtime
	require.NoError(t, rpc.UpdateRuntime(t.Context(), "worker", resource.RuntimeSpec{
		Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": "unix:///tmp/private.sock"}},
	}, &manual))
	stop(second)
	failed := startComposeProcess(t, binary, dir, config, "PATH="+dir)
	require.Error(t, failed.wait(t))
	require.Empty(t, readComposeFile(t, failed.stdout))
	logs := readComposeFile(t, failed.logs)
	require.Contains(t, logs, "runtimes[0].config conflicts")
	require.NotContains(t, logs, "private.sock")
	last, _, remaining := start(base)
	require.Contains(t, remaining, manual)
	stop(last)
}
