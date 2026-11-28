package cua

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCredentialFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.token")
	require.NoError(t, os.WriteFile(path, []byte("fixture-access-token\n"), 0o600))
	token, err := readToken(path)
	require.NoError(t, err)
	require.Equal(t, "fixture-access-token", token)

	symlink := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(path, symlink))
	_, err = readToken(symlink)
	require.ErrorContains(t, err, "cannot open")
	require.NoError(t, os.Chmod(path, 0o644))
	_, err = readToken(path)
	require.ErrorContains(t, err, "owner-only permissions")
	require.NoError(t, os.Chmod(path, 0o600))
	require.NoError(t, os.WriteFile(path, []byte("fixture-access-token\nsecond-line"), 0o600))
	_, err = readToken(path)
	require.ErrorContains(t, err, "one non-empty token")
}
