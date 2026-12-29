package massd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func TestRuntimeDeclarationsRestart(t *testing.T) {
	options := Options{DataDir: t.TempDir(), ExplicitRuntimesOnly: true, Transport: transport.Options{WriteTimeout: time.Second}}
	open := func(entries ...RuntimeDeclaration) *Instance {
		t.Helper()
		options.Runtimes = entries
		instance, err := Start(t.Context(), options)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
		return instance
	}
	codex := RuntimeDeclaration{Name: "codex", Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": "unix:///tmp/private.sock"}}}
	worker := RuntimeDeclaration{Name: "worker", Type: "claude", Config: runtime.Config{"launch": map[string]any{
		"executable": "/opt/claude", "args": []any{"first", "second"},
	}}}
	first := open(codex, worker)
	builtin, err := first.service.GetRuntime("codex")
	require.NoError(t, err)
	require.Equal(t, agent.PermissionPresetFullAccess, builtin.Spec.PermissionPreset)
	require.Equal(t, codex.Config, builtin.Spec.Config)
	custom, err := first.service.GetRuntime("worker")
	require.NoError(t, err)
	require.Empty(t, custom.Spec.PermissionPreset)
	require.Equal(t, worker.Config, custom.Spec.Config)
	custom.Spec.PermissionPreset = agent.PermissionPresetFullAccess
	custom, err = first.service.UpdateRuntime("worker", custom.Spec)
	require.NoError(t, err)
	before, err := first.service.ListRuntimes(resource.RuntimeQuery{})
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.NoError(t, first.Shutdown(t.Context()))

	second := open(worker, codex)
	after, err := second.service.ListRuntimes(resource.RuntimeQuery{})
	require.NoError(t, err)
	require.ElementsMatch(t, before, after)
	builtin.Spec.Config = runtime.Config{}
	manual, err := second.service.UpdateRuntime("codex", builtin.Spec)
	require.NoError(t, err)
	require.NoError(t, second.Shutdown(t.Context()))

	newEntry := RuntimeDeclaration{Name: "another", Type: "codex", Config: runtime.Config{}}
	for _, tc := range []struct {
		entry RuntimeDeclaration
		field string
	}{
		{codex, "config conflicts"},
		{RuntimeDeclaration{Name: "worker", Type: "codex", Config: worker.Config}, "type conflicts"},
		{RuntimeDeclaration{Name: "worker", Type: "claude", Config: runtime.Config{"launch": map[string]any{
			"executable": "/opt/claude", "args": []any{"second", "first"},
		}}}, "config conflicts"},
		{newEntry, "name: duplicate"},
		{RuntimeDeclaration{Name: "bad", Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": "unix://private"}}}, "config.connect"},
	} {
		options.Runtimes = []RuntimeDeclaration{newEntry, tc.entry}
		_, err = Start(t.Context(), options)
		require.ErrorContains(t, err, "runtimes[1]."+tc.field)
		require.NotContains(t, err.Error(), "private")
	}
	last := open()
	remaining, err := last.service.ListRuntimes(resource.RuntimeQuery{})
	require.NoError(t, err)
	require.Len(t, remaining, 2)
	require.Contains(t, remaining, manual)
	require.Contains(t, remaining, custom)
}

type closeCounter struct {
	closed int
	err    error
}

type delayedShutdown struct{}

func (*delayedShutdown) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (c *closeCounter) Close() error {
	c.closed++
	return c.err
}

func TestStoreOwnershipRetainedForUnsettledService(t *testing.T) {
	first, second := &closeCounter{}, &closeCounter{}
	settled, err := settleService(t.Context(), &delayedShutdown{}, 20*time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, settled)
	require.NoError(t, closeStores(settled, first, second))
	require.Zero(t, first.closed, "Store ownership must remain held while settlement is active")
	require.Zero(t, second.closed)

	require.NoError(t, closeStores(true, first, second))
	require.Equal(t, 1, first.closed)
	require.Equal(t, 1, second.closed)

	first.err = errors.New("first close failed")
	second.err = errors.New("second close failed")
	err = closeStores(true, first, second)
	require.ErrorContains(t, err, "first close failed")
	require.ErrorContains(t, err, "second close failed")
}
