package compose_test

import (
	"context"
	"net"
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
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestTestenvRuntimeSockets(t *testing.T) {
	const (
		issueRuntime  = "testenv-issue"
		ticketRuntime = "worker"
	)
	env := testenv.New(t)
	sentinel := filepath.Join(env.Home, "codex")
	require.NoError(t, os.WriteFile(sentinel, []byte("#!/bin/sh\n: > \"$0.launched\"\nexit 1\n"), 0o700))
	issue, ticket := testpeer.CodexSocket(t, "issue-peer"), testpeer.CodexSocket(t, "ticket-peer")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, env.StartMASS(ctx))
	rpc, err := env.NewRPC()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rpc.Close()) })
	for name, socket := range map[string]string{issueRuntime: issue, ticketRuntime: ticket} {
		config := runtime.Config{"connect": map[string]any{"url": "unix://" + socket}}
		require.NoError(t, rpc.CreateRuntime(ctx, resource.Runtime{
			Metadata: resource.Metadata{Name: name},
			Spec:     resource.RuntimeSpec{Type: "codex", Config: config},
		}, nil))
		var registered resource.Runtime
		require.NoError(t, rpc.GetRuntime(ctx, name, &registered))
		require.Equal(t, "codex", registered.Spec.Type)
		require.Equal(t, config, registered.Spec.Config)
	}
	require.NoError(t, env.StartSupervisor(ctx, "sessions:\n"+
		"  issue: {runtimeRef: "+issueRuntime+"}\n"+
		"  ticket:\n    templates:\n      - {name: coder, runtimeRef: "+ticketRuntime+", description: Fixture Ticket}\n"))
	status, err := env.AwaitCore(ctx, "ready")
	require.NoError(t, err)
	require.Greater(t, status.Core.PID, 1)
	configPath := filepath.Join(env.Root, "core.yaml")
	config, err := coreserver.LoadSupervisorConfig(configPath, strings.NewReader(readComposeFile(t, configPath)),
		env.Endpoint, filepath.Join(env.StateDir, "core"), status.Core.Generation)
	require.NoError(t, err)
	require.Len(t, config.Sessions.Ticket.Templates, 1)
	require.Equal(t, issueRuntime, config.Sessions.Issue.RuntimeRef)
	require.Equal(t, ticketRuntime, config.Sessions.Ticket.Templates[0].RuntimeRef)
	refs := map[string]string{"issue": config.Sessions.Issue.RuntimeRef, "ticket": config.Sessions.Ticket.Templates[0].RuntimeRef}
	for role, ref := range refs {
		var session resource.Session
		require.NoError(t, rpc.CreateSession(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: env.Namespace, Name: role},
			Spec:     resource.SessionSpec{RuntimeRef: ref, SessionSpec: runtime.SessionSpec{Cwd: env.Root}},
		}, &session))
		require.Equal(t, role+"-peer", session.Status.SessionID)
		require.Equal(t, ref, session.Spec.RuntimeRef)
	}
	env.StopSupervisor()
	requireCoreReaped(t, status.Core)
	require.NoFileExists(t, sentinel+".launched")
	for role, path := range map[string]string{"issue": issue, "ticket": ticket} {
		var session resource.Session
		require.NoError(t, rpc.GetSession(ctx, resource.SessionRef{Namespace: env.Namespace, Name: role}, &session))
		require.Equal(t, role+"-peer", session.Status.SessionID)
		require.Equal(t, refs[role], session.Spec.RuntimeRef)
		dialer := websocket.Dialer{HandshakeTimeout: time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}
		conn, response, err := dialer.DialContext(ctx, "ws://localhost/", nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, response.Body.Close())
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		require.NoError(t, conn.WriteJSON(map[string]any{"id": 1, "method": "initialize"}))
		var reply struct{ Result struct{ UserAgent string } }
		require.NoError(t, conn.ReadJSON(&reply))
		require.Equal(t, role+"-peer", reply.Result.UserAgent)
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
