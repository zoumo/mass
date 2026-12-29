package componentintegration_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func TestPrepareFailureReleasesDataDirectory(t *testing.T) {
	options := massd.Options{
		DataDir: t.TempDir(), ExplicitRuntimesOnly: true, Transport: transport.Options{WriteTimeout: time.Second},
		Runtimes: []massd.RuntimeDeclaration{{Name: "codex", Type: "codex", Config: runtime.Config{}}},
	}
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

func TestDiscoveryWriteFailureRetainsCompletedRegistration(t *testing.T) {
	path := t.TempDir()
	t.Setenv("PATH", path)
	t.Setenv("HOME", t.TempDir())
	for _, cli := range []struct{ name, version string }{
		{"claude", "99.0.0 (Claude Code)"}, {"codex", "codex-cli 99.0.0"},
	} {
		source := fmt.Sprintf("#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = --version ] || exit 79\nprintf x >> '%s'\nprintf '%%s\\n' '%s'\n",
			filepath.Join(path, cli.name+".probes"), cli.version)
		require.NoError(t, os.WriteFile(filepath.Join(path, cli.name), []byte(source), 0o700))
	}
	options := massd.Options{
		DataDir: t.TempDir(), ExplicitRuntimesOnly: true, Transport: transport.Options{WriteTimeout: time.Second},
	}
	first, err := massd.Start(t.Context(), options)
	require.NoError(t, err)
	require.NoError(t, first.Shutdown(t.Context()))
	db, err := sql.Open("sqlite", filepath.Join(options.DataDir, "metadata-authority.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_discovery BEFORE INSERT ON runtime
		WHEN NEW.name = 'codex' BEGIN SELECT RAISE(ABORT, 'registration write rejected'); END`)
	require.NoError(t, err)
	options.ExplicitRuntimesOnly = false
	failed, err := massd.Start(t.Context(), options)
	if failed != nil {
		t.Cleanup(func() { require.NoError(t, failed.Shutdown(context.Background())) })
	}
	require.ErrorContains(t, err, "registration write rejected")
	require.Nil(t, failed)

	meta, err := backend.Open(options.DataDir, options.MetaStore, true)
	require.NoError(t, err)
	before, readErr := meta.GetRuntime("claude")
	_, missingErr := meta.GetRuntime("codex")
	require.NoError(t, meta.Close())
	require.NoError(t, readErr)
	require.ErrorIs(t, missingErr, store.ErrNotFound)
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER fail_discovery")
	require.NoError(t, err)
	instance, err := massd.Start(t.Context(), options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
	rpc, err := client.NewInProcess(instance.Handler().Connect, client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 8,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rpc.Close()) })
	var after resource.Runtime
	require.NoError(t, rpc.GetRuntime(t.Context(), "claude", &after))
	require.Equal(t, before, after)
	after = resource.Runtime{}
	require.NoError(t, rpc.GetRuntime(t.Context(), "codex", &after))
	require.Equal(t, "stopped", after.Status.State)
	for name, expected := range map[string]string{"claude": "x", "codex": "xx"} {
		data, err := os.ReadFile(filepath.Join(path, name+".probes"))
		require.NoError(t, err)
		require.Equal(t, expected, string(data))
	}
}
