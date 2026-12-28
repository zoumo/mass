//go:build darwin || linux

package unixsocket

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func shortDirectory(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks("/tmp")
	require.NoError(t, err)
	t.Setenv("GOTMPDIR", base)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

func TestUnixSocketOwnerAndCleanup(t *testing.T) {
	path := filepath.Join(shortDirectory(t), "massd.sock")
	listener, err := Listen(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, os.ModeSocket|0o600, info.Mode())
	require.ErrorContains(t, checkSocket(info, uint32(os.Geteuid())+1), "owned by the effective user")
	_, err = Listen(path)
	require.Error(t, err)
	stillBound, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(info, stillBound))

	conn, err := DialContext(t.Context(), path)
	require.NoError(t, err)
	defer conn.Close()
	require.ErrorContains(t, requirePeer(conn.(*net.UnixConn), uint32(os.Geteuid())+1), "peer UID")
	accepted, err := listener.Accept()
	require.NoError(t, err)
	defer accepted.Close()
	require.ErrorContains(t, requirePeer(accepted.(*net.UnixConn), uint32(os.Geteuid())+1), "peer UID")
	require.NoError(t, listener.Close())
	require.NoFileExists(t, path)
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestUnixSocketUnsafePaths(t *testing.T) {
	dir := shortDirectory(t)
	socket := filepath.Join(dir, "massd.sock")
	for _, invalid := range []string{"relative.sock", dir + "/../massd.sock", dir + "/nul\x00", "/" + strings.Repeat("a", 120)} {
		_, err := Listen(invalid)
		require.ErrorContains(t, err, "socket path")
	}
	require.NoError(t, os.Chmod(dir, 0o750))
	_, err := Listen(socket)
	require.ErrorContains(t, err, "mode 0700")
	require.NoError(t, os.Chmod(dir, 0o700))

	realDir := filepath.Join(dir, "real")
	require.NoError(t, os.Mkdir(realDir, 0o700))
	alias := filepath.Join(dir, "alias")
	require.NoError(t, os.Symlink(realDir, alias))
	_, err = Listen(filepath.Join(alias, "massd.sock"))
	require.ErrorContains(t, err, "untrusted socket directory")

	listener, err := Listen(socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	require.NoError(t, os.Chmod(socket, 0o660))
	_, err = DialContext(t.Context(), socket)
	require.ErrorContains(t, err, "mode 0600")
	link := filepath.Join(dir, "link.sock")
	require.NoError(t, os.Symlink(socket, link))
	_, err = DialContext(t.Context(), link)
	require.ErrorContains(t, err, "mode 0600")

	require.NoError(t, os.Rename(socket, filepath.Join(dir, "moved.sock")))
	require.NoError(t, os.WriteFile(socket, []byte("keep"), 0o600))
	require.ErrorContains(t, listener.Close(), "socket was replaced")
	replacement, err := os.ReadFile(socket)
	require.NoError(t, err)
	require.Equal(t, "keep", string(replacement))
}
