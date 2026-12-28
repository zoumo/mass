package core_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func TestSupervisorConfigAtomicSave(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o700))
	coreDir, source := filepath.Join(dir, "core"), filepath.Join(dir, "seed.yaml")
	const origin = "http://127.0.0.1:24370"
	seed := "dataDir: ./core\nmassd:\n  endpoint: ws://127.0.0.1:9/jsonrpc\n"
	var held *os.File
	config, err := coreserver.OpenComponentConfig(coreDir, source, seed, origin, func(path string) error {
		held, err = childproc.LockFile(path)
		return err
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if held != nil {
			require.NoError(t, held.Close())
		}
	})
	loaded, err := config.Begin("fixture")
	require.NoError(t, err)
	require.EqualValues(t, 1, loaded.ComponentConfigRevision)
	require.NoError(t, config.Finish(loaded.ComponentConfigRevision, ""))

	denied := coreserver.WithOfflineComponentConfig(coreDir, source, seed, origin, func(*coreserver.ComponentConfig) error {
		return errors.New("offline writer unexpectedly entered")
	})
	require.ErrorIs(t, denied, childproc.ErrLockHeld)

	expected := uint64(1)
	results := make(chan error, 2)
	var writes sync.WaitGroup
	for _, modelName := range []string{"alpha", "beta"} {
		writes.Go(func() {
			_, err := config.Save(corehttp.ConfigUpdate{
				ExpectedRevision: &expected, ConfigYAML: seed + "sessions:\n  issue:\n    model: " + modelName + "\n",
			})
			results <- err
		})
	}
	writes.Wait()
	close(results)
	var wins, conflicts int
	for err := range results {
		if err == nil {
			wins++
			continue
		}
		var problem *model.Error
		require.ErrorAs(t, err, &problem)
		require.Equal(t, "conflict", problem.Code)
		conflicts++
	}
	require.Equal(t, 1, wins)
	require.Equal(t, 1, conflicts)
	saved := config.Read()
	require.EqualValues(t, 2, saved.SavedRevision)
	require.EqualValues(t, 1, saved.AppliedRevision)
	require.True(t, saved.PendingRestart)
	require.NotEqual(t, strings.Contains(saved.ConfigYAML, "model: alpha"), strings.Contains(saved.ConfigYAML, "model: beta"))
	_, err = config.Save(corehttp.ConfigUpdate{ExpectedRevision: &saved.SavedRevision, ConfigYAML: seed + "---\nunknown: document\n"})
	require.Error(t, err)
	require.Equal(t, saved, config.Read())
	_, err = config.SealForApply(saved.SavedRevision)
	require.NoError(t, err)
	_, err = config.Save(corehttp.ConfigUpdate{ExpectedRevision: &saved.SavedRevision, ConfigYAML: seed})
	require.ErrorContains(t, err, "applying")

	require.NoError(t, held.Close())
	held = nil
	require.NoError(t, coreserver.WithOfflineComponentConfig(coreDir, source, "", origin, func(offline *coreserver.ComponentConfig) error {
		view := offline.Read()
		require.Zero(t, view.AppliedRevision)
		require.Equal(t, saved.SavedRevision, view.SavedRevision)
		require.Equal(t, saved.ConfigYAML, view.ConfigYAML)
		require.Equal(t, saved.LastEffectiveRevision, view.LastEffectiveRevision)
		return nil
	}))
}
