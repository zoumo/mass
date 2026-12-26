package storage

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBoardRevisionAndRowsShareSnapshot(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(t.Context(), Config{
		DataDir: dir, RouterWorkspace: filepath.Join(dir, "router-workspace"),
	}, OpenOptions{})
	require.NoError(t, err)
	defer store.Close()
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO work_items(type,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES('issue','before','','active',1,'issue','created','created')`)
	require.NoError(t, err)
	dsn := url.URL{Scheme: "file", Path: filepath.Join(dir, "core.sqlite")}
	writer, err := sql.Open("sqlite", dsn.String())
	require.NoError(t, err)
	defer writer.Close()
	var before string
	require.NoError(t, store.ReadBoard(t.Context(), func(_ *sql.Tx, revision string) error {
		before = revision
		return nil
	}))
	require.NoError(t, store.ReadBoard(t.Context(), func(tx *sql.Tx, revision string) error {
		require.Equal(t, before, revision)
		_, err := writer.ExecContext(t.Context(), `UPDATE work_items SET title='after'`)
		require.NoError(t, err)
		var title string
		require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT title FROM work_items`).Scan(&title))
		require.Equal(t, "before", title)
		return nil
	}))
	require.NoError(t, store.ReadBoard(t.Context(), func(tx *sql.Tx, revision string) error {
		require.NotEqual(t, before, revision)
		var title string
		require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT title FROM work_items`).Scan(&title))
		require.Equal(t, "after", title)
		return nil
	}))
	require.NoError(t, store.ReadBoard(t.Context(), func(tx *sql.Tx, revision string) error {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := store.DB().ExecContext(ctx, `UPDATE work_items SET title='Core write'`)
		require.NoError(t, err)
		var title string
		require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT title FROM work_items`).Scan(&title))
		require.Equal(t, "after", title)
		before = revision
		return nil
	}))
	require.NoError(t, store.ReadBoard(t.Context(), func(tx *sql.Tx, revision string) error {
		require.NotEqual(t, before, revision)
		var title string
		require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT title FROM work_items`).Scan(&title))
		require.Equal(t, "Core write", title)
		return nil
	}))
}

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
