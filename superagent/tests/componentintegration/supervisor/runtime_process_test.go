package supervisor_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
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
	config, err := coreserver.LoadSupervisorConfig(configPath, strings.NewReader(readFixtureFile(t, configPath)),
		env.Endpoint, filepath.Join(env.StateDir, "core"), status.Core.Generation)
	require.NoError(t, err)
	require.Len(t, config.Sessions.Ticket.Templates, 1)
	require.Equal(t, issueRuntime, config.Sessions.Issue.RuntimeRef)
	require.Equal(t, ticketRuntime, config.Sessions.Ticket.Templates[0].RuntimeRef)
	refs := map[string]string{"issue": config.Sessions.Issue.RuntimeRef, "ticket": config.Sessions.Ticket.Templates[0].RuntimeRef}
	publicIDs := make(map[string]string, len(refs))
	for role, ref := range refs {
		var session rpcwire.SessionV7
		require.NoError(t, rpcfixture.SaveResult(&session)(rpc.CreateSessionV7(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: env.Namespace, Name: role},
			Spec:     resource.SessionSpec{RuntimeRef: ref, SessionSpec: runtime.SessionSpec{Cwd: env.Root}},
		})))
		require.Equal(t, role+"-peer", session.Status.Agent.SessionID)
		require.Equal(t, env.Namespace+"/"+role, session.Metadata.Namespace+"/"+session.Metadata.Name)
		publicIDs[role] = session.Status.Agent.SessionID
		require.Equal(t, ref, session.Spec.RuntimeRef.Name)
	}
	env.StopSupervisor()
	requireCoreReaped(t, status.Core)
	require.NoFileExists(t, sentinel+".launched")
	for role, path := range map[string]string{"issue": issue, "ticket": ticket} {
		var session rpcwire.SessionV7
		require.NoError(t, rpcfixture.SaveResult(&session)(rpc.GetSessionV7(ctx, resource.SessionRef{Namespace: env.Namespace, Name: role})))
		require.Equal(t, publicIDs[role], session.Status.Agent.SessionID)
		require.Equal(t, role+"-peer", session.Status.Agent.SessionID)
		require.Equal(t, refs[role], session.Spec.RuntimeRef.Name)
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
