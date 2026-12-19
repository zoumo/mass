package componentintegration_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func TestPrepareFailureReleasesDataDirectory(t *testing.T) {
	options := massd.Options{DataDir: t.TempDir(), Transport: transport.Options{WriteTimeout: time.Second}}
	first, err := massd.Start(t.Context(), options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Shutdown(context.Background())) })
	require.NoError(t, first.Shutdown(t.Context()))

	meta, err := backend.Open(options.DataDir, options.MetaStore, false)
	require.NoError(t, err)
	metaOpen := true
	t.Cleanup(func() {
		if metaOpen {
			require.NoError(t, meta.Close())
		}
	})
	r, err := meta.GetRuntime("codex")
	require.NoError(t, err)
	r.Status.State = "running"
	_, err = meta.UpdateRuntime(r)
	require.NoError(t, err)
	require.NoError(t, meta.Close())
	metaOpen = false

	db, err := sql.Open("sqlite", filepath.Join(options.DataDir, "metadata-authority.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_prepare BEFORE UPDATE ON runtime
		WHEN NEW.state = 'unknown' BEGIN SELECT RAISE(ABORT, 'prepare write rejected'); END`)
	require.NoError(t, err)
	failed, err := massd.Start(t.Context(), options)
	if failed != nil {
		t.Cleanup(func() { require.NoError(t, failed.Shutdown(context.Background())) })
	}
	require.ErrorContains(t, err, "prepare write rejected")
	require.Nil(t, failed)

	_, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_prepare`)
	require.NoError(t, err)
	instance, err := massd.Start(t.Context(), options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
	rpc, err := client.NewInProcess(instance.Handler().Connect, client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 8,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rpc.Close()) })
	require.NoError(t, rpc.GetRuntime(t.Context(), "codex", &r))
	require.Equal(t, "unknown", r.Status.State)
}
