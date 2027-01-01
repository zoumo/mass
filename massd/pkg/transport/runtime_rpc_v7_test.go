package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type runtimeV7Factory struct {
	touches   atomic.Int64
	refreshes atomic.Int64
}

func (factory *runtimeV7Factory) Validate(runtime.Config) error {
	factory.touches.Add(1)
	return nil
}

func (*runtimeV7Factory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (factory *runtimeV7Factory) New(name string, _ runtime.Config) (runtime.Core, error) {
	factory.touches.Add(1)
	core := &runtimeV7Core{factory: factory, stopped: make(chan struct{})}
	if name == "with-models" {
		return &runtimeV7ModelCore{runtimeV7Core: core}, nil
	}
	return core, nil
}

type runtimeV7Core struct {
	runtime.Core
	factory *runtimeV7Factory
	stopped chan struct{}
}

func (core *runtimeV7Core) Start(context.Context) (agent.Capabilities, error) {
	core.factory.touches.Add(1)
	return agent.Capabilities{}, nil
}

func (core *runtimeV7Core) Stop(context.Context) error {
	core.factory.touches.Add(1)
	close(core.stopped)
	return nil
}

func (core *runtimeV7Core) Wait(ctx context.Context) error {
	select {
	case <-core.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type runtimeV7ModelCore struct{ *runtimeV7Core }

func (core *runtimeV7ModelCore) ListModels(_ context.Context, opts agent.ListModelsOptions) (agent.ModelCatalog, error) {
	if opts.Refresh {
		core.factory.refreshes.Add(1)
	}
	return agent.ModelCatalog{}, nil
}

type runtimeV7FixtureHandler struct{ connection *rpcConnection }

func (handler runtimeV7FixtureHandler) Handle(ctx context.Context, conn *rpc2.Conn, request *rpc2.Request) {
	connection := handler.connection
	if request.Method == "initialize" || !connection.initialized {
		connection.handle(ctx, conn, request)
		return
	}
	if request.Notif {
		return
	}
	call, known, err := connection.prepareRuntimeV7Call(request.Method, request.Params)
	switch {
	case !known:
		_ = conn.ReplyWithError(ctx, request.ID, &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"})
	case err != nil:
		_ = conn.ReplyWithError(ctx, request.ID, &rpc2.Error{Code: rpc2.CodeInvalidParams, Message: "Invalid params"})
	default:
		connection.dispatchCall(ctx, conn, request, call)
	}
}

func newRuntimeV7Fixture(t *testing.T) (string, *massdtest.FileStores, *runtimeV7Factory) {
	t.Helper()
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	factory := &runtimeV7Factory{}
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory})
	serviceAPI := service.NewWithOptions(stores.Meta, stores.Events, registry, service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, serviceAPI.Shutdown(ctx))
		require.NoError(t, stores.Close())
	})

	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != rpcwire.WebSocketPath {
			http.NotFound(w, req)
			return
		}
		upgrader := websocket.Upgrader{}
		socket, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer socket.Close()
		stream, err := rpcwire.NewStream(socket, rpcwire.RoleServer, time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		connection := &rpcConnection{
			api: serviceAPI, stream: stream, inflight: map[string]struct{}{}, serverVersion: "test",
		}
		peer := rpc2.NewConn(req.Context(), stream, runtimeV7FixtureHandler{connection})
		<-peer.DisconnectNotify()
	}))
	t.Cleanup(endpoint.Close)
	return "ws" + strings.TrimPrefix(endpoint.URL, "http") + rpcwire.WebSocketPath, stores, factory
}

func TestRuntimeV7GoClientContract(t *testing.T) {
	url, stores, factory := newRuntimeV7Fixture(t)
	peer, err := client.New(url, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 1})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	runtimes := peer.RuntimeV7()

	config := runtime.Config{"Native.Key": map[string]any{"Value": json.Number("9007199254740993"), "value": json.Number("0.1234567890123456789")}}
	desired := resource.Runtime{
		Metadata: resource.Metadata{Name: "agent", Annotations: map[string]string{"Agent.Owner": "fixture"}},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: config, Tools: &runtime.ToolOptions{Elicitation: new(false)}},
	}
	var snapshot resource.Runtime
	require.NoError(t, runtimes.CreateRuntime(ctx, desired, &snapshot))
	require.Equal(t, "stopped", snapshot.Status.State)
	require.Equal(t, desired.Metadata.Annotations, snapshot.Metadata.Annotations)
	require.Equal(t, config, snapshot.Spec.Config)
	require.Equal(t, desired.Spec.Tools, snapshot.Spec.Tools)
	require.EqualValues(t, 1, factory.touches.Load())

	err = runtimes.CreateRuntime(ctx, desired, nil)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "resource_conflict", operation.Reason)
	require.NoError(t, runtimes.GetRuntime(ctx, "agent", &snapshot))
	require.Equal(t, config, snapshot.Spec.Config)
	var listed []resource.Runtime
	require.NoError(t, runtimes.ListRuntimes(ctx, resource.RuntimeQuery{Type: "fixture"}, &listed))
	require.Len(t, listed, 1)

	replacement := resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"Replacement": true}}
	require.NoError(t, runtimes.UpdateRuntime(ctx, "agent", replacement, &snapshot))
	require.Equal(t, replacement, snapshot.Spec)
	require.EqualValues(t, 2, snapshot.Metadata.Generation)
	require.NoError(t, runtimes.StartRuntime(ctx, "agent", &snapshot))
	require.Equal(t, "running", snapshot.Status.State)
	require.EqualValues(t, 2, snapshot.Status.AppliedGeneration)

	var catalog json.RawMessage
	require.NoError(t, runtimes.ListRuntimeModels(ctx, "agent", false, &catalog))
	require.JSONEq(t, `{"status":"unsupported"}`, string(catalog))
	require.NoError(t, runtimes.StopRuntime(ctx, "agent", &snapshot))
	require.Equal(t, "stopped", snapshot.Status.State)
	require.NoError(t, runtimes.DeleteRuntime(ctx, "agent"))
	err = runtimes.GetRuntime(ctx, "agent", nil)
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "resource_not_found", operation.Reason)

	desired.Metadata.Name = "with-models"
	require.NoError(t, runtimes.CreateRuntime(ctx, desired, nil))
	require.NoError(t, runtimes.ListRuntimeModels(ctx, "with-models", true, &catalog))
	require.JSONEq(t, `{"status":"available","models":[]}`, string(catalog))
	require.EqualValues(t, 1, factory.refreshes.Load())
	require.NoError(t, runtimes.StopRuntime(ctx, "with-models", nil))

	_, err = stores.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "test", Name: "referencing"},
		Spec:     resource.SessionSpec{RuntimeRef: "with-models", Archived: true},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "native-test", State: "offline"},
	})
	require.NoError(t, err)
	err = runtimes.DeleteRuntime(ctx, "with-models")
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "operation_rejected", operation.Reason)
	require.NoError(t, runtimes.GetRuntime(ctx, "with-models", &snapshot))
	require.Equal(t, "stopped", snapshot.Status.State)
}

func TestRuntimeV7RejectsAmbiguousRequestsBeforeDriver(t *testing.T) {
	url, _, factory := newRuntimeV7Fixture(t)
	socket, response, err := websocket.DefaultDialer.Dial(url, nil)
	if response != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = socket.Close() })
	var reply struct {
		ID     json.RawMessage   `json:"id"`
		Result json.RawMessage   `json:"result"`
		Error  *rpcwire.RPCError `json:"error"`
	}
	call := func(t *testing.T, method, params string) {
		t.Helper()
		require.NoError(t, socket.SetWriteDeadline(time.Now().Add(time.Second)))
		require.NoError(t, socket.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":"call","method":%q,"params":%s}`, method, params)))
		require.NoError(t, socket.SetReadDeadline(time.Now().Add(time.Second)))
		reply.ID, reply.Result, reply.Error = nil, nil, nil
		require.NoError(t, socket.ReadJSON(&reply))
	}
	call(t, "initialize", fmt.Sprintf(`{"protocolVersion":%q}`, rpcwire.Version))
	require.Nil(t, reply.Error)
	call(t, "runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{}}}`)
	require.Nil(t, reply.Error)
	before := factory.touches.Load()

	for _, test := range []struct {
		name   string
		method string
		params string
		code   int64
	}{
		{"unknown top-level key", "runtime/start", `{"runtimeRef":{"name":"agent"},"extra":false}`, -32602},
		{"old string ref", "runtime/start", `{"runtimeRef":"agent"}`, -32602},
		{"missing ref", "runtime/start", `{}`, -32602},
		{"null ref", "runtime/start", `{"runtimeRef":null}`, -32602},
		{"empty name", "runtime/start", `{"runtimeRef":{"name":""}}`, -32602},
		{"unknown ref key", "runtime/start", `{"runtimeRef":{"name":"agent","Name":"agent"}}`, -32602},
		{"duplicate ref name", "runtime/start", `{"runtimeRef":{"name":"agent","name":"agent"}}`, -32600},
		{"duplicate top-level key", "runtime/start", `{"runtimeRef":{"name":"agent"},"runtimeRef":{"name":"agent"}}`, -32600},
		{"canonical then alias", "runtime/start", `{"runtimeRef":{"name":"agent"},"runtimeref":{"name":"agent"}}`, -32602},
		{"alias then canonical", "runtime/start", `{"runtimeref":{"name":"agent"},"runtimeRef":{"name":"agent"}}`, -32602},
		{"old create envelope", "runtime/create", `{"input":{"metadata":{"name":"legacy"},"spec":{"type":"fixture","config":{}}}}`, -32602},
		{"metadata case alias", "runtime/create", `{"metadata":{"Name":"wrong"},"spec":{"type":"fixture","config":{}}}`, -32602},
		{"read-only metadata", "runtime/create", `{"metadata":{"name":"wrong","uid":"provided"},"spec":{"type":"fixture","config":{}}}`, -32602},
		{"unknown spec key", "runtime/update", `{"runtimeRef":{"name":"agent"},"spec":{"Type":"fixture","config":{}}}`, -32602},
		{"unknown tools key", "runtime/update", `{"runtimeRef":{"name":"agent"},"spec":{"type":"fixture","config":{},"tools":{"Elicitation":false}}}`, -32602},
		{"missing config", "runtime/update", `{"runtimeRef":{"name":"agent"},"spec":{"type":"fixture"}}`, -32602},
		{"duplicate open config key", "runtime/update", `{"runtimeRef":{"name":"agent"},"spec":{"type":"fixture","config":{"Key":1,"Key":2}}}`, -32600},
		{"null refresh", "runtime/listModels", `{"runtimeRef":{"name":"agent"},"refresh":null}`, -32602},
		{"query case alias", "runtime/list", `{"query":{"Type":"fixture"}}`, -32602},
	} {
		t.Run(test.name, func(t *testing.T) {
			call(t, test.method, test.params)
			require.NotNil(t, reply.Error)
			require.Equal(t, test.code, reply.Error.Code)
			require.Empty(t, reply.Result)
			if test.code == -32600 {
				require.Equal(t, "null", string(reply.ID))
			} else {
				require.Equal(t, `"call"`, string(reply.ID))
			}
			require.Equal(t, before, factory.touches.Load())
		})
	}
	call(t, "runtime/get", `{"runtimeRef":{"name":"agent"}}`)
	require.Nil(t, reply.Error)
	require.Contains(t, string(reply.Result), `"state":"stopped"`)
	call(t, "runtime/delete", `{"runtimeRef":{"name":"agent"}}`)
	require.Nil(t, reply.Error)
	require.Equal(t, "null", string(reply.Result))
}
