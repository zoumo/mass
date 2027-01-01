package componentintegration_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func openV7Endpoint(t *testing.T, authority string, factories map[string]runtime.CoreFactory) string {
	t.Helper()
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, history.Close()) })
	svc := service.NewWithOptions(meta, history, runtime.NewCoreRegistry(factories), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	require.NoError(t, svc.Prepare(t.Context()))
	server, err := transport.New(svc, transport.Options{WriteTimeout: time.Second, ServerVersion: "test"})
	require.NoError(t, err)
	endpoint := httptest.NewServer(server)
	t.Cleanup(endpoint.Close)
	t.Cleanup(server.Shutdown)
	return "ws" + strings.TrimPrefix(endpoint.URL, "http") + rpcwire.WebSocketPath
}

func openV7Client(t *testing.T, endpoint string) *client.Client {
	t.Helper()
	peer, err := client.New(endpoint, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	return peer
}
