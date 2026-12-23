package fixture

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
)

func RPCEndpoint(serverURL string) string {
	if strings.HasPrefix(serverURL, "ws://") || strings.HasPrefix(serverURL, "wss://") {
		return serverURL
	}
	endpoint := "ws" + strings.TrimPrefix(serverURL, "http")
	if !strings.HasSuffix(endpoint, "/jsonrpc") {
		endpoint += "/jsonrpc"
	}
	return endpoint
}

// NewRPCClient binds WebSocket JSON-RPC client cleanup to the current test.
func NewRPCClient(t *testing.T, serverURL, token string, subscriptionQueueCapacity ...int) *client.Client {
	t.Helper()
	queueCapacity := 8
	if len(subscriptionQueueCapacity) > 0 {
		queueCapacity = subscriptionQueueCapacity[0]
	}
	c, err := client.New(RPCEndpoint(serverURL), token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: queueCapacity})
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close RPC client: %v", err)
		}
	})
	return c
}

type RawRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int64           `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func CallRawRPC(t *testing.T, endpoint, token, method string, params json.RawMessage) RawRPCResponse {
	t.Helper()
	return CallRawRPCWithDialer(t, websocket.DefaultDialer, endpoint, token, method, params)
}

func CallRawRPCWithDialer(t *testing.T, dialer *websocket.Dialer, endpoint, token, method string, params json.RawMessage) RawRPCResponse {
	t.Helper()
	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	conn, handshake, err := dialer.DialContext(Context(t), endpoint, headers)
	if handshake != nil {
		_ = handshake.Body.Close()
	}
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": "init", "method": "initialize", "params": map[string]string{"protocolVersion": rpcwire.Version}}))
	var initialized RawRPCResponse
	require.NoError(t, conn.ReadJSON(&initialized))
	require.Nil(t, initialized.Error)
	require.NoError(t, conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": "call", "method": method, "params": params}))
	var response RawRPCResponse
	require.NoError(t, conn.ReadJSON(&response))
	return response
}
