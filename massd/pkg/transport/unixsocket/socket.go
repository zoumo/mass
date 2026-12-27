//go:build darwin || linux

package unixsocket

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

func ValidatePath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" ||
		len(path) >= len(unix.RawSockaddrUnix{}.Path) || strings.ContainsRune(path, 0) {
		return errors.New("socket path must be a clean absolute filesystem path that fits sockaddr_un")
	}
	return nil
}

func Listen(path string) (net.Listener, error) {
	listener, _, err := listen(path, false)
	return listener, err
}

func ListenRetained(path string) (net.Listener, os.FileInfo, error) {
	return listen(path, true)
}

func listen(path string, retain bool) (net.Listener, os.FileInfo, error) {
	uid := uint32(os.Geteuid())
	if err := checkDirectory(path, uid); err != nil {
		return nil, nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	listener.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, errors.Join(err, listener.Close())
	}
	if info.Mode().Type() != os.ModeSocket || owner(info) != uid {
		return nil, nil, errors.Join(errors.New("new socket must be owned by the effective user"), listener.Close())
	}
	closeOwned := sync.OnceValue(func() error {
		closeErr := listener.Close()
		current, statErr := os.Lstat(path)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			return closeErr
		case statErr != nil:
			return errors.Join(closeErr, statErr)
		case !os.SameFile(info, current):
			return errors.Join(closeErr, errors.New("socket was replaced; leaving replacement in place"))
		default:
			return errors.Join(closeErr, os.Remove(path))
		}
	})
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, nil, errors.Join(err, closeOwned())
	}
	closeSocket := closeOwned
	if retain {
		closeSocket = sync.OnceValue(listener.Close)
	}
	return &userListener{listener: listener, uid: uid, closeOwned: closeSocket}, info, nil
}

type userListener struct {
	listener   *net.UnixListener
	uid        uint32
	closeOwned func() error
}

func (listener *userListener) Accept() (net.Conn, error) {
	for {
		conn, err := listener.listener.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if requirePeer(conn, listener.uid) == nil {
			return conn, nil
		}
		_ = conn.Close()
	}
}

func (listener *userListener) Close() error { return listener.closeOwned() }

func (listener *userListener) Addr() net.Addr { return listener.listener.Addr() }

func DialContext(ctx context.Context, path string) (net.Conn, error) {
	uid := uint32(os.Geteuid())
	if err := checkDirectory(path, uid); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := checkSocket(info, uid); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := requirePeer(conn.(*net.UnixConn), uid); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func checkSocket(info os.FileInfo, uid uint32) error {
	if info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0o600 || owner(info) != uid {
		return errors.New("socket must be a mode 0600 Unix socket owned by the effective user")
	}
	return nil
}

func owner(info os.FileInfo) uint32 { return info.Sys().(*syscall.Stat_t).Uid }

func checkDirectory(path string, uid uint32) error {
	if err := ValidatePath(path); err != nil {
		return err
	}
	parent := filepath.Dir(path)
	var directories []string
	for dir := parent; ; dir = filepath.Dir(dir) {
		directories = append(directories, dir)
		if dir == "/" {
			break
		}
	}
	for index, dir := range slices.Backward(directories) {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		ownerUID := owner(info)
		if !info.IsDir() || (ownerUID != 0 && ownerUID != uid) ||
			(info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return fmt.Errorf("untrusted socket directory: %s", dir)
		}
		if index == 0 && (ownerUID != uid || info.Mode().Perm() != 0o700) {
			return fmt.Errorf("socket parent must be a mode 0700 directory owned by the effective user: %s", dir)
		}
	}
	return nil
}

func requirePeer(conn *net.UnixConn, uid uint32) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var actual uint32
	var peerErr error
	if err := raw.Control(func(fd uintptr) {
		actual, peerErr = peerUID(int(fd))
	}); err != nil {
		return err
	}
	if peerErr != nil {
		return peerErr
	}
	if actual != uid {
		return errors.New("peer UID on Unix socket does not match the effective user")
	}
	return nil
}
