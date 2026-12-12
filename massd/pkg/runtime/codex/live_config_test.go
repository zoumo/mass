package codex

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestLiveSessionConfigurationExperimentalUnavailable(t *testing.T) {
	driver, cwd, _ := newCodexMCPDriverTestPeer(t, false)
	_, err := driver.Open(t.Context(), runtime.Address{Namespace: "one", SessionName: "config"}, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: cwd}})
	require.NoError(t, err)
	change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "literal"}
	receipt, err := driver.Current.SetConfig(t.Context(), change)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "unsupported", public.Code)
	require.Equal(t, "set_config_unsupported", public.Reason)
	require.Equal(t, change, receipt.Change)
	require.Equal(t, runtime.Bool(false), receipt.Acceptance.Sent)
	require.Nil(t, receipt.Acceptance.NativeAccepted)
	require.NoError(t, driver.Current.Close(t.Context()))
}
