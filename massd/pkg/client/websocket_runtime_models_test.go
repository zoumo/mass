package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type modelCatalogPeer struct {
	url    string
	lists  atomic.Int32
	closed chan struct{}
}

func newModelCatalogPeer(t *testing.T, replies ...string) *modelCatalogPeer {
	t.Helper()
	peer := &modelCatalogPeer{closed: make(chan struct{})}
	notifyClosed := sync.OnceFunc(func() { close(peer.closed) })
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() {
			_ = conn.Close()
			notifyClosed()
		}()
		for {
			var req struct {
				ID     json.RawMessage
				Method string
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			var response string
			switch req.Method {
			case "initialize":
				response = `"result":{"userAgent":"fixture","codexHome":"/fixture","platformFamily":"unix","platformOs":"test"}`
			case "initialized":
				continue
			case "model/list":
				index := int(peer.lists.Add(1)) - 1
				if index >= len(replies) {
					t.Error("unexpected native model/list")
					return
				}
				response = replies[index]
			default:
				t.Errorf("unexpected native method %q", req.Method)
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"id":`+string(req.ID)+","+response+"}")); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	peer.url = websocketURL(server)
	return peer
}

func TestClientListRuntimeModelsWithNativePeer(t *testing.T) {
	first := newModelCatalogPeer(t,
		`"result":{"data":[{"id":"catalog-id","model":"first","displayName":"First","description":"Native description","isDefault":true,"defaultReasoningEffort":"high","supportedReasoningEfforts":[{"reasoningEffort":"high","description":"Native effort"}]}]}`,
		`"error":{"code":-32000,"message":"private native diagnostic"}`,
		`"result":{"data":[]}`,
	)
	next := newModelCatalogPeer(t,
		`"result":{"data":[{"model":"next"}]}`,
		`"error":{"code":-32601,"message":"private method diagnostic"}`,
	)
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	svc := service.NewWithOptions(stores.Meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}}), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, stores.Close())
	})
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	t.Cleanup(endpoint.Shutdown)
	server := httptest.NewServer(endpoint)
	t.Cleanup(server.Close)
	ws := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { require.NoError(t, ws.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	spec := func(peer *modelCatalogPeer) resource.RuntimeSpec {
		return resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": peer.url}}}
	}
	require.NoError(t, ws.CreateRuntime(ctx, resource.Runtime{
		Metadata: resource.Metadata{Name: "models"},
		Spec:     spec(first),
	}, nil))
	var state resource.Runtime
	require.NoError(t, ws.GetRuntime(ctx, "models", &state))
	require.Equal(t, "stopped", state.Status.State)
	require.Zero(t, first.lists.Load())

	expected := resource.RuntimeModelCatalog{Status: resource.RuntimeModelsAvailable, Models: []agent.Model{{
		ID: "first", Name: "First", Description: "Native description", IsDefault: true,
		DefaultReasoningEffort: "high", ReasoningEfforts: []agent.ReasoningEffort{{ID: "high", Description: "Native effort"}},
	}}}
	list := func(refresh bool, expected resource.RuntimeModelCatalog) {
		t.Helper()
		var got resource.RuntimeModelCatalog
		require.NoError(t, ws.ListRuntimeModels(ctx, "models", refresh, &got))
		require.Equal(t, expected, got)
	}
	list(false, expected)
	list(false, expected)
	require.EqualValues(t, 1, first.lists.Load())
	require.NoError(t, ws.GetRuntime(ctx, "models", &state))
	require.Equal(t, "running", state.Status.State)

	require.NoError(t, ws.UpdateRuntime(ctx, "models", spec(next), nil))
	var raw json.RawMessage
	require.NoError(t, ws.ListRuntimeModels(ctx, "models", true, &raw))
	require.JSONEq(t, `{"status":"unavailable"}`, string(raw))
	list(false, expected)
	require.EqualValues(t, 2, first.lists.Load())
	require.Zero(t, next.lists.Load())
	raw = nil
	require.NoError(t, ws.ListRuntimeModels(ctx, "models", true, &raw))
	require.JSONEq(t, `{"status":"available","models":[]}`, string(raw))
	list(false, resource.RuntimeModelCatalog{Status: resource.RuntimeModelsAvailable, Models: []agent.Model{}})
	require.EqualValues(t, 3, first.lists.Load())

	state = resource.Runtime{}
	require.NoError(t, ws.GetRuntime(ctx, "models", &state))
	require.EqualValues(t, 2, state.Metadata.Generation)
	require.EqualValues(t, 1, state.Status.AppliedGeneration)
	require.NoError(t, ws.StopRuntime(ctx, "models", nil))
	awaitSignal(t, first.closed, "old native connection did not close")
	require.NoError(t, ws.StartRuntime(ctx, "models", nil))
	require.Zero(t, next.lists.Load(), "runtime/start must not enumerate")
	list(false, resource.RuntimeModelCatalog{Status: resource.RuntimeModelsAvailable, Models: []agent.Model{{ID: "next"}}})
	raw = nil
	require.NoError(t, ws.ListRuntimeModels(ctx, "models", true, &raw))
	require.JSONEq(t, `{"status":"unsupported"}`, string(raw))
	require.EqualValues(t, 2, next.lists.Load())
	require.NoError(t, ws.StopRuntime(ctx, "models", nil))
	awaitSignal(t, next.closed, "replacement native connection did not close")
}
