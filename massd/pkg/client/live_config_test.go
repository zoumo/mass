package client_test

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
)

type liveConfigClientAPI struct {
	transport.API
	calls atomic.Int32
}

func (a *liveConfigClientAPI) SetSessionConfig(_ context.Context, _ resource.SessionRef, change runtime.ConfigChange) (resource.ConfigUpdated, error) {
	a.calls.Add(1)
	return resource.ConfigUpdated{Receipt: runtime.ConfigReceipt{
		Change:      change,
		Acceptance:  runtime.Acceptance{Sent: runtime.Bool(true)},
		Persistence: runtime.ConfigPersistenceNotAttempted,
	}}, &runtime.OperationError{
		Code:    "outcome_unknown",
		Reason:  "set_config_unknown",
		Message: "do not resend",
	}
}

func TestLiveSessionConfigurationClientValidationAndNoRetry(t *testing.T) {
	api := &liveConfigClientAPI{}
	server, err := transport.New(api, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		server.Shutdown()
		httpServer.Close()
	})
	c, err := client.New(websocketURL(httpServer), "", client.Options{
		WriteTimeout:              time.Second,
		SubscriptionQueueCapacity: 1,
	})
	require.NoError(t, err)
	defer c.Close()
	ref := resource.SessionRef{SessionID: "native"}
	for _, change := range []runtime.ConfigChange{{ID: "future", Value: "x"}, {ID: agent.ConfigModel}, {ID: agent.ConfigModel, Value: "bad\x00"}, {ID: agent.ConfigEffort, Value: string([]byte{0xff})}} {
		require.Error(t, c.SetSessionConfig(context.Background(), ref, change, nil))
	}
	require.Zero(t, api.calls.Load())
	var updated resource.ConfigUpdated
	err = c.SetSessionConfig(t.Context(), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "default"}, &updated)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "outcome_unknown", public.Code)
	require.Equal(t, "set_config_unknown", public.Reason)
	require.Equal(t, agent.ConfigModel, updated.Receipt.Change.ID)
	require.Equal(t, "default", updated.Receipt.Change.Value)
	require.Equal(t, runtime.Bool(true), updated.Receipt.Acceptance.Sent)
	require.EqualValues(t, 1, api.calls.Load())
}
