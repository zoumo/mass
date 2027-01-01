package client_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestInitialSessionConfigurationClientRejectsInvalidBeforeRequest(t *testing.T) {
	c, err := client.New("ws://127.0.0.1:1/jsonrpc", "", client.Options{
		WriteTimeout:              time.Second,
		SubscriptionQueueCapacity: 1,
	})
	require.NoError(t, err)
	defer c.Close()
	for _, bad := range []string{"nul\x00", string([]byte{0xff})} {
		for _, config := range []*runtime.InitialSessionConfig{{Model: bad}, {Effort: bad}} {
			metadata := resource.Metadata{Namespace: "demo", Name: "configured"}
			spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work", Config: config}
			require.Error(t, rpcfixture.DiscardResult(c.CreateSessionV7(t.Context(), resource.Session{Metadata: metadata, Spec: spec})))
			require.Error(t, rpcfixture.DiscardResult(c.ImportSessionV7(t.Context(), metadata, spec, "native")))
		}
	}
}
