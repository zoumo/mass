package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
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

	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func TestCUAHTTPNativeProcesses(t *testing.T) {
	fixture := startCUAProcessRelay(t)
	server, closeCore := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
	endpoint := server.Endpoint()
	bash := callCUAProcess(t, endpoint, "issue", "space_bash", map[string]any{"command": "printf ok"})
	require.False(t, bash.IsError, "%+v", bash.Content[0].(*mcp.TextContent).Text)
	require.Equal(t, "ok", bash.StructuredContent.(map[string]any)["stdout"])
	require.EqualValues(t, 0, bash.StructuredContent.(map[string]any)["exit_code"])

	for _, name := range []string{"pty_read", "pty_write", "pty_stop"} {
		args := map[string]any{"handle": "missing"}
		switch name {
		case "pty_read":
			args["cursor"] = 0
		case "pty_write":
			args["sequence"], args["text"] = 1, "x"
		}
		require.Equal(t, "unknown PTY handle for this binding", cuaToolError(t, callCUAProcess(t, endpoint, "issue", name, args)))
	}
	cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_start", map[string]any{"operation_id": " ", "argv": []string{"cat"}}))
	unknown := cuaStartArgs()
	unknown["computer_id"] = "unknown"
	require.Contains(t, cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_start", unknown)), "unknown or offline")
	require.Zero(t, cuaBindingCount(server))

	start := newCUAToolRequest(t, t.Context(), endpoint, "issue", "pty_start", cuaStartArgs())
	firstConn := observeCUAConnection(start)
	handle := cuaToolContent(t, requestCUAProcess(t, start))["handle"].(string)
	issueTag := waitForRelayProcess(t, fixture.started)
	require.Equal(t, handle, startCUATestPTY(t, endpoint, "issue"))
	require.Contains(t, cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_start",
		map[string]any{"operation_id": "same-operation", "argv": []string{"other"}})), "different argv or cwd")
	require.Empty(t, fixture.started)

	read := map[string]any{"handle": handle, "cursor": 0, "wait_ms": 0}
	readReq := newCUAToolRequest(t, t.Context(), endpoint, "issue", "pty_read", read)
	secondConn := observeCUAConnection(readReq)
	initial := cuaToolContent(t, requestCUAProcess(t, readReq))
	require.Equal(t, "ready\n", initial["output"])
	require.NotNil(t, *firstConn)
	require.NotNil(t, *secondConn)
	require.NotEqual(t, firstConn.Conn.LocalAddr().String(), secondConn.Conn.LocalAddr().String())
	read["cursor"] = initial["next_cursor"]
	require.Equal(t, cuaToolError(t, callCUAProcess(t, endpoint, "ticket", "pty_read", read)),
		cuaToolError(t, callCUAProcess(t, endpoint, "ticket", "pty_read", map[string]any{"handle": "missing", "cursor": 0})))
	require.Equal(t, 1, cuaBindingCount(server))

	write := map[string]any{"handle": handle, "sequence": 1, "text": "echo\n"}
	require.Equal(t, false, cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_write", write))["duplicate"])
	require.Equal(t, true, cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_write", write))["duplicate"])
	require.Equal(t, "echo\n", waitForRelayProcess(t, fixture.writes))
	require.Empty(t, fixture.writes)
	fixture.attachOffline.Store(true)
	cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_read", read))
	fixture.attachOffline.Store(false)
	result := cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_read", read))
	require.Equal(t, "echo\n", result["output"])
	read["cursor"] = result["next_cursor"]
	stop := cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_stop", map[string]any{"handle": handle}))
	require.Equal(t, true, stop["signal_sent"])
	result = cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_read", read))
	require.Equal(t, "exited", result["state"])
	require.Equal(t, "TERM", result["signal"])
	require.Equal(t, issueTag, waitForRelayProcess(t, fixture.exited))

	ticket := startCUATestPTY(t, endpoint, "ticket")
	ticketTag := waitForRelayProcess(t, fixture.started)
	require.NotEqual(t, handle, ticket)
	extraIssue := cuaStartArgs()
	extraIssue["operation_id"] = "revoke"
	cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_start", extraIssue))
	revokeTag := waitForRelayProcess(t, fixture.started)
	revokeCUATestBinding(t, server, "issue")
	require.Equal(t, revokeTag, waitForRelayProcess(t, fixture.exited))
	req := newCUAToolRequest(t, t.Context(), endpoint, "issue", "pty_start", cuaStartArgs())
	status, _, _ := sendCUA(t, req)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, "running", cuaToolContent(t, callCUAProcess(t, endpoint, "ticket", "pty_read",
		map[string]any{"handle": ticket, "cursor": 0, "wait_ms": 0}))["state"])
	require.NoError(t, closeCore())
	require.Equal(t, ticketTag, waitForRelayProcess(t, fixture.exited))
	require.Empty(t, fixture.exited)
}

func TestCUAHTTPNativePTYIdleCleanup(t *testing.T) {
	killing := make(chan string, 1)
	releaseKill := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseKill) })
	fixture := startCUAProcessRelayWithHooks(t, cuaProcessRelayHooks{beforeKill: func(ctx context.Context, tag string) error {
		select {
		case <-releaseKill:
		default:
			killing <- tag
		}
		select {
		case <-releaseKill:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	server, _ := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", time.Second)
	defer unblock()
	endpoint := server.Endpoint()
	handle := startCUATestPTY(t, endpoint, "issue")
	tag := waitForRelayProcess(t, fixture.started)
	require.Equal(t, tag, waitForRelayProcess(t, killing))
	require.Contains(t, cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_start", cuaStartArgs())), "state is closing")
	require.Empty(t, fixture.started)
	require.Equal(t, 1, cuaBindingCount(server))
	unblock()
	require.Equal(t, tag, waitForRelayProcess(t, fixture.exited))
	require.Eventually(t, func() bool { return cuaBindingCount(server) == 0 }, time.Second, time.Millisecond)
	next := startCUATestPTY(t, endpoint, "issue")
	require.NotEqual(t, handle, next)
	require.NotEqual(t, tag, waitForRelayProcess(t, fixture.started))
	require.Equal(t, "unknown PTY handle for this binding", cuaToolError(t,
		callCUAProcess(t, endpoint, "issue", "pty_read", map[string]any{"handle": handle, "cursor": 0})))
}

func TestCUAHTTPPTYReadCancellation(t *testing.T) {
	fixture := startCUAProcessRelay(t)
	server, closeCore := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
	endpoint := server.Endpoint()
	handle := startCUATestPTY(t, endpoint, "issue")
	tag := waitForRelayProcess(t, fixture.started)
	read := map[string]any{"handle": handle, "cursor": len("ready\n"), "wait_ms": 30000}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := newCUAToolRequest(t, ctx, endpoint, "issue", "pty_read", read)
	finished := make(chan error, 1)
	go func() {
		reply, err := http.DefaultClient.Do(req)
		if err == nil {
			err = reply.Body.Close()
		}
		finished <- err
	}()
	require.Equal(t, tag, waitForRelayProcess(t, fixture.readWaiting))
	require.Contains(t, server.cua.sweepIdle(t.Context(), time.Now().Add(cuaPTYIdleTimeout)), "issue")
	cancel()
	require.Equal(t, tag, waitForRelayProcess(t, fixture.readCanceled))
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("canceled PTY read did not return")
	}
	read["wait_ms"] = 0
	require.Equal(t, "running", cuaToolContent(t, callCUAProcess(t, endpoint, "issue", "pty_read", read))["state"])
	require.Equal(t, handle, startCUATestPTY(t, endpoint, "issue"))
	require.Empty(t, fixture.exited)
	require.NoError(t, closeCore())
	require.Equal(t, tag, waitForRelayProcess(t, fixture.exited))
}

func TestCUAHTTPPTYRechecksBindingAfterTargetResolution(t *testing.T) {
	resolving := make(chan struct{})
	proceed := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	fixture := startCUAProcessRelayWithHooks(t, cuaProcessRelayHooks{directory: func(w http.ResponseWriter, req *http.Request) {
		close(resolving)
		select {
		case <-proceed:
			_, _ = io.WriteString(w, `[{"id":"machine-01"}]`)
		case <-req.Context().Done():
		}
	}})
	server, _ := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
	defer unblock()
	req := newCUAToolRequest(t, t.Context(), server.Endpoint(), "issue", "pty_start", cuaStartArgs())
	result := runCUAPost(req)
	select {
	case <-resolving:
	case <-time.After(3 * time.Second):
		t.Fatal("start did not reach target resolution")
	}
	require.Zero(t, cuaBindingCount(server))
	revokeCUATestBinding(t, server, "issue")
	unblock()
	read := awaitCUAPost(t, result)
	require.Contains(t, cuaToolError(t, read), "binding was revoked")
	require.Zero(t, cuaBindingCount(server))
	require.Empty(t, fixture.started)
}

func TestCUAHTTPPTYShutdownCancelsAdmittedStart(t *testing.T) {
	var blockDirectory atomic.Bool
	resolving := make(chan struct{})
	canceled := make(chan struct{})
	fixture := startCUAProcessRelayWithHooks(t, cuaProcessRelayHooks{directory: func(w http.ResponseWriter, req *http.Request) {
		if blockDirectory.Load() {
			close(resolving)
			<-req.Context().Done()
			close(canceled)
			return
		}
		_, _ = io.WriteString(w, `[{"id":"machine-01"}]`)
	}})
	server, closeCore := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
	startCUATestPTY(t, server.Endpoint(), "issue")
	tag := waitForRelayProcess(t, fixture.started)
	blockDirectory.Store(true)
	args := cuaStartArgs()
	args["operation_id"] = "waiting"
	req := newCUAToolRequest(t, t.Context(), server.Endpoint(), "issue", "pty_start", args)
	result := runCUAPost(req)
	select {
	case <-resolving:
	case <-time.After(3 * time.Second):
		t.Fatal("admitted start did not reach target resolution")
	}
	require.NoError(t, closeCore())
	cuaToolError(t, awaitCUAPost(t, result))
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel target resolution")
	}
	require.Equal(t, tag, waitForRelayProcess(t, fixture.exited))
	require.Empty(t, fixture.started)
}

type cuaPostResult struct {
	status int
	body   []byte
	err    error
}

func runCUAPost(req *http.Request) <-chan cuaPostResult {
	finished := make(chan cuaPostResult, 1)
	go func() {
		reply, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			finished <- cuaPostResult{err: err}
			return
		}
		defer reply.Body.Close()
		body, err := io.ReadAll(reply.Body)
		finished <- cuaPostResult{status: reply.StatusCode, body: body, err: err}
	}()
	return finished
}

func awaitCUAPost(t *testing.T, result <-chan cuaPostResult) *mcp.CallToolResult {
	t.Helper()
	select {
	case reply := <-result:
		require.NoError(t, reply.err)
		require.Equal(t, http.StatusOK, reply.status, "%s", reply.body)
		return decodeCUAProcessResult(t, reply.body)
	case <-time.After(3 * time.Second):
		t.Fatal("CUA POST did not return")
		return nil
	}
}

func TestCUAHTTPPTYUnconfirmedCleanup(t *testing.T) {
	fixture := startCUAProcessRelayWithHooks(t, cuaProcessRelayHooks{beforeKill: func(context.Context, string) error {
		return connect.NewError(connect.CodeUnavailable, nil)
	}})
	server, closeCore := startCUACoreForTest(t, fixture.server.URL+"/relay-prefix", time.Second, true)
	endpoint := server.Endpoint()
	startCUATestPTY(t, endpoint, "issue")
	waitForRelayProcess(t, fixture.started)
	require.Eventually(t, func() bool {
		server.cua.mu.Lock()
		defer server.cua.mu.Unlock()
		scope := server.cua.bindings["issue"]
		return scope != nil && scope.failure != nil
	}, 4*time.Second, 10*time.Millisecond)
	require.Equal(t, "previous PTY cleanup could not be confirmed", cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_start", cuaStartArgs())))
	require.Empty(t, fixture.started)
	require.Empty(t, fixture.exited)
	require.ErrorContains(t, closeCore(), "PTY cleanup for binding issue could not be confirmed")
}

func revokeCUATestBinding(t *testing.T, server *Server, role string) {
	t.Helper()
	tx, err := server.store.database().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	binding, err := readBindingByID(t.Context(), tx, role)
	require.NoError(t, err)
	retireBinding(&binding, model.Now())
	require.NoError(t, saveBinding(t.Context(), tx, binding))
	require.NoError(t, tx.Commit())
}

func cuaBindingCount(server *Server) int {
	server.cua.mu.Lock()
	defer server.cua.mu.Unlock()
	return len(server.cua.bindings)
}

func cuaStartArgs() map[string]any {
	return map[string]any{"operation_id": "same-operation", "argv": []string{"cat"}}
}

func startCUATestPTY(t *testing.T, endpoint, role string) string {
	t.Helper()
	return cuaToolContent(t, callCUAProcess(t, endpoint, role, "pty_start", cuaStartArgs()))["handle"].(string)
}

func cuaToolContent(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	require.False(t, result.IsError, "%+v", result.Content)
	content, ok := result.StructuredContent.(map[string]any)
	require.True(t, ok, "%+v", result)
	return content
}

func cuaToolError(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.True(t, result.IsError, "%+v", result)
	return result.Content[0].(*mcp.TextContent).Text
}

func newCUAToolRequest(t *testing.T, ctx context.Context, endpoint, role, name string, arguments map[string]any) *http.Request {
	t.Helper()
	args, err := json.Marshal(arguments)
	require.NoError(t, err)
	body := cuaRequestBody("tools/call", `"name":"`+name+`","arguments":`+string(args))
	return newCUARequest(t, ctx, endpoint, http.MethodPost, role, "tools/call", name, strings.NewReader(body))
}

func observeCUAConnection(req *http.Request) *httptrace.GotConnInfo {
	info := new(httptrace.GotConnInfo)
	*req = *req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(connection httptrace.GotConnInfo) { *info = connection },
	}))
	return info
}

func callCUAProcess(t *testing.T, endpoint, role, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	return requestCUAProcess(t, newCUAToolRequest(t, t.Context(), endpoint, role, name, arguments))
}

func requestCUAProcess(t *testing.T, req *http.Request) *mcp.CallToolResult {
	t.Helper()
	status, _, body := sendCUA(t, req)
	require.Equal(t, http.StatusOK, status, "%s", body)
	return decodeCUAProcessResult(t, body)
}

func decodeCUAProcessResult(t *testing.T, body []byte) *mcp.CallToolResult {
	t.Helper()
	var reply struct {
		Result *mcp.CallToolResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(body, &reply), "%s", body)
	require.NotNil(t, reply.Result, "%s", body)
	return reply.Result
}

func startCUACoreWithRelay(t *testing.T, relayURL string, idle time.Duration) (*Server, func() error) {
	t.Helper()
	return startCUACoreForTest(t, relayURL, idle, false)
}

func startCUACoreForTest(t *testing.T, relayURL string, idle time.Duration, expectCleanupError bool) (*Server, func() error) {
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
	config.Massd = &MassdConfig{Endpoint: roleSessionEndpoint(t), TokenFile: token}
	config.RemoteComputer = &RemoteComputerConfig{CUA: CUAConfig{
		RelayURL: relayURL,
		Auth:     CUAAuthConfig{Mode: "static", AdminTokenFile: admin, AccessTokenFile: access},
	}}
	server, err := StartWithContext(t.Context(), config, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	if idle > 0 {
		// Use the production registration with a test-length idle timeout.
		server.cua.beginShutdown(t.Context())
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
	t.Cleanup(func() {
		err := closeCore()
		if !expectCleanupError {
			require.NoError(t, err)
		}
	})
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
	server        *httptest.Server
	started       chan string
	exited        chan string
	writes        chan string
	readWaiting   chan string
	readCanceled  chan string
	attachOffline atomic.Bool
}

func startCUAProcessRelay(t *testing.T) *cuaProcessRelay {
	t.Helper()
	return startCUAProcessRelayWithHooks(t, cuaProcessRelayHooks{})
}

type cuaProcessRelayHooks struct {
	beforeKill func(context.Context, string) error
	directory  http.HandlerFunc
}

// Core cannot import the extension's internal protobuf package. Use the
// ProcessService field numbers to keep this fixture on the HTTP wire.
func startCUAProcessRelayWithHooks(t *testing.T, hooks cuaProcessRelayHooks) *cuaProcessRelay {
	t.Helper()
	const service = "/cua.env.v1.ProcessService/"
	fixture := &cuaProcessRelay{
		started: make(chan string, 8), exited: make(chan string, 8), writes: make(chan string, 8),
		readWaiting: make(chan string, 8), readCanceled: make(chan string, 8),
	}
	var mu sync.Mutex
	type process struct {
		signal    uint64
		output    string
		confirmed bool
	}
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
			processes[tag] = &process{output: "ready\n"}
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
			if p.signal != 0 {
				info = append(info, cuaWireInt(5, 2)...)
				info = append(info, cuaWireBytes(6, cuaWireInt(2, p.signal))...)
				if !p.confirmed {
					p.confirmed = true
					fixture.exited <- tag
				}
			} else {
				info = append(info, cuaWireInt(5, 1)...)
			}
			info = append(info, cuaWireInt(9, uint64(len(p.output)))...)
			return connect.NewResponse(cuaWireMessage(cuaWireBytes(1, info))), nil
		}))
	rpc.Handle(service+"ConnectProcess", connect.NewServerStreamHandler(service+"ConnectProcess",
		func(ctx context.Context, req *connect.Request[emptypb.Empty], stream *connect.ServerStream[emptypb.Empty]) error {
			if fixture.attachOffline.Load() {
				return connect.NewError(connect.CodeUnavailable, nil)
			}
			raw := req.Msg.ProtoReflect().GetUnknown()
			tag := string(cuaReadBytes(cuaReadBytes(raw, 1), 2))
			cursor := cuaReadInt(raw, 3)
			mu.Lock()
			p, ok := processes[tag]
			var output string
			var signal uint64
			if ok {
				output, signal = p.output, p.signal
			}
			mu.Unlock()
			if !ok {
				return connect.NewError(connect.CodeNotFound, nil)
			}
			send := func(field protowire.Number, event []byte) error {
				return stream.Send(cuaWireMessage(cuaWireBytes(1, cuaWireBytes(field, event))))
			}
			start := append(cuaWireBytes(2, []byte(tag)), cuaWireInt(5, uint64(len(output)))...)
			if err := send(1, start); err != nil {
				return err
			}
			if cursor < uint64(len(output)) {
				data := append(cuaWireInt(1, cursor), cuaWireBytes(4, []byte(output[cursor:]))...)
				return send(2, data)
			}
			if signal != 0 {
				return send(3, cuaWireInt(2, signal))
			}
			fixture.readWaiting <- tag
			<-ctx.Done()
			fixture.readCanceled <- tag
			return ctx.Err()
		}))
	rpc.Handle(service+"SendInput", connect.NewUnaryHandler(service+"SendInput",
		func(_ context.Context, req *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			raw := req.Msg.ProtoReflect().GetUnknown()
			selector := cuaReadBytes(raw, 1)
			input := string(cuaReadBytes(cuaReadBytes(raw, 2), 2))
			sequence := cuaReadInt(raw, 3)
			assert.EqualValues(t, 1, sequence)
			mu.Lock()
			defer mu.Unlock()
			p := processes[string(cuaReadBytes(selector, 2))]
			if p == nil {
				return nil, connect.NewError(connect.CodeNotFound, nil)
			}
			p.output += input
			fixture.writes <- input
			return connect.NewResponse(cuaWireMessage(cuaWireInt(1, sequence))), nil
		}))
	rpc.Handle(service+"SignalProcess", connect.NewUnaryHandler(service+"SignalProcess",
		func(ctx context.Context, req *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
			raw := req.Msg.ProtoReflect().GetUnknown()
			tag := string(cuaReadBytes(cuaReadBytes(raw, 1), 2)) // ProcessSelector.tag
			signal := cuaReadInt(raw, 2)
			assert.Contains(t, []uint64{9, 15}, signal)
			assert.EqualValues(t, 1, cuaReadInt(raw, 3))
			if signal == 9 && hooks.beforeKill != nil {
				if err := hooks.beforeKill(ctx, tag); err != nil {
					return nil, err
				}
			}
			mu.Lock()
			defer mu.Unlock()
			p := processes[tag]
			if p == nil {
				return nil, connect.NewError(connect.CodeNotFound, nil)
			}
			p.signal = signal
			return connect.NewResponse(&emptypb.Empty{}), nil
		}))
	root := http.NewServeMux()
	root.HandleFunc("GET /relay-prefix/relay/v1/machines", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"Bearer " + cuaTestAdminToken}, r.Header.Values("Authorization"))
		if hooks.directory != nil {
			hooks.directory(w, r)
		} else {
			_, _ = io.WriteString(w, `[{"id":"machine-01"}]`)
		}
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

func cuaReadInt(raw []byte, want protowire.Number) uint64 {
	for len(raw) > 0 {
		field, wireType, count := protowire.ConsumeField(raw)
		if count < 0 {
			return 0
		}
		if field == want && wireType == protowire.VarintType {
			_, _, tagLength := protowire.ConsumeTag(raw)
			value, _ := protowire.ConsumeVarint(raw[tagLength:count])
			return value
		}
		raw = raw[count:]
	}
	return 0
}
