//go:build darwin || linux

package client_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestUnixSocketWebSocket(t *testing.T) {
	base, err := filepath.EvalSymlinks("/tmp")
	require.NoError(t, err)
	t.Setenv("GOTMPDIR", base)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, "massd.sock")
	listener, err := unixsocket.Listen(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	broadcast, err := events.NewBroadcast("demo", "observed", "observed", 64)
	require.NoError(t, err)
	t.Cleanup(func() { _ = broadcast.Close() })
	api := &clientSubscriptionAPI{broadcast: broadcast}
	const token = "unix-fixture-token"
	server, err := transport.New(api, transport.Options{
		Token: token, WriteTimeout: time.Second, AllowedOrigins: []string{"https://allowed.example"},
	})
	require.NoError(t, err)
	httpServer := httptest.NewUnstartedServer(server)
	require.NoError(t, httpServer.Listener.Close())
	httpServer.Listener = listener
	httpServer.Start()
	t.Cleanup(func() {
		server.Shutdown()
		httpServer.Close()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const endpoint = "ws://mass.invalid"
	options := client.Options{SocketPath: path, WriteTimeout: time.Second, SubscriptionQueueCapacity: 8}
	_, err = client.New(endpoint, "", options)
	require.ErrorContains(t, err, "Bearer token")
	rejected, err := client.New(endpoint, "wrong-token", options)
	require.NoError(t, err)
	defer rejected.Close()
	require.ErrorContains(t, rejected.Initialize(ctx, nil, nil), "401 Unauthorized")

	raw := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return unixsocket.DialContext(ctx, path)
	}}
	for _, test := range []struct {
		name, token, origin string
		status              int
	}{
		{name: "no bearer", status: http.StatusUnauthorized},
		{name: "foreign origin", token: token, origin: "https://denied.example", status: http.StatusForbidden},
		{name: "allowed origin", token: token, origin: "https://allowed.example", status: http.StatusSwitchingProtocols},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := http.Header{}
			if test.token != "" {
				headers.Set("Authorization", "Bearer "+test.token)
			}
			if test.origin != "" {
				headers.Set("Origin", test.origin)
			}
			conn, response, err := raw.DialContext(ctx, endpoint+rpcwire.WebSocketPath, headers)
			require.NotNil(t, response)
			defer response.Body.Close()
			require.Equal(t, test.status, response.StatusCode)
			if test.status == http.StatusSwitchingProtocols {
				require.NoError(t, err)
				defer conn.Close()
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"before","method":"session/get","params":{"session":{"sessionId":"observed"}}}`)))
				var reply struct{ Error *rpcwire.RPCError }
				require.NoError(t, conn.ReadJSON(&reply))
				require.NotNil(t, reply.Error)
				require.Equal(t, rpcwire.CodeProtocolState, reply.Error.Code)
				require.Contains(t, string(reply.Error.Data), "not_initialized")
				initialize := rpcwire.InitializeParams{ProtocolVersion: "999"}
				params, err := json.Marshal(initialize)
				require.NoError(t, err)
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"unsupported","method":"initialize","params":`+string(params)+`}`)))
				reply.Error = nil
				require.NoError(t, conn.ReadJSON(&reply))
				require.NotNil(t, reply.Error)
				require.Equal(t, rpcwire.CodeProtocolState, reply.Error.Code)
				require.Contains(t, string(reply.Error.Data), "unsupported_protocol_version")
			} else {
				require.Error(t, err)
			}
		})
	}

	peer, err := client.New(endpoint, token, options)
	require.NoError(t, err)
	defer peer.Close()
	var init initialized
	require.NoError(t, peer.Initialize(ctx, nil, &init))
	require.Equal(t, rpcwire.Version, init.ProtocolVersion)
	ref := resource.SessionRef{NativeID: "observed"}
	first, err := peer.Subscribe(ctx, ref)
	require.NoError(t, err)
	second, err := peer.Subscribe(ctx, ref)
	require.NoError(t, err)
	event := clientSubscriptionEvent(t, "both")
	require.NoError(t, broadcast.Publish(event))
	require.Equal(t, event.EventID, nextClientSubscription(t, first).EventID)
	require.Equal(t, event.EventID, nextClientSubscription(t, second).EventID)

	require.NoError(t, first.Close())
	event = clientSubscriptionEvent(t, "remaining observer")
	require.NoError(t, broadcast.Publish(event))
	require.Equal(t, event.EventID, nextClientSubscription(t, second).EventID)
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(peer.GetSessionV7(ctx, ref)))
	require.Equal(t, ref.NativeID, session.Status.Agent.SessionID)
	require.Zero(t, api.cancelCount())

	server.Shutdown()
	_, err = second.Next(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, io.EOF)
	require.Error(t, rpcfixture.SaveResult(&session)(peer.GetSessionV7(ctx, ref)))
}

func TestUnixSocketDoesNotFallBackToTCP(t *testing.T) {
	tcp := newRPCTransport(t)
	peer, err := client.New(websocketURL(tcp), "test-token", client.Options{
		SocketPath: "/dev/null/massd.sock", WriteTimeout: time.Second, SubscriptionQueueCapacity: 8,
	})
	require.NoError(t, err)
	defer peer.Close()
	require.ErrorContains(t, peer.Initialize(t.Context(), nil, nil), "untrusted socket directory")
}
