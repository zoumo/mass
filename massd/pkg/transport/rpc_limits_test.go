package transport_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func TestWebSocketConnectionBudget(t *testing.T) {
	server, endpoint := newRPCServer(t, transport.Options{Token: "limits", MaxWebSocketConnections: 1})
	headers := rpcHeaders("limits")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint.URL+rpcwire.WebSocketPath, http.NoBody)
	require.NoError(t, err)
	req.Header = headers
	resp, err := endpoint.Client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	first := dialRPC(t, endpoint, headers)
	peer, err := server.Connect(t.Context(), time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })
	_, resp, err = websocket.DefaultDialer.Dial(rpcURL(endpoint), headers)
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.NotNil(t, resp)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.NoError(t, first.Close())
	require.Eventually(t, func() bool {
		conn, response, dialErr := websocket.DefaultDialer.Dial(rpcURL(endpoint), headers)
		if response != nil {
			_ = response.Body.Close()
		}
		if dialErr != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 3*time.Second, time.Millisecond)
}

func TestWebSocketFragmentedMessageLimit(t *testing.T) {
	const limit = 8192
	_, endpoint := newRPCServer(t, transport.Options{Token: "limits", MaxWebSocketMessageBytes: limit})
	conn := dialRPC(t, endpoint, rpcHeaders("limits"))
	// Exceed the dialer's frame buffer and force continuation frames.
	init := initializeMessage("1", rpcwire.Version)
	message := init + strings.Repeat(" ", limit-len(init))
	sendText(t, conn, message)
	require.Nil(t, readRPC(t, conn).Error)
	sendText(t, conn, message+" ")
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseMessageTooBig), "%v", err)
}

func TestRPCInstanceBudgetDuringSubscription(t *testing.T) {
	fixture := newSubscriptionRPCFixture(t, 8, transport.Options{MaxConcurrentRPCs: 1})
	entered, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	fixture.api.mu.Lock()
	fixture.api.entered = entered
	fixture.api.release = release
	fixture.api.mu.Unlock()

	const params = `{"sessionRef":{"sessionId":"observed"}}`
	first := subscriptionRPCConn(t, fixture)
	sendCall(t, first, "first", "session/subscribe", params)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("subscription did not reach service")
	}
	second := subscriptionRPCConn(t, fixture)
	for _, method := range []string{"session/get", "session/subscribe"} {
		sendCall(t, second, method, method, params)
		response := readRPC(t, second)
		require.NotNil(t, response.Error)
		require.Equal(t, rpcwire.CodeServiceError, response.Error.Code)
		var operation transport.Error
		require.NoError(t, json.Unmarshal(response.Error.Data, &operation))
		require.Equal(t, "unavailable", operation.Code)
		require.Equal(t, "rpc_concurrency_limit", operation.Reason)
	}
	sendCall(t, second, "cancel", "session/cancel", params)
	require.Nil(t, readRPC(t, second).Error)
	require.Equal(t, 1, fixture.api.cancelCount())
	sendCall(t, second, "unsubscribe", "session/unsubscribe", `{"subscriptionId":"1"}`)
	require.Nil(t, readRPC(t, second).Error)

	unblock()
	require.Nil(t, readRPC(t, first).Error)
	// The first observation stays open while the second retries.
	for attempt := 0; ; attempt++ {
		sendCall(t, second, strconv.Itoa(attempt), "session/subscribe", params)
		response := readRPC(t, second)
		if response.Error == nil {
			break
		}
		require.Less(t, attempt, 100, "%s", response.Error.Data)
		require.Contains(t, string(response.Error.Data), "rpc_concurrency_limit")
		time.Sleep(time.Millisecond)
	}
}
