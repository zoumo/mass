package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func newRPCTransport(t *testing.T) *httptest.Server {
	t.Helper()
	server, err := transport.New(nil, withTestWriteTimeout(transport.Options{Token: "test-token", ServerVersion: "test-version"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		server.Shutdown()
		httpServer.Close()
	})
	return httpServer
}

func websocketURL(server *httptest.Server) string {
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
}

func newTestClient(t *testing.T, url, token string) *client.Client {
	t.Helper()
	wsClient, err := client.New(url, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	return wsClient
}

func withTestWriteTimeout(opts transport.Options) transport.Options {
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = time.Second
	}
	return opts
}

type initialized struct {
	ProtocolVersion string `json:"protocolVersion"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

func TestClientInitialize(t *testing.T) {
	httpServer := newRPCTransport(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	var result initialized
	require.NoError(t, wsClient.Initialize(t.Context(), &client.ClientInfo{Name: "test", Version: "1"}, &result))
	require.Equal(t, "4", result.ProtocolVersion)
	require.Equal(t, rpcwire.ServerName, result.ServerInfo.Name)
	require.Equal(t, "test-version", result.ServerInfo.Version)

	err := wsClient.Initialize(t.Context(), nil, nil)
	var rpcErr *rpcwire.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, rpcwire.CodeProtocolState, rpcErr.Code)
	var data rpcwire.ProtocolErrorData
	require.NoError(t, json.Unmarshal(rpcErr.Data, &data))
	require.Equal(t, "already_initialized", data.Reason)
}

func TestClientTraceContextWithoutAdvertisement(t *testing.T) {
	requests := make(chan map[string]json.RawMessage, 1)
	httpServer := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
		var request map[string]json.RawMessage
		if err := conn.ReadJSON(&request); err != nil {
			return
		}
		requests <- request
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"0","result":{"protocolVersion":"`+rpcwire.Version+`","serverInfo":{"name":"mass","version":"test"}}}`))
	})
	c := newTestClient(t, websocketURL(httpServer), "")
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx = (propagation.TraceContext{}).Extract(ctx, propagation.MapCarrier{
		"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b9c7c989f97918e1-01",
	})
	require.NoError(t, c.Initialize(ctx, nil, nil))
	require.NotContains(t, <-requests, "meta")
}

func TestClientRequiresAssemblyOptions(t *testing.T) {
	_, err := client.New("ws://127.0.0.1:1/jsonrpc", "test-token", client.Options{SubscriptionQueueCapacity: 1})
	require.ErrorContains(t, err, "write timeout")
	_, err = client.New("ws://127.0.0.1:1/jsonrpc", "test-token", client.Options{WriteTimeout: time.Second})
	require.ErrorContains(t, err, "queue capacity")
}

func TestClientLazyAndAuthentication(t *testing.T) {
	httpServer := newRPCTransport(t)
	lazy := newTestClient(t, "ws://127.0.0.1:1/jsonrpc", "test-token")
	t.Cleanup(func() { _ = lazy.Close() })

	unauthorized := newTestClient(t, websocketURL(httpServer), "wrong-token")
	t.Cleanup(func() { _ = unauthorized.Close() })
	err := unauthorized.Initialize(t.Context(), nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "401")
}

func TestClientRejectsInvalidClientInfo(t *testing.T) {
	wsClient := newTestClient(t, "ws://127.0.0.1:1/jsonrpc", "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })
	err := wsClient.Initialize(t.Context(), &client.ClientInfo{Name: "test"}, nil)
	require.Error(t, err)
}

func TestClientCancellationAndCloseWakeWaiter(t *testing.T) {
	httpServer := newHangingWebSocketServer(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, wsClient.Initialize(ctx, nil, nil), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)

	waiting := make(chan error, 1)
	go func() {
		waiting <- wsClient.Initialize(context.Background(), nil, nil)
	}()
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, wsClient.Close())
	select {
	case err := <-waiting:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not wake the pending call")
	}
	require.NoError(t, wsClient.Close())
	require.Error(t, wsClient.Initialize(t.Context(), nil, nil))
}

func TestClientRejectsMalformedServerMessage(t *testing.T) {
	httpServer := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`[{"jsonrpc":"2.0","id":"a","result":null}]`))
	})
	wsClient := newTestClient(t, websocketURL(httpServer), "")
	t.Cleanup(func() { _ = wsClient.Close() })

	err := wsClient.Initialize(t.Context(), nil, nil)
	var profileErr *rpcwire.ProfileError
	require.ErrorAs(t, err, &profileErr)
	require.Equal(t, int64(-32600), profileErr.Code)
}

func TestClientRejectsV3InitializeResult(t *testing.T) {
	peerRead := make(chan error, 1)
	httpServer := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
		if _, _, err := conn.ReadMessage(); err != nil {
			peerRead <- err
			return
		}
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			peerRead <- err
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"0","result":{"protocolVersion":"3","serverInfo":{"name":"mass","version":"x"}}}`)); err != nil {
			peerRead <- err
			return
		}
		_, _, err := conn.ReadMessage()
		peerRead <- err
	})
	wsClient := newTestClient(t, websocketURL(httpServer), "")
	t.Cleanup(func() { _ = wsClient.Close() })

	err := wsClient.Initialize(t.Context(), nil, nil)
	require.ErrorContains(t, err, `unsupported MASS protocol version "3" (expected "4")`)
	err = <-peerRead
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "%v", err)
}

func newHangingWebSocketServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newFakeWebSocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
}

func newFakeWebSocketServer(t *testing.T, handle func(*websocket.Conn)) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/jsonrpc") {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handle(conn)
	}))
	t.Cleanup(server.Close)
	return server
}
