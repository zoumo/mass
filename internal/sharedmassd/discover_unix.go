//go:build darwin || linux

package sharedmassd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

const inheritedLockFD = 3

func Ensure(ctx context.Context) (Connection, error) {
	ctx, cancel := context.WithTimeout(ctx, DiscoveryTimeout)
	defer cancel()
	paths, err := userLayout()
	if err != nil {
		return Connection{}, err
	}
	self, err := os.Executable()
	if err != nil {
		return Connection{}, err
	}
	binary := filepath.Join(filepath.Dir(self), "massd")
	version, err := binaryVersion(binary)
	if err != nil {
		return Connection{}, fmt.Errorf("shared massd requires its companion executable: %w", err)
	}
	if err := paths.prepare(); err != nil {
		return Connection{}, err
	}
	lock, err := openPrivate(paths.lock, unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return Connection{}, err
	}
	var launched <-chan error
	defer func() {
		if launched == nil {
			_ = lock.Close()
		}
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return Connection{}, fmt.Errorf("shared massd did not become ready: %w", err)
		}
		if launched == nil {
			owned, err := tryLock(lock)
			if err != nil {
				return Connection{}, err
			}
			if owned {
				if err := paths.clearStale(ctx, version); err != nil {
					return Connection{}, err
				}
				launched, err = paths.start(ctx, binary, version, lock)
				if err != nil {
					return Connection{}, err
				}
				_ = lock.Close()
			}
		}
		_, err := paths.probe(ctx, version)
		if err == nil {
			return Connection{Endpoint: endpoint, Socket: paths.socket, TokenFile: paths.token, Version: version}, nil
		}
		if !errors.Is(err, errNotListening) {
			return Connection{}, err
		}
		select {
		case err = <-launched:
			if err != nil {
				return Connection{}, fmt.Errorf("shared massd exited during startup; see %s: %w", paths.log, err)
			}
			return Connection{}, fmt.Errorf("shared massd exited before becoming ready; see %s", paths.log)
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

func (paths layout) clearStale(ctx context.Context, version string) error {
	if err := paths.resumeSocketRetirement(ctx, version); err != nil {
		return err
	}
	socket, err := privateInfo(paths.socket, os.ModeSocket|0o600)
	if errors.Is(err, os.ErrNotExist) {
		return paths.clearUnpublished(ctx)
	}
	if err != nil {
		return err
	}
	if err := verifyNotListening(ctx, paths.socket); err != nil {
		return err
	}
	record, err := paths.readReceipt(version, socket)
	if err != nil {
		return fmt.Errorf("cannot verify ownership of stale shared massd socket: %w", err)
	}
	if _, err := paths.readToken(); err != nil {
		return err
	}
	if err := paths.removePublished(record); err != nil {
		return err
	}
	return paths.removeAnchor(record)
}

func (paths layout) clearUnpublished(ctx context.Context) error {
	record, err := paths.readRecord()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !record.Anchored {
		return nil
	}
	if err := paths.checkAnchor(record); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := paths.checkRecordData(record); err != nil {
		return err
	}
	if _, err := paths.readToken(); err != nil {
		return err
	}
	if err := verifyNotListening(ctx, paths.anchor(record.Instance)); err != nil {
		return err
	}
	if err := paths.checkUnpublished(); err != nil {
		return err
	}
	return paths.removeAnchor(record)
}

func verifyNotListening(ctx context.Context, path string) error {
	conn, err := unixsocket.DialContext(ctx, path)
	if err == nil {
		_ = conn.Close()
		return errors.New("shared massd address is occupied by a listener without the shared owner lock")
	}
	var dialErr *net.OpError
	if !errors.As(err, &dialErr) || !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("cannot verify stale shared massd socket: %w", err)
	}
	return nil
}

func (paths layout) start(ctx context.Context, binary, version string, lock *os.File) (<-chan error, error) {
	log, err := openPrivate(paths.log, unix.O_CREAT|unix.O_WRONLY|unix.O_APPEND)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := &exec.Cmd{
		Path: binary, Args: []string{binary, ServeCommand, version},
		Dir: paths.home, Env: daemonEnvironment(paths.home),
		Stdout: log, Stderr: log, ExtraFiles: []*os.File{lock},
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return done, nil
}

func daemonEnvironment(home string) []string {
	env := []string{"HOME=" + home, "OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none"}
	for _, key := range [...]string{"PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR"} {
		if value, found := os.LookupEnv(key); found {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func binaryVersion(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("not a regular executable: %s", path)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func randomHex() string {
	var data [32]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

func validHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
