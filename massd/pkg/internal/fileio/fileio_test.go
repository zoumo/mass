package fileio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceBytesCleansTempFileAfterRenameFailure(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "destination")
	require.NoError(t, os.Mkdir(destination, 0o700))
	record := filepath.Join(destination, "existing.json")
	require.NoError(t, os.WriteFile(record, []byte(`{"id":"existing"}`), 0o600))

	var renameErr *os.LinkError
	require.ErrorAs(t, ReplaceBytes(destination, []byte(`{"id":"new"}`)), &renameErr)
	require.Equal(t, "rename", renameErr.Op)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "destination", entries[0].Name())
	saved, err := os.ReadFile(record)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"existing"}`, string(saved))
}
