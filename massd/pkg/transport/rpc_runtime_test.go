package transport_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type rpcRuntimeDriver struct {
	pipe *runtimefixture.Outputs
}

func (d *rpcRuntimeDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *rpcRuntimeDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (*rpcRuntimeDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{}, errors.New("unexpected open")
}

func (*rpcRuntimeDriver) ResumeSession(context.Context, string, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{}, errors.New("unexpected resume")
}

func (*rpcRuntimeDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return errors.New("unexpected load")
}

func (*rpcRuntimeDriver) CancelHistoryLoad(context.Context, string, string) error {
	return errors.New("unexpected cancel load")
}

func (*rpcRuntimeDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{}, errors.New("unexpected prompt")
}

func (*rpcRuntimeDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{}, errors.New("unexpected cancel")
}

func (*rpcRuntimeDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, errors.New("unexpected answer")
}

func (*rpcRuntimeDriver) CloseSession(context.Context, string) error {
	return errors.New("unexpected close")
}

func (d *rpcRuntimeDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type rpcRuntimeFactory struct{ driver *rpcRuntimeDriver }

func (rpcRuntimeFactory) Validate(runtime.Config) error { return nil }

func (rpcRuntimeFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f rpcRuntimeFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func newRPCRuntimeFixture(t *testing.T, driver *rpcRuntimeDriver) *httptest.Server {
	t.Helper()
	if driver.pipe == nil {
		driver.pipe = runtimefixture.NewOutputs(16)
	}
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": rpcRuntimeFactory{driver}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(endpoint)
	t.Cleanup(func() {
		endpoint.Shutdown()
		httpServer.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
	})
	return httpServer
}

func sendCall(t *testing.T, conn *websocket.Conn, id, method, params string) {
	t.Helper()
	if params == "" {
		sendText(t, conn, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":%q}`, id, method))
		return
	}
	sendText(t, conn, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":%q,"params":%s}`, id, method, params))
}

func TestRPCRuntimeCRUDAndLifecycle(t *testing.T) {
	httpServer := newRPCRuntimeFixture(t, &rpcRuntimeDriver{})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "create", "runtime/create", `{
		"metadata":{"name":"agent"},
		"spec":{"type":"fixture","config":{"large":9007199254740993,"nested":{"ok":true}},"tools":{"elicitation":false}}
	}`)
	created := readRPC(t, conn)
	require.Nil(t, created.Error)
	require.Contains(t, string(created.Result), `"large":9007199254740993`)
	require.Contains(t, string(created.Result), `"state":"stopped"`)
	require.NotContains(t, string(created.Result), `"capabilities"`)
	require.Contains(t, string(created.Result), `"tools":{"elicitation":false}`)

	sendCall(t, conn, "get", "runtime/get", `{"runtimeRef":{"name":"agent"}}`)
	require.Contains(t, string(readRPC(t, conn).Result), `"name":"agent"`)

	sendCall(t, conn, "list", "runtime/list", `{"query":{"type":"fixture","state":"stopped"}}`)
	list := readRPC(t, conn)
	require.Nil(t, list.Error)
	var runtimes resource.RuntimePage
	require.NoError(t, json.Unmarshal(list.Result, &runtimes))
	require.Len(t, runtimes.Items, 1)

	sendCall(t, conn, "update", "runtime/update", `{"runtimeRef":{"name":"agent"},"spec":{"type":"fixture","config":{"updated":true}}}`)
	updated := readRPC(t, conn)
	require.Contains(t, string(updated.Result), `"updated":true`)
	require.NotContains(t, string(updated.Result), `"large"`)
	require.Contains(t, string(updated.Result), `"generation":2`)

	sendCall(t, conn, "start", "runtime/start", `{"runtimeRef":{"name":"agent"}}`)
	started := readRPC(t, conn)
	require.Nil(t, started.Error)
	require.Contains(t, string(started.Result), `"state":"running"`)
	require.Contains(t, string(started.Result), `"capabilities":{}`)

	sendCall(t, conn, "stop", "runtime/stop", `{"runtimeRef":{"name":"agent"}}`)
	stopped := readRPC(t, conn)
	require.Nil(t, stopped.Error)
	require.Contains(t, string(stopped.Result), `"state":"stopped"`)
	require.NotContains(t, string(stopped.Result), `"capabilities"`)

	sendCall(t, conn, "delete", "runtime/delete", `{"runtimeRef":{"name":"agent"}}`)
	deleted := readRPC(t, conn)
	require.Nil(t, deleted.Error)
	require.Equal(t, "null", string(deleted.Result))

	sendCall(t, conn, "missing", "runtime/get", `{"runtimeRef":{"name":"agent"}}`)
	requireServiceRPCError(t, readRPC(t, conn), "not_found", "resource_not_found")
}

func TestRPCRuntimeInvalidParamsAndUnknownMethod(t *testing.T) {
	httpServer := newRPCRuntimeFixture(t, &rpcRuntimeDriver{})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	for _, test := range []struct {
		name   string
		method string
		params string
	}{
		{name: "missing create params", method: "runtime/create", params: `{}`},
		{name: "old null input wrapper", method: "runtime/create", params: `{"input":null}`},
		{name: "missing create metadata", method: "runtime/create", params: `{"spec":{"type":"fixture","config":{}}}`},
		{name: "read-only create metadata", method: "runtime/create", params: `{"metadata":{"name":"agent","uid":""},"spec":{"type":"fixture","config":{}}}`},
		{name: "retired create field", method: "runtime/create", params: `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{},"features":{}}}`},
		{name: "read-only create status", method: "runtime/create", params: `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{}},"status":{}}`},
		{name: "null runtime ref", method: "runtime/get", params: `{"runtimeRef":null}`},
		{name: "missing runtime ref", method: "runtime/get", params: `{}`},
		{name: "unknown ref field", method: "runtime/get", params: `{"runtimeRef":{"name":"agent"},"extra":true}`},
		{name: "missing model runtime ref", method: "runtime/listModels", params: `{"refresh":true}`},
		{name: "null model refresh", method: "runtime/listModels", params: `{"runtimeRef":{"name":"agent"},"refresh":null}`},
		{name: "non-boolean model refresh", method: "runtime/listModels", params: `{"runtimeRef":{"name":"agent"},"refresh":"true"}`},
		{name: "unknown model field", method: "runtime/listModels", params: `{"runtimeRef":{"name":"agent"},"cwd":"/tmp"}`},
		{name: "null update spec", method: "runtime/update", params: `{"runtimeRef":{"name":"agent"},"spec":null}`},
		{name: "missing update spec", method: "runtime/update", params: `{"runtimeRef":{"name":"agent"}}`},
		{name: "null query", method: "runtime/list", params: `{"query":null}`},
		{name: "unknown query field", method: "runtime/list", params: `{"query":{"kind":"fixture"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := "invalid-" + test.name
			sendCall(t, conn, id, test.method, test.params)
			requireRPCError(t, readRPC(t, conn), -32602, fmt.Sprintf("%q", id), "")
		})
	}

	sendText(t, conn, `{"jsonrpc":"2.0","id":"no-params","method":"runtime/get"}`)
	requireRPCError(t, readRPC(t, conn), -32602, `"no-params"`, "")

	sendCall(t, conn, "unknown", "runtime.missing", `{}`)
	requireRPCError(t, readRPC(t, conn), -32601, `"unknown"`, "")
}

func TestRPCRuntimeListModelsWithoutCapability(t *testing.T) {
	httpServer := newRPCRuntimeFixture(t, &rpcRuntimeDriver{})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendCall(t, conn, "pre-init", "runtime/listModels", `{"runtimeRef":{"name":"agent"}}`)
	requireRPCError(t, readRPC(t, conn), rpcwire.CodeProtocolState, `"pre-init"`, "not_initialized")
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "missing", "runtime/listModels", `{"runtimeRef":{"name":"missing"}}`)
	requireServiceRPCError(t, readRPC(t, conn), "not_found", "resource_not_found")
	sendCall(t, conn, "create", "runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{}}}`)
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "models", "runtime/listModels", `{"runtimeRef":{"name":"agent"},"refresh":false}`)
	listed := readRPC(t, conn)
	require.Nil(t, listed.Error)
	require.JSONEq(t, `{"status":"unsupported"}`, string(listed.Result))
	sendCall(t, conn, "get", "runtime/get", `{"runtimeRef":{"name":"agent"}}`)
	require.Contains(t, string(readRPC(t, conn).Result), `"state":"running"`)
}

func TestRPCRuntimeBusinessErrorData(t *testing.T) {
	httpServer := newRPCRuntimeFixture(t, &rpcRuntimeDriver{})
	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "bad-type", "runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"missing","config":{}}}`)
	requireServiceRPCError(t, readRPC(t, conn), "invalid_argument", "invalid_request")

	sendCall(t, conn, "create", "runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{}}}`)
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "duplicate", "runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{}}}`)
	requireServiceRPCError(t, readRPC(t, conn), "conflict", "resource_conflict")
}

func requireServiceRPCError(t *testing.T, response rpcResponse, code, reason string) {
	t.Helper()
	require.NotNil(t, response.Error)
	require.Equal(t, int64(-32000), response.Error.Code)
	require.Empty(t, response.Result)
	var operation struct {
		Code    string `json:"code"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(response.Error.Data, &operation))
	require.Equal(t, code, operation.Code)
	require.Equal(t, reason, operation.Reason)
	require.NotEmpty(t, operation.Message)
	require.Equal(t, operation.Message, response.Error.Message)
}

type internalErrorRPCAPI struct{ transport.API }

func (*internalErrorRPCAPI) CreateRuntime(resource.Runtime) (resource.Runtime, error) {
	return resource.Runtime{}, errors.New("private internal cause: token=must-not-leak")
}

func TestRPCUnclassifiedServiceErrorIsRedactedInternal(t *testing.T) {
	server, err := transport.New(&internalErrorRPCAPI{}, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "internal", "runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{}}}`)
	response := readRPC(t, conn)
	require.NotNil(t, response.Error)
	require.Equal(t, int64(-32603), response.Error.Code)
	require.Equal(t, "Internal error", response.Error.Message)
	require.Empty(t, response.Error.Data)
	require.NotContains(t, string(response.Error.Data), "private")
	require.NotContains(t, response.Error.Message, "private")
	require.Equal(t, `"internal"`, string(response.ID))
}

func (d *rpcRuntimeDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
