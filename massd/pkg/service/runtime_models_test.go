package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type listingProvider struct {
	agent.Core
	started chan struct{}
	stopped chan struct{}
	entered chan agent.ListModelsOptions
	release chan struct{}
}

func (provider *listingProvider) Start(context.Context) (agent.Capabilities, error) {
	close(provider.started)
	return agent.Capabilities{}, nil
}

func (provider *listingProvider) Wait(ctx context.Context) error {
	select {
	case <-provider.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (provider *listingProvider) Stop(context.Context) error {
	close(provider.stopped)
	return nil
}

func (provider *listingProvider) ListModels(ctx context.Context, options agent.ListModelsOptions) (agent.ModelCatalog, error) {
	provider.entered <- options
	select {
	case <-provider.release:
		return agent.ModelCatalog{Models: []agent.Model{{ID: "active"}}}, nil
	case <-ctx.Done():
		return agent.ModelCatalog{}, ctx.Err()
	}
}

type listingFactory struct{ provider agent.Core }

func (listingFactory) Validate(runtime.Config) error { return nil }

func (listingFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (factory listingFactory) New(string, runtime.Config) (runtime.Core, error) {
	return agentrelay.NewCore(factory.provider, agentrelay.Options{}), nil
}

func TestListRuntimeModelsSharesStartAndDrainsBeforeStop(t *testing.T) {
	provider := &listingProvider{
		started: make(chan struct{}), stopped: make(chan struct{}),
		entered: make(chan agent.ListModelsOptions, 2), release: make(chan struct{}),
	}
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	svc := service.NewWithOptions(stores.Meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": listingFactory{provider}}), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, stores.Close())
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	leaderCtx, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	canceled, cancelBeforeStart := context.WithCancel(ctx)
	cancelBeforeStart()
	_, err = svc.ListRuntimeModels(canceled, "agent", false)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-provider.started:
		t.Fatal("a canceled caller started the Runtime")
	default:
	}

	type callResult struct {
		catalog resource.RuntimeModelCatalog
		err     error
	}
	list := func(ctx context.Context) <-chan callResult {
		result := make(chan callResult, 1)
		go func() {
			catalog, err := svc.ListRuntimeModels(ctx, "agent", true)
			result <- callResult{catalog, err}
		}()
		return result
	}
	leader, follower := list(leaderCtx), list(ctx)
	for range 2 {
		select {
		case options := <-provider.entered:
			require.True(t, options.Refresh)
		case <-ctx.Done():
			t.Fatal("concurrent caller did not reach the active Core", ctx.Err())
		}
	}
	state, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", state.Status.State)
	cancelLeader()
	require.ErrorIs(t, (<-leader).err, context.Canceled)

	stopped := make(chan error, 1)
	go func() {
		_, err := svc.StopRuntime(ctx, "agent")
		stopped <- err
	}()
	require.Eventually(t, func() bool {
		current, err := svc.GetRuntime("agent")
		return err == nil && current.Status.State == "stopping"
	}, time.Second, 5*time.Millisecond)
	_, err = svc.ListRuntimeModels(ctx, "agent", false)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	select {
	case <-provider.stopped:
		t.Fatal("Stop released the Core while a listing was in flight")
	default:
	}
	close(provider.release)
	result := <-follower
	require.NoError(t, result.err)
	require.Equal(t, resource.RuntimeModelCatalog{
		Status: resource.RuntimeModelsAvailable, Models: []agent.Model{{ID: "active"}},
	}, result.catalog)
	require.NoError(t, <-stopped)
	state, err = svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", state.Status.State)
}
