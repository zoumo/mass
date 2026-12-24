package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAllowsMCPBridgeTempFiles(t *testing.T) {
	baseCfg := func(dir string) Config {
		return Config{
			DataDir:           dir,
			RouterWorkspace:   filepath.Join(dir, "router-workspace"),
			CredentialsDir:    "credentials",
			EmbeddedMassdDir:  "massd",
			MCPCredentialsDir: "mcp-credentials",
		}
	}

	t.Run("regular temp file allowed", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp-bridge-123456"), []byte("{}\n"), 0o600))
		store, err := Open(t.Context(), baseCfg(dir), OpenOptions{})
		require.NoError(t, err)
		require.NoError(t, store.Close())
	})

	t.Run("symlink temp file rejected", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "target")
		require.NoError(t, os.WriteFile(target, []byte("{}\n"), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, ".mcp-bridge-symlink")))
		_, err := Open(t.Context(), baseCfg(dir), OpenOptions{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "non-regular Core file")
	})

	t.Run("unrelated file still rejected", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "stray.txt"), []byte("x"), 0o600))
		_, err := Open(t.Context(), baseCfg(dir), OpenOptions{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "use a new empty Superagent data directory")
	})

	t.Run("bare temp prefix rejected", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp-bridge-"), []byte("x"), 0o600))
		_, err := Open(t.Context(), baseCfg(dir), OpenOptions{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "use a new empty Superagent data directory")
	})
}
