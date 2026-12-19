package componentintegration_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/service"
)

func TestRuntimeCanStartAfterReplacingPersistedLegacyEnvironment(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	_, err = st.Meta.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{
			"executable": "/agent", "env": map[string]any{"SETTING": "legacy"},
		}}},
		Status: resource.RuntimeStatus{State: "stopped"},
	})
	require.NoError(t, err)

	ctx := context.Background()
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": claude.Factory{}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(ctx)) })
	_, err = svc.StartRuntime(ctx, "agent")
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	require.ErrorIs(t, err, runtime.ErrResourcesReleased)
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{
		"executable": "/agent", "env": []any{map[string]any{"name": "SETTING", "value": "updated"}},
	}}})
	require.NoError(t, err)
	started, err := svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	require.Equal(t, "running", started.Status.State)
}
