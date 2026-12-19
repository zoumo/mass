package client_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
)

type blockingRuntimeDriver struct {
	pipe         *runtimefixture.Outputs
	startEntered chan struct{}
	startRelease chan struct{}
	stopEntered  chan struct{}
	stopRelease  chan struct{}
}

func (d *blockingRuntimeDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *blockingRuntimeDriver) Start(context.Context) (agent.Capabilities, error) {
	d.startEntered <- struct{}{}
	<-d.startRelease
	return agent.Capabilities{}, nil
}

func (d *blockingRuntimeDriver) Stop(context.Context) error {
	d.stopEntered <- struct{}{}
	<-d.stopRelease
	d.pipe.End(nil)
	return nil
}

type blockingRuntimeFactory struct{ driver *blockingRuntimeDriver }

func (blockingRuntimeFactory) Validate(runtime.Config) error { return nil }

func (blockingRuntimeFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f blockingRuntimeFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func newTypedRuntimeServer(t *testing.T) (*httptest.Server, *blockingRuntimeDriver) {
	t.Helper()
	driver := &blockingRuntimeDriver{
		pipe:         runtimefixture.NewOutputs(16),
		startEntered: make(chan struct{}, 1),
		startRelease: make(chan struct{}),
		stopEntered:  make(chan struct{}, 1),
		stopRelease:  make(chan struct{}),
	}
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": blockingRuntimeFactory{driver}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(endpoint)
	t.Cleanup(func() {
		closeChannel(driver.startRelease)
		closeChannel(driver.stopRelease)
		endpoint.Shutdown()
		httpServer.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
	})
	return httpServer, driver
}

func closeChannel(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func TestClientRuntimeCRUDAndConcurrentQueries(t *testing.T) {
	httpServer, driver := newTypedRuntimeServer(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	var created resource.Runtime
	require.NoError(t, wsClient.CreateRuntime(t.Context(), resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{
			Type:   "fixture",
			Config: runtime.Config{"large": json.Number("9007199254740993")},
		},
	}, &created))
	require.Equal(t, "agent", created.Metadata.Name)
	require.Equal(t, "stopped", created.Status.State)
	require.Equal(t, json.Number("9007199254740993"), created.Spec.Config["large"])

	var got resource.Runtime
	require.NoError(t, wsClient.GetRuntime(t.Context(), "agent", &got))
	require.Equal(t, created.Metadata.UID, got.Metadata.UID)

	var listed []resource.Runtime
	require.NoError(t, wsClient.ListRuntimes(t.Context(), resource.RuntimeQuery{Type: "fixture", State: "stopped"}, &listed))
	require.Len(t, listed, 1)

	var updated resource.Runtime
	require.NoError(t, wsClient.UpdateRuntime(t.Context(), "agent", resource.RuntimeSpec{
		Type:   "fixture",
		Config: runtime.Config{"updated": true},
	}, &updated))
	require.EqualValues(t, 2, updated.Metadata.Generation)
	require.Equal(t, true, updated.Spec.Config["updated"])
	require.NotContains(t, updated.Spec.Config, "large")

	started := make(chan error, 1)
	go func() {
		var out resource.Runtime
		started <- wsClient.StartRuntime(t.Context(), "agent", &out)
	}()
	awaitSignal(t, driver.startEntered, "runtime/start was not dispatched")

	queryCtx, cancelQuery := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelQuery()
	var duringStart resource.Runtime
	require.NoError(t, wsClient.GetRuntime(queryCtx, "agent", &duringStart), "runtime/get must not wait for a slow start")
	var listedDuringStart []resource.Runtime
	require.NoError(t, wsClient.ListRuntimes(queryCtx, resource.RuntimeQuery{}, &listedDuringStart))

	close(driver.startRelease)
	require.NoError(t, <-started)
	require.NoError(t, wsClient.GetRuntime(t.Context(), "agent", &duringStart))
	require.Equal(t, "running", duringStart.Status.State)

	stopped := make(chan error, 1)
	go func() {
		var out resource.Runtime
		stopped <- wsClient.StopRuntime(t.Context(), "agent", &out)
	}()
	awaitSignal(t, driver.stopEntered, "runtime/stop was not dispatched")
	stopQueryCtx, cancelStopQuery := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelStopQuery()
	require.NoError(t, wsClient.GetRuntime(stopQueryCtx, "agent", &duringStart), "runtime/get must not wait for a slow stop")
	close(driver.stopRelease)
	require.NoError(t, <-stopped)

	require.NoError(t, wsClient.DeleteRuntime(t.Context(), "agent"))
	err := wsClient.GetRuntime(t.Context(), "agent", &got)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "not_found", operation.Code)
	require.Equal(t, "resource_not_found", operation.Reason)
}

func TestClientRuntimeRejectsInvalidNamesLocally(t *testing.T) {
	wsClient := newTestClient(t, "ws://127.0.0.1:1/jsonrpc", "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })
	for _, call := range []func() error{
		func() error { return wsClient.GetRuntime(t.Context(), ".", nil) },
		func() error { return wsClient.StartRuntime(t.Context(), "..", nil) },
		func() error { return wsClient.StopRuntime(t.Context(), "", nil) },
		func() error { return wsClient.DeleteRuntime(t.Context(), ".") },
	} {
		err := call()
		var operation *runtime.OperationError
		require.ErrorAs(t, err, &operation)
		require.Equal(t, "invalid_argument", operation.Code)
	}
}

func awaitSignal(t *testing.T, ch chan struct{}, message string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(message)
	}
}
