package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestCUAHTTPNativeProcesses(t *testing.T) {
	fixture := startCUAProcessRelay(t)
	server, closeCore := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
	endpoint := server.Endpoint()
	topic := initializeCUA(t, endpoint, "topic")
	topic2 := initializeCUA(t, endpoint, "topic")
	ticket := initializeCUA(t, endpoint, "ticket")

	bash := callCUAProcess(t, endpoint, "topic", topic, "space_bash", map[string]any{"command": "printf ok"})
	require.False(t, bash.IsError, "%+v", bash.Content[0].(*mcp.TextContent).Text)
	require.Equal(t, "ok", bash.StructuredContent.(map[string]any)["stdout"])
	require.EqualValues(t, 0, bash.StructuredContent.(map[string]any)["exit_code"])

	type sessionProcess struct {
		name, role, session, handle, tag string
	}
	sessions := []sessionProcess{
		{name: "first-topic", role: "topic", session: topic},
		{name: "second-topic", role: "topic", session: topic2},
		{name: "ticket", role: "ticket", session: ticket},
	}
	for i := range sessions {
		sessions[i].handle = startCUATestPTY(t, endpoint, sessions[i].role, sessions[i].session)
		sessions[i].tag = waitForRelayProcess(t, fixture.started)
	}
	require.NotEqual(t, sessions[0].handle, sessions[1].handle)
	require.NotEqual(t, sessions[0].handle, sessions[2].handle)
	require.NotEqual(t, sessions[1].handle, sessions[2].handle)

	t.Run("isolated concurrent requests", func(t *testing.T) {
		for i, caller := range sessions {
			t.Run(caller.name, func(t *testing.T) {
				t.Parallel()
				result := callCUAProcess(t, endpoint, caller.role, caller.session, "pty_read", map[string]any{
					"handle": caller.handle, "cursor": 0, "wait_ms": 0,
				})
				require.False(t, result.IsError, "%+v", result.Content[0].(*mcp.TextContent).Text)
				require.Equal(t, "running", result.StructuredContent.(map[string]any)["state"])

				other := sessions[(i+1)%len(sessions)]
				result = callCUAProcess(t, endpoint, caller.role, caller.session, "pty_read", map[string]any{
					"handle": other.handle, "cursor": 0, "wait_ms": 0,
				})
				require.True(t, result.IsError)
				require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "unknown PTY handle")
			})
		}
	})
	status, _, _ := sendCUA(t, endpoint, http.MethodDelete, "ticket", topic, "")
	require.Equal(t, http.StatusForbidden, status)
	status, _, body := sendCUA(t, endpoint, http.MethodDelete, "topic", topic, "")
	require.Equal(t, http.StatusNoContent, status, "%s", body)
	require.Equal(t, sessions[0].tag, waitForRelayProcess(t, fixture.exited))

	tx, err := server.store.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, revokeBinding(t.Context(), tx, "topic"))
	require.NoError(t, tx.Commit())
	require.Equal(t, sessions[1].tag, waitForRelayProcess(t, fixture.exited))
	status, _, _ = sendCUA(t, endpoint, http.MethodPost, "topic", topic2, cuaInitializeRequest)
	require.Equal(t, http.StatusConflict, status)
	result := callCUAProcess(t, endpoint, "ticket", ticket, "pty_read", map[string]any{
		"handle": sessions[2].handle, "cursor": 0, "wait_ms": 0,
	})
	require.False(t, result.IsError, "%+v", result.Content[0].(*mcp.TextContent).Text)

	require.NoError(t, closeCore())
	require.Equal(t, sessions[2].tag, waitForRelayProcess(t, fixture.exited))
	require.Empty(t, fixture.exited)
}

func TestCUAHTTPNativePTYIdleCleanup(t *testing.T) {
	fixture := startCUAProcessRelay(t)
	server, _ := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", time.Second)
	endpoint := server.Endpoint()
	session := initializeCUA(t, endpoint, "topic")
	startCUATestPTY(t, endpoint, "topic", session)
	tag := waitForRelayProcess(t, fixture.started)
	require.Equal(t, tag, waitForRelayProcess(t, fixture.exited))
	require.Eventually(t, func() bool {
		server.cua.mu.Lock()
		defer server.cua.mu.Unlock()
		return server.cua.sessions[session] == nil
	}, 3*time.Second, 10*time.Millisecond)
	status, _, _ := sendCUA(t, endpoint, http.MethodDelete, "topic", session, "")
	require.Equal(t, http.StatusNotFound, status)
}

func startCUATestPTY(t *testing.T, endpoint, role, session string) string {
	t.Helper()
	result := callCUAProcess(t, endpoint, role, session, "pty_start", map[string]any{
		"operation_id": "same-operation", "argv": []string{"cat"},
	})
	require.False(t, result.IsError, "%+v", result.Content[0].(*mcp.TextContent).Text)
	return result.StructuredContent.(map[string]any)["handle"].(string)
}

var cuaProcessCallID atomic.Uint64

func callCUAProcess(t *testing.T, endpoint, role, session, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": cuaProcessCallID.Add(1) + 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": arguments},
	})
	require.NoError(t, err)
	status, _, body := sendCUA(t, endpoint, http.MethodPost, role, session, string(payload))
	require.Equal(t, http.StatusOK, status, "%s", body)
	var reply struct {
		Result *mcp.CallToolResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(body, &reply), "%s", body)
	require.NotNil(t, reply.Result, "%s", body)
	return reply.Result
}

func startCUACoreWithRelay(t *testing.T, relayURL string, idle time.Duration) (*Server, func() error) {
	t.Helper()
	dir := t.TempDir()
	admin := filepath.Join(dir, "admin.token")
	access := filepath.Join(dir, "access.token")
	require.NoError(t, os.WriteFile(admin, []byte(cuaTestAdminToken), 0o600))
	require.NoError(t, os.WriteFile(access, []byte(cuaTestAccessToken), 0o600))
	token := filepath.Join(dir, "massd.token")
	require.NoError(t, os.WriteFile(token, []byte("unused-massd-token"), 0o600))
	config := testStoreConfig(t)
	config.Listen = "127.0.0.1:0"
	config.ExternalURL = "http://127.0.0.1:24370"
	config.Massd = &MassdConfig{Endpoint: "ws://127.0.0.1:1/apis/massd/jsonrpc", TokenFile: token}
	config.RemoteComputer = &RemoteComputerConfig{CUA: CUAConfig{
		RelayURL: relayURL,
		Auth:     CUAAuthConfig{Mode: "static", AdminTokenFile: admin, AccessTokenFile: access},
	}}
	server, err := StartWithContext(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	if idle > 0 {
		// Use the production registration with a test-length idle timeout.
		if err := server.cua.shutdown(t.Context()); err != nil {
			_ = server.listener.Close()
			_ = server.Shutdown(context.Background())
			t.Fatal(err)
		}
		server.cua = newCUAHTTP(t.Context(), server.store, idle, server.cua.relay)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve() }()
	closeCore := sync.OnceValue(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return errors.Join(server.Shutdown(ctx), <-serveDone)
	})
	t.Cleanup(func() { require.NoError(t, closeCore()) })
	seedCUABindings(t, server.store)
	return server, closeCore
}

func waitForRelayProcess(t *testing.T, tags <-chan string) string {
	t.Helper()
	select {
	case tag := <-tags:
		return tag
	case <-time.After(4 * time.Second):
		t.Fatal("the Relay did not observe the expected process transition")
		return ""
	}
}

const (
	cuaTestAdminToken  = "native-process-admin-fixture"
	cuaTestAccessToken = "native-process-access-fixture"
)

type cuaProcessRelay struct {
	server  *httptest.Server
	started chan string
	exited  chan string
}

// Core cannot import the extension's internal protobuf package. Use the
// ProcessService field numbers to keep this fixture on the HTTP wire.
func startCUAProcessRelay(t *testing.T) *cuaProcessRelay {
	t.Helper()
	const service = "/cua.env.v1.ProcessService/"
	fixture := &cuaProcessRelay{started: make(chan string, 8), exited: make(chan string, 8)}
	var mu sync.Mutex
	type process struct{ killed, confirmed bool }
	processes := map[string]*process{}
	rpc := http.NewServeMux()
	rpc.Handle("/cua.env.v1.SystemService/GetCapabilities", connect.NewUnaryHandler("/cua.env.v1.SystemService/GetCapabilities",
		func(_ context.Context, _ *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			return connect.NewResponse(&emptypb.Empty{}), nil
		}))
	rpc.Handle(service+"StartProcess", connect.NewServerStreamHandler(service+"StartProcess",
		func(_ context.Context, req *connect.Request[emptypb.Empty], stream *connect.ServerStream[emptypb.Empty]) error {
			// StartProcessRequest.pty = 2, tag = 3, request_id = 8.
			raw := req.Msg.ProtoReflect().GetUnknown()
			pid := cuaWireInt(1, 123)
			send := func(field protowire.Number, event []byte) error {
				return stream.Send(cuaWireMessage(cuaWireBytes(1, cuaWireBytes(field, event))))
			}
			if len(cuaReadBytes(raw, 2)) == 0 {
				if err := send(1, pid); err != nil {
					return err
				}
				if err := send(2, cuaWireBytes(2, []byte("ok"))); err != nil {
					return err
				}
				return send(3, cuaWireInt(1, 0))
			}
			tag := string(cuaReadBytes(raw, 3))
			assert.NotEmpty(t, tag)
			assert.Equal(t, tag, string(cuaReadBytes(raw, 8)))
			mu.Lock()
			processes[tag] = &process{}
			mu.Unlock()
			fixture.started <- tag
			// ProcessStart.pid = 1, tag = 2, request_id = 7.
			pid = append(pid, cuaWireBytes(2, []byte(tag))...)
			return send(1, append(pid, cuaWireBytes(7, []byte(tag))...))
		}))
	rpc.Handle(service+"ListProcesses", connect.NewUnaryHandler(service+"ListProcesses",
		func(_ context.Context, req *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			// Field 2 is the requested tag prefix.
			tag := string(cuaReadBytes(req.Msg.ProtoReflect().GetUnknown(), 2))
			mu.Lock()
			defer mu.Unlock()
			p := processes[tag]
			if p == nil {
				return connect.NewResponse(&emptypb.Empty{}), nil
			}
			// ProcessInfo.tag = 2, pty = 4, state = 5, end = 6.
			info := append(cuaWireBytes(2, []byte(tag)), cuaWireInt(4, 1)...)
			if p.killed {
				info = append(info, cuaWireInt(5, 2)...)
				info = append(info, cuaWireBytes(6, cuaWireInt(2, 9))...)
				if !p.confirmed {
					p.confirmed = true
					fixture.exited <- tag
				}
			} else {
				info = append(info, cuaWireInt(5, 1)...)
			}
			return connect.NewResponse(cuaWireMessage(cuaWireBytes(1, info))), nil
		}))
	rpc.Handle(service+"SignalProcess", connect.NewUnaryHandler(service+"SignalProcess",
		func(_ context.Context, req *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			raw := req.Msg.ProtoReflect().GetUnknown()
			tag := string(cuaReadBytes(cuaReadBytes(raw, 1), 2)) // ProcessSelector.tag
			expected := cuaWireBytes(1, cuaWireBytes(2, []byte(tag)))
			expected = append(expected, cuaWireInt(2, 9)...)
			expected = append(expected, cuaWireInt(3, 1)...)
			assert.EqualValues(t, expected, raw)
			mu.Lock()
			defer mu.Unlock()
			p := processes[tag]
			if p == nil {
				return nil, connect.NewError(connect.CodeNotFound, nil)
			}
			p.killed = true
			return connect.NewResponse(&emptypb.Empty{}), nil
		}))
	root := http.NewServeMux()
	root.HandleFunc("GET /relay-prefix/relay/v1/machines", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"Bearer " + cuaTestAdminToken}, r.Header.Values("Authorization"))
		_, _ = w.Write([]byte(`[{"id":"machine-01"}]`))
	})
	const target = "/relay-prefix/m/machine-01"
	root.Handle(target+"/", http.StripPrefix(target, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"Bearer " + cuaTestAccessToken}, r.Header.Values("Authorization"))
		assert.Equal(t, "application/grpc-web+proto", r.Header.Get("Content-Type"))
		rpc.ServeHTTP(w, r)
	})))
	fixture.server = httptest.NewServer(root)
	t.Cleanup(fixture.server.Close)
	return fixture
}

func cuaWireMessage(raw []byte) *emptypb.Empty {
	message := &emptypb.Empty{}
	message.ProtoReflect().SetUnknown(raw)
	return message
}

func cuaWireInt(field protowire.Number, value uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, field, protowire.VarintType), value)
}

func cuaWireBytes(field protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, field, protowire.BytesType), value)
}

func cuaReadBytes(raw []byte, want protowire.Number) []byte {
	for len(raw) > 0 {
		field, wireType, n := protowire.ConsumeField(raw)
		if n < 0 {
			return nil
		}
		if field == want && wireType == protowire.BytesType {
			_, _, tagLength := protowire.ConsumeTag(raw)
			value, _ := protowire.ConsumeBytes(raw[tagLength:n])
			return value
		}
		raw = raw[n:]
	}
	return nil
}
