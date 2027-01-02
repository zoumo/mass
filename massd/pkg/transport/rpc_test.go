package transport_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
)

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func newRPCServer(t *testing.T, opts transport.Options) (*transport.Server, *httptest.Server) {
	t.Helper()
	if opts.Token == "" {
		opts.Token = "test-token"
	}
	opts = withTestWriteTimeout(opts)
	server, err := transport.New(nil, opts)
	require.NoError(t, err)
	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		server.Shutdown()
		httpServer.Close()
	})
	return server, httpServer
}

func TestRPCRequiresAssemblyWriteTimeout(t *testing.T) {
	_, err := transport.New(nil, transport.Options{Token: "test-token"})
	require.Error(t, err)
}

func withTestWriteTimeout(opts transport.Options) transport.Options {
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = time.Second
	}
	return opts
}

func rpcHeaders(token string, origin ...string) http.Header {
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+token)
	if len(origin) > 0 {
		headers.Set("Origin", origin[0])
	}
	return headers
}

func rpcURL(httpServer *httptest.Server) string {
	return "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/jsonrpc"
}

func dialRPC(t *testing.T, httpServer *httptest.Server, headers http.Header) *websocket.Conn {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(rpcURL(httpServer), headers)
	if response != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func sendText(t *testing.T, conn *websocket.Conn, message string) {
	t.Helper()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(message)))
}

func readRPC(t *testing.T, conn *websocket.Conn) rpcResponse {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	messageType, data, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, messageType)
	var response rpcResponse
	require.NoError(t, json.Unmarshal(data, &response))
	require.Equal(t, rpcwire.EnvelopeVersion, response.JSONRPC)
	return response
}

func requireRPCError(t *testing.T, response rpcResponse, code int64, id, reason string) {
	t.Helper()
	require.NotNil(t, response.Error)
	require.Equal(t, code, response.Error.Code)
	require.Equal(t, id, string(response.ID))
	require.Empty(t, response.Result)
	if reason != "" {
		var data rpcwire.ProtocolErrorData
		require.NoError(t, json.Unmarshal(response.Error.Data, &data))
		require.Equal(t, reason, data.Reason)
	}
}

func initializeMessage(id, version string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"initialize","params":{"protocolVersion":"` + version + `"}}`
}

func TestRPCAuthenticationAndOrigin(t *testing.T) {
	_, httpServer := newRPCServer(t, transport.Options{
		Token:          "test-token",
		AllowedOrigins: []string{"https://allowed.example"},
	})

	response, err := get(t, httpServer.URL+"/jsonrpc")
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, http.StatusUnauthorized, response.StatusCode)

	for _, headers := range []http.Header{rpcHeaders("wrong-token"), rpcHeaders("test-token", "https://denied.example")} {
		conn, handshake, dialErr := websocket.DefaultDialer.Dial(rpcURL(httpServer), headers)
		if conn != nil {
			_ = conn.Close()
		}
		if handshake != nil {
			_ = handshake.Body.Close()
		}
		require.Error(t, dialErr)
		require.NotNil(t, handshake)
		if strings.Contains(headers.Get("Origin"), "denied") {
			require.Equal(t, http.StatusForbidden, handshake.StatusCode)
		} else {
			require.Equal(t, http.StatusUnauthorized, handshake.StatusCode)
		}
	}

	conn := dialRPC(t, httpServer, rpcHeaders("test-token", "https://allowed.example"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
}

func TestHealthProbesAndRetiredBusinessRoutes(t *testing.T) {
	_, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
	request := func(method, path string, authenticated bool) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, httpServer.URL+path, http.NoBody)
		require.NoError(t, err)
		if authenticated {
			req.Header.Set("Authorization", "Bearer test-token")
		}
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}

	for path, status := range map[string]string{"/livez": "alive", "/readyz": "ready"} {
		response := request(http.MethodGet, path, false) //nolint:bodyclose // The helper registers body cleanup.
		require.Equal(t, http.StatusOK, response.StatusCode)
		var body map[string]string
		require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
		require.Equal(t, status, body["status"])
		require.Equal(t, "no-store", response.Header.Get("Cache-Control"))

		response = request(http.MethodPost, path, false) //nolint:bodyclose // The helper registers body cleanup.
		require.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
		require.Equal(t, http.MethodGet, response.Header.Get("Allow"))
	}
	response := request(http.MethodPost, "/jsonrpc", true) //nolint:bodyclose // The helper registers body cleanup.
	require.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
	require.Equal(t, http.MethodGet, response.Header.Get("Allow"))

	for _, path := range []string{
		"/rpc",
		"/apis/v1/runtimes",
		"/apis/v1/sessions/YS9i",
		"/apis/v1/namespaces/demo/sessions/task/events/stream",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			response := request(method, path, true) //nolint:bodyclose // The helper registers body cleanup.
			require.Equal(t, http.StatusNotFound, response.StatusCode)
			var body struct {
				Code   string `json:"code"`
				Reason string `json:"reason"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
			require.Equal(t, "not_found", body.Code)
			require.Equal(t, "route_not_found", body.Reason)
		}
	}
}

func TestRPCInitializeLifecycle(t *testing.T) {
	_, httpServer := newRPCServer(t, transport.Options{Token: "test-token", ServerVersion: "test-version"})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))

	sendText(t, conn, `{"jsonrpc":"2.0","id":"before","method":"runtime/get","params":{"runtimeRef":"agent"}}`)
	requireRPCError(t, readRPC(t, conn), rpcwire.CodeProtocolState, `"before"`, "not_initialized")

	sendText(t, conn, `{"jsonrpc":"2.0","id":"bad","method":"initialize","params":{}}`)
	requireRPCError(t, readRPC(t, conn), -32602, `"bad"`, "")

	sendText(t, conn, `{"jsonrpc":"2.0","id":"bad-info","method":"initialize","params":{"protocolVersion":"`+rpcwire.Version+`","clientInfo":{"name":"test"}}}`)
	requireRPCError(t, readRPC(t, conn), -32602, `"bad-info"`, "")

	sendText(t, conn, `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"`+rpcwire.Version+`","clientInfo":{"name":"test","version":"1"}}}`)
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	require.Equal(t, `"init"`, string(response.ID))
	var initialized rpcwire.Initialized
	require.NoError(t, json.Unmarshal(response.Result, &initialized))
	require.Equal(t, rpcwire.Version, initialized.ProtocolVersion)
	require.Equal(t, rpcwire.ServerName, initialized.ServerInfo.Name)
	require.Equal(t, "test-version", initialized.ServerInfo.Version)

	sendText(t, conn, initializeMessage(`"again"`, rpcwire.Version))
	requireRPCError(t, readRPC(t, conn), rpcwire.CodeProtocolState, `"again"`, "already_initialized")

	sendText(t, conn, `{"jsonrpc":"2.0","id":"unknown","method":"runtime.missing"}`)
	requireRPCError(t, readRPC(t, conn), -32601, `"unknown"`, "")

	sendText(t, conn, `{"jsonrpc":"2.0","method":"initialize"}`)
	sendText(t, conn, `{"jsonrpc":"2.0","id":"plain","method":"unknown"}`)
	requireRPCError(t, readRPC(t, conn), -32601, `"plain"`, "")
}

func TestRPCEmptyStringRequestIDIsAcceptedAndEchoed(t *testing.T) {
	_, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))

	sendText(t, conn, initializeMessage(`""`, rpcwire.Version))
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	require.Equal(t, `""`, string(response.ID))
	require.Contains(t, string(response.Result), `"protocolVersion":"`+rpcwire.Version+`"`)
}

func TestRPCDrainDoesNotWaitForUntouchedConnection(t *testing.T) {
	server, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started := time.Now()
	require.NoError(t, server.DrainAndClose(ctx))
	require.Less(t, time.Since(started), time.Second)
}

func TestInProcessRPCReadsWhilePeerPausesResponses(t *testing.T) {
	const unknown = `{"jsonrpc":"2.0","id":"next","method":"unknown"}`
	for _, test := range []struct {
		name, first string
		firstCode   int64
		nextCode    int64
		nextReason  string
		needsInit   bool
	}{
		{name: "initialize", first: initializeMessage(`"first"`, rpcwire.Version), nextCode: -32601},
		{name: "before initialize", first: `{"jsonrpc":"2.0","id":"first","method":"unknown"}`, firstCode: rpcwire.CodeProtocolState, nextCode: rpcwire.CodeProtocolState, nextReason: "not_initialized"},
		{name: "method error", first: `{"jsonrpc":"2.0","id":"first","method":"unknown"}`, firstCode: -32601, nextCode: -32601, needsInit: true},
		{name: "envelope error", first: `{"jsonrpc":"1.0","id":"first","method":"unknown"}`, firstCode: -32600, nextCode: -32601, needsInit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, err := transport.New(nil, transport.Options{WriteTimeout: 2 * time.Second})
			require.NoError(t, err)
			t.Cleanup(server.Shutdown)
			peer, err := server.Connect(t.Context(), 250*time.Millisecond)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, peer.Close()) })
			if test.needsInit {
				require.NoError(t, peer.WriteObject(json.RawMessage(initializeMessage(`"init"`, rpcwire.Version))))
				var initialized rpcResponse
				require.NoError(t, peer.ReadObject(&initialized))
				require.Nil(t, initialized.Error)
			}
			require.NoError(t, peer.WriteObject(json.RawMessage(test.first)))
			require.NoError(t, peer.WriteObject(json.RawMessage(unknown)), "the reader must receive a second request before the peer reads the first response")
			var first, second rpcResponse
			require.NoError(t, peer.ReadObject(&first))
			require.NoError(t, peer.ReadObject(&second))
			if test.firstCode == 0 {
				require.Equal(t, `"first"`, string(first.ID))
				require.Nil(t, first.Error)
			} else {
				requireRPCError(t, first, test.firstCode, `"first"`, "")
			}
			requireRPCError(t, second, test.nextCode, `"next"`, test.nextReason)
		})
	}
}

func TestInProcessRPCDuplicatePendingReplyClosesConnection(t *testing.T) {
	server, err := transport.New(nil, transport.Options{WriteTimeout: 2 * time.Second})
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)
	peer, err := server.Connect(t.Context(), 250*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	message := json.RawMessage(initializeMessage(`"same"`, rpcwire.Version))
	require.NoError(t, peer.WriteObject(message))
	require.NoError(t, peer.WriteObject(message))
	// The server handles the duplicate in read order. A third write cannot
	// complete as there is no longer a reader for it.
	require.ErrorIs(t, peer.WriteObject(message), io.ErrClosedPipe)
	var response rpcResponse
	require.ErrorIs(t, peer.ReadObject(&response), io.EOF)
}

func TestInProcessRPCDrainWritesQueuedReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := transport.New(nil, transport.Options{WriteTimeout: time.Second})
		require.NoError(t, err)
		t.Cleanup(server.Shutdown)
		peer, err := server.Connect(t.Context(), time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, peer.Close()) })

		require.NoError(t, peer.WriteObject(json.RawMessage(initializeMessage(`"init"`, rpcwire.Version))))
		require.NoError(t, peer.WriteObject(json.RawMessage(`{"jsonrpc":"2.0","id":"queued","method":"unknown"}`)))
		// With no peer reader, the writer is blocked on initialize and the
		// method-not-found reply is queued behind it.
		synctest.Wait()
		drained := make(chan error, 1)
		go func() { drained <- server.DrainAndClose(t.Context()) }()
		synctest.Wait()
		require.False(t, server.Ready())

		var init, queued rpcResponse
		require.NoError(t, peer.ReadObject(&init))
		require.Equal(t, `"init"`, string(init.ID))
		require.Nil(t, init.Error)
		synctest.Wait() // Only the queued reply can still hold the connection open.
		require.NoError(t, peer.ReadObject(&queued))
		requireRPCError(t, queued, -32601, `"queued"`, "")
		require.NoError(t, <-drained)
		require.ErrorIs(t, peer.ReadObject(&queued), io.EOF)
	})
}

func TestInProcessRPCStalledRepliesDrainAfterWriteTimeout(t *testing.T) {
	server, err := transport.New(nil, transport.Options{WriteTimeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)
	peer, err := server.Connect(t.Context(), time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	require.NoError(t, peer.WriteObject(json.RawMessage(initializeMessage(`"init"`, rpcwire.Version))))
	require.NoError(t, peer.WriteObject(json.RawMessage(`{"jsonrpc":"2.0","id":"next","method":"unknown"}`)))
	// Receiving this notification proves the previous request was admitted.
	require.NoError(t, peer.WriteObject(json.RawMessage(`{"jsonrpc":"2.0","method":"ignored"}`)))

	var response rpcResponse
	healthy, err := server.Connect(t.Context(), time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, healthy.Close()) })
	require.NoError(t, healthy.WriteObject(json.RawMessage(initializeMessage(`"healthy"`, rpcwire.Version))))
	require.NoError(t, healthy.ReadObject(&response))
	require.Equal(t, `"healthy"`, string(response.ID))
	require.Nil(t, response.Error)

	draining, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, server.DrainAndClose(draining))
	require.ErrorIs(t, peer.ReadObject(&response), io.EOF)
}

func TestRPCCloseExternalAdmission(t *testing.T) {
	server, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
	ws := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, ws, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, ws).Error)

	server.CloseExternalAdmission()
	closed, handshake, err := websocket.DefaultDialer.DialContext(t.Context(), rpcURL(httpServer), rpcHeaders("test-token"))
	if closed != nil {
		t.Cleanup(func() { _ = closed.Close() })
	}
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.NotNil(t, handshake)
	defer handshake.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, handshake.StatusCode)
	probe, err := get(t, httpServer.URL+"/readyz")
	require.NoError(t, err)
	defer probe.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, probe.StatusCode)
	sendText(t, ws, `{"jsonrpc":"2.0","id":"external","method":"runtime/list"}`)
	requireRPCError(t, readRPC(t, ws), rpcwire.CodeServiceError, `"external"`, "not_ready")

	internal, err := server.Connect(t.Context(), time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, internal.Close()) })
	require.NoError(t, internal.WriteObject(json.RawMessage(initializeMessage(`"internal"`, rpcwire.Version))))
	var response rpcResponse
	require.NoError(t, internal.ReadObject(&response))
	require.Nil(t, response.Error)
	require.Equal(t, `"internal"`, string(response.ID))
}

func TestRPCV5InitializeClosesConnectionWithoutBusiness(t *testing.T) {
	fixture := newSessionRPCFixture(t)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))

	sendText(t, conn, initializeMessage(`"init"`, "5"))
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"write","method":"session/create","params":{"input":{"metadata":{"namespace":"demo","name":"review"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}}`))
	requireRPCError(t, readRPC(t, conn), rpcwire.CodeProtocolState, `"init"`, "unsupported_protocol_version")
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "%v", err)
	fixture.driver.mu.Lock()
	require.Zero(t, fixture.driver.plainOpens)
	require.Zero(t, fixture.driver.prompts)
	fixture.driver.mu.Unlock()
}

func TestRPCStrictEnvelopeErrors(t *testing.T) {
	tests := []struct {
		name    string
		message string
		code    int64
		id      string
	}{
		{name: "malformed JSON", message: `{"jsonrpc":`, code: -32700, id: "null"},
		{name: "batch", message: `[{"jsonrpc":"2.0","id":"a","method":"initialize"}]`, code: -32600, id: "null"},
		{name: "duplicate key", message: `{"jsonrpc":"2.0","id":"a","id":"b","method":"initialize"}`, code: -32600, id: "null"},
		{name: "wrong envelope version", message: `{"jsonrpc":"1.0","id":"a","method":"initialize"}`, code: -32600, id: `"a"`},
		{name: "null id", message: `{"jsonrpc":"2.0","id":null,"method":"initialize"}`, code: -32600, id: "null"},
		{name: "negative id", message: `{"jsonrpc":"2.0","id":-1,"method":"initialize"}`, code: -32600, id: "null"},
		{name: "fraction id", message: `{"jsonrpc":"2.0","id":1.5,"method":"initialize"}`, code: -32600, id: "null"},
		{name: "unsafe id", message: `{"jsonrpc":"2.0","id":9007199254740992,"method":"initialize"}`, code: -32600, id: "null"},
		{name: "positional params", message: `{"jsonrpc":"2.0","id":"a","method":"initialize","params":[]}`, code: -32602, id: `"a"`},
		{name: "null params", message: `{"jsonrpc":"2.0","id":"a","method":"initialize","params":null}`, code: -32602, id: `"a"`},
		{name: "extra field", message: `{"jsonrpc":"2.0","id":"a","method":"initialize","extra":true}`, code: -32600, id: `"a"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
			conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
			sendText(t, conn, test.message)
			requireRPCError(t, readRPC(t, conn), test.code, test.id, "")
		})
	}
}

func TestRPCStringAndNumericIDs(t *testing.T) {
	for _, id := range []string{`"string-id"`, `0`, `9007199254740991`} {
		t.Run(id, func(t *testing.T) {
			_, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
			conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
			sendText(t, conn, initializeMessage(id, rpcwire.Version))
			response := readRPC(t, conn)
			require.Nil(t, response.Error)
			require.Equal(t, id, string(response.ID))
		})
	}
}

func TestRPCNotificationHasNoEffect(t *testing.T) {
	_, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))

	sendText(t, conn, `{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"`+rpcwire.Version+`"}}`)
	sendText(t, conn, `{"jsonrpc":"2.0","id":"next","method":"runtime/get"}`)
	requireRPCError(t, readRPC(t, conn), rpcwire.CodeProtocolState, `"next"`, "not_initialized")
}

func TestRPCRejectsBinaryAndInvalidUTF8(t *testing.T) {
	for _, test := range []struct {
		name        string
		messageType int
		message     []byte
		closeCode   int
	}{
		{name: "binary", messageType: websocket.BinaryMessage, message: []byte(`{}`), closeCode: websocket.CloseUnsupportedData},
		{name: "invalid UTF-8", messageType: websocket.TextMessage, message: []byte{0xff}, closeCode: websocket.CloseInvalidFramePayloadData},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
			conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
			require.NoError(t, conn.WriteMessage(test.messageType, test.message))
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			_, _, err := conn.ReadMessage()
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			require.Equal(t, test.closeCode, closeErr.Code)
		})
	}
}

func TestRPCShutdownClosesConnectionsAndAdmission(t *testing.T) {
	server, httpServer := newRPCServer(t, transport.Options{Token: "test-token"})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	server.Shutdown()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)

	response, err := get(t, httpServer.URL+"/livez")
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	response, err = get(t, httpServer.URL+"/readyz")
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)

	handshakeConn, handshake, dialErr := websocket.DefaultDialer.Dial(rpcURL(httpServer), rpcHeaders("test-token"))
	if handshakeConn != nil {
		_ = handshakeConn.Close()
	}
	if handshake != nil {
		_ = handshake.Body.Close()
	}
	require.Error(t, dialErr)
	require.NotNil(t, handshake)
	require.Equal(t, http.StatusServiceUnavailable, handshake.StatusCode)
}

func TestRPCWriteDeadlineClosesConnection(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	_, httpServer := newRPCServer(t, transport.Options{
		Token: "test-token", WriteTimeout: time.Nanosecond, TracerProvider: provider,
	})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)
	require.Eventually(t, func() bool { return len(recorder.Ended()) == 1 }, time.Second, time.Millisecond)
	span := recorder.Ended()[0]
	require.Equal(t, "initialize", span.Name())
	require.Equal(t, codes.Error, span.Status().Code)
	require.Contains(t, span.Attributes(), attribute.String("outcome", "success"))
	require.Contains(t, span.Attributes(), attribute.String("mass.rpc.response.outcome", "response_write_failed"))
}

type promptTraceAPI struct {
	transport.API
}

func (promptTraceAPI) SendPromptV7(_ context.Context, _ resource.SessionRef, input runtime.PromptInput, _ *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{InputID: input.InputID, Submission: "accepted", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}, nil
}

func TestRPCTraceContext(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	endpoint, err := transport.New(promptTraceAPI{}, transport.Options{
		Token: "test-token", WriteTimeout: time.Second, TracerProvider: provider,
	})
	require.NoError(t, err)
	httpServer := httptest.NewServer(endpoint)
	t.Cleanup(httpServer.Close)
	t.Cleanup(endpoint.Shutdown)
	c, err := client.New(rpcURL(httpServer), "test-token", client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 8,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, c.Initialize(ctx, nil, nil))

	recordedPrompts := func() []sdktrace.ReadOnlySpan {
		var spans []sdktrace.ReadOnlySpan
		for _, span := range recorder.Ended() {
			if span.Name() == "session/prompt" {
				spans = append(spans, span)
			}
		}
		return spans
	}
	call := func(ctx context.Context, count int) sdktrace.ReadOnlySpan {
		t.Helper()
		receipt, err := c.SendPromptV7(ctx, resource.SessionRef{NativeID: "native"},
			(runtime.PromptInput{Content: []events.ContentBlock{events.Text("prompt")}}).WithID(), nil)
		require.NoError(t, err)
		require.Equal(t, "accepted", receipt.Submission)
		require.Eventually(t, func() bool { return len(recordedPrompts()) == count }, time.Second, time.Millisecond)
		return recordedPrompts()[count-1]
	}
	first, firstSpan := provider.Tracer("superagent.test").Start(ctx, "first")
	defer firstSpan.End()
	server := call(first, 1)
	require.Equal(t, trace.SpanKindServer, server.SpanKind())
	require.Equal(t, firstSpan.SpanContext().TraceID(), server.SpanContext().TraceID())
	require.Equal(t, firstSpan.SpanContext().SpanID(), server.Parent().SpanID())
	require.True(t, server.Parent().IsRemote())

	plain := call(ctx, 2)
	require.False(t, plain.Parent().IsValid())
	require.NotEqual(t, firstSpan.SpanContext().TraceID(), plain.SpanContext().TraceID())

	second, secondSpan := provider.Tracer("superagent.test").Start(ctx, "second")
	defer secondSpan.End()
	server = call(second, 3)
	require.Equal(t, secondSpan.SpanContext().TraceID(), server.SpanContext().TraceID())
	require.Equal(t, secondSpan.SpanContext().SpanID(), server.Parent().SpanID())

	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	for i, meta := range []string{
		`["not an object"]`,
		`{"traceparent":123}`,
		`{"traceparent":"invalid"}`,
		`{"traceparent":"00-0af7651916cd43dd8448eb211c80319c-b9c7c989f97918e1-01","oversized":"` + strings.Repeat("x", 1024) + `"}`,
		`{"traceparent":"00-0af7651916cd43dd8448eb211c80319c-b9c7c989f97918e1-01","tracestate":"vendor=untrusted","baggage":"ignored=value"}`,
	} {
		sendText(t, conn, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionRef":{"sessionId":"native"},"content":[{"type":"text","text":"prompt"}]},"meta":%s}`, i, meta))
		require.Nil(t, readRPC(t, conn).Error)
		count := 4 + i
		require.Eventually(t, func() bool { return len(recordedPrompts()) == count }, time.Second, time.Millisecond)
		parent := recordedPrompts()[count-1].Parent()
		if i < 4 {
			require.False(t, parent.IsValid(), "meta %s", meta)
		} else {
			require.True(t, parent.IsRemote())
			require.Equal(t, "0af7651916cd43dd8448eb211c80319c", parent.TraceID().String())
			require.Equal(t, "b9c7c989f97918e1", parent.SpanID().String())
			require.Zero(t, parent.TraceState().Len())
		}
	}
}

func TestRPCWithoutTokenAllowsOnlyLoopbackPeers(t *testing.T) {
	server, err := transport.New(nil, transport.Options{WriteTimeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	conn := dialRPC(t, httpServer, nil)
	sendText(t, conn, initializeMessage(`"loopback"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/jsonrpc", http.NoBody)
	request.RemoteAddr = "192.0.2.1:12345"
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, http.StatusUnauthorized, response.Code)
}

func get(t *testing.T, url string) (*http.Response, error) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(request)
}
