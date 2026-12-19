package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type staleRuntimeMetaStore struct {
	metastore.MetaStore
	snapshot *resource.Runtime
}

func (meta *staleRuntimeMetaStore) GetRuntime(name string) (resource.Runtime, error) {
	if snapshot := meta.snapshot; snapshot != nil && snapshot.Metadata.Name == name {
		meta.snapshot = nil
		return *snapshot, nil
	}
	return meta.MetaStore.GetRuntime(name)
}

func TestStartRuntimeRejectsStaleIdentity(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		replacement string
	}{
		{name: "deleted"},
		{name: "replaced", replacement: "stopped"},
		{name: "replacement already running", replacement: "running"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			stores, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, stores.Close()) })
			meta := &staleRuntimeMetaStore{MetaStore: stores.Meta}
			driver := &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}
			registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
				"fixture": pendingCloseFactory{driver: driver},
			})
			svc := NewWithOptions(meta, stores.Events, registry, Options{})
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, svc.Shutdown(ctx))
			})

			ctx := t.Context()
			spec := resource.Runtime{
				Metadata: resource.Metadata{Name: "agent"},
				Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
			}
			original, err := svc.CreateRuntime(spec)
			require.NoError(t, err)
			require.NoError(t, svc.DeleteRuntime("agent"))

			var replacement resource.Runtime
			if scenario.replacement != "" {
				replacement, err = svc.CreateRuntime(spec)
				require.NoError(t, err)
			}
			if scenario.replacement == "running" {
				_, err = svc.StartRuntime(ctx, "agent")
				require.NoError(t, err)
			}

			meta.snapshot = &original
			_, err = svc.StartRuntime(ctx, "agent")
			require.ErrorIs(t, err, store.ErrNotFound)

			if scenario.replacement == "" {
				replacement, err = svc.CreateRuntime(spec)
				require.NoError(t, err)
			} else {
				current, err := svc.GetRuntime("agent")
				require.NoError(t, err)
				require.Equal(t, scenario.replacement, current.Status.State)
			}
			require.NotEqual(t, original.Metadata.UID, replacement.Metadata.UID)
			running, err := svc.StartRuntime(ctx, "agent")
			require.NoError(t, err)
			require.Equal(t, replacement.Metadata.UID, running.Metadata.UID)
			require.Equal(t, "running", running.Status.State)
		})
	}
}
