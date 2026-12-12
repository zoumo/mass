package cursorkeys

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConcurrentInitializationPublishesOneKeyPair(t *testing.T) {
	root := t.TempDir()
	_, err := Load(root, true)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoFileExists(t, filepath.Join(root, fileName))
	// A writer interrupted before publication leaves no authoritative key file.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".cursor-keys-interrupted"), []byte("incomplete"), 0o600))

	const callers = 16
	var (
		wg      sync.WaitGroup
		results [callers]Keys
		errors  [callers]error
	)
	start := make(chan struct{})
	for i := range results {
		wg.Go(func() {
			<-start
			results[i], errors[i] = Load(root, false)
		})
	}
	close(start)
	wg.Wait()

	saved, err := Load(root, true)
	require.NoError(t, err)
	require.NotEqual(t, saved.SessionList, saved.EventHistory)
	for i, keys := range results {
		require.NoError(t, errors[i])
		require.Equal(t, saved, keys)
	}
	info, err := os.Stat(filepath.Join(root, fileName))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestKeyLossCannotReinitializeExistingAuthority(t *testing.T) {
	for _, name := range []string{".store.json", "history.sqlite", "sessions/default/demo/eventlogs/id-bmF0aXZl/identity.json"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte("existing authority"), 0o600))
			_, err := Load(root, false)
			require.ErrorContains(t, err, "missing cursor keys")
			require.NoFileExists(t, filepath.Join(root, fileName))
			original, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "existing authority", string(original))
		})
	}
}

func TestInvalidKeysAreNeverReplaced(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, fileName)
	content := []byte(`{"sessionList":"bad","eventHistory":"bad"}`)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	for _, readOnly := range []bool{true, false} {
		_, err := Load(root, readOnly)
		require.ErrorContains(t, err, "invalid cursor keys")
	}
	actual, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, actual)
}
