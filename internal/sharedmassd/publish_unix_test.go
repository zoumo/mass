//go:build darwin || linux

package sharedmassd

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

const publicationPhase = "MASS_TEST_SHARED_PUBLICATION_PHASE"

func TestSharedMassdPublicationRecoversInterruptedOwner(t *testing.T) {
	if phase := os.Getenv(publicationPhase); phase != "" {
		runPublicationOwner(t, phase)
		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	version, err := binaryVersion(executable)
	require.NoError(t, err)
	for _, phase := range []string{
		"before-receipt",
		"before-publication",
		"after-publication",
		"replaced",
		"after-capture",
		"after-anchor-capture",
		"replaced-during-retirement",
		"rollback-blocked",
	} {
		t.Run(phase, func(t *testing.T) {
			home, err := shortFixtureHome("m4-pub-")
			require.NoError(t, err)
			reaped := true
			t.Cleanup(func() {
				if reaped {
					assert.NoError(t, os.RemoveAll(home))
				} else {
					t.Errorf("preserving fixture for unreaped publication owner: %s", home)
				}
			})
			t.Setenv("HOME", home)
			paths, err := userLayout()
			require.NoError(t, err)
			require.NoError(t, paths.prepare())
			ownerLock, err := openPrivate(paths.lock, unix.O_CREAT|unix.O_RDWR)
			require.NoError(t, err)
			defer ownerLock.Close()
			lockInfo, err := ownerLock.Stat()
			require.NoError(t, err)
			owned, err := tryLock(ownerLock)
			require.NoError(t, err)
			require.True(t, owned)

			barrier, signalReady, err := os.Pipe()
			require.NoError(t, err)
			defer barrier.Close()
			defer signalReady.Close()
			command := exec.CommandContext(context.WithoutCancel(t.Context()), executable, "-test.run", "^TestSharedMassdPublicationRecoversInterruptedOwner$", "-test.count=1",
				"-test.parallel=1", "-test.timeout=25s")
			command.Env = []string{
				"HOME=" + home, "TMPDIR=" + home, publicationPhase + "=" + phase,
				"MASS_TEST_SHARED_PUBLICATION_VERSION=" + version, "GOMAXPROCS=2", "GOFLAGS=-p=1", "GORACE=atexit_sleep_ms=0",
			}
			command.Dir = home
			var output bytes.Buffer
			command.Stdout, command.Stderr = &output, &output
			command.ExtraFiles = []*os.File{ownerLock, signalReady}
			command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			require.NoError(t, command.Start())
			reaped = false
			done := make(chan error, 1)
			go func() { done <- command.Wait() }()
			t.Cleanup(func() {
				if !reaped {
					_ = command.Process.Kill()
					select {
					case <-done:
						reaped = true
					case <-time.After(2 * time.Second):
						t.Error("publication owner did not exit after SIGKILL")
					}
				}
				if reaped && t.Failed() {
					t.Logf("publication owner: %s", output.String())
				}
			})
			require.NoError(t, ownerLock.Close())
			require.NoError(t, signalReady.Close())
			require.NoError(t, barrier.SetReadDeadline(time.Now().Add(8*time.Second)))
			line, err := bufio.NewReader(barrier).ReadString('\n')
			require.NoError(t, err)
			instance := strings.TrimSpace(line)
			require.True(t, validHex(instance, 64))
			anchor := paths.anchor(instance)
			retiredAnchor := filepath.Join(paths.run, retirementDir, filepath.Base(anchor))
			captured := anchor
			if phase == "after-anchor-capture" {
				requirePathAbsent(t, anchor)
				captured = retiredAnchor
			}
			staged, err := privateInfo(captured, os.ModeSocket|0o600)
			require.NoError(t, err)
			published := publicationReachedPublicSocket(phase)
			if published {
				info, err := privateInfo(paths.socket, os.ModeSocket|0o600)
				require.NoError(t, err)
				require.True(t, os.SameFile(staged, info))
			} else {
				requirePathAbsent(t, paths.socket)
			}
			retired := filepath.Join(paths.run, retirementDir, publicRetirementSlot)
			if phase == "after-capture" {
				info, err := privateInfo(retired, os.ModeSocket|0o600)
				require.NoError(t, err)
				require.True(t, os.SameFile(staged, info))
			}
			if phase == "before-receipt" {
				requirePathAbsent(t, paths.receipt)
			} else {
				record, err := paths.readRecord()
				require.NoError(t, err)
				require.Equal(t, instance, record.Instance)
				require.True(t, record.ownsSocket(staged))
			}

			lock, err := openPrivate(paths.lock, unix.O_RDWR)
			require.NoError(t, err)
			defer lock.Close()
			currentLock, err := lock.Stat()
			require.NoError(t, err)
			require.True(t, os.SameFile(lockInfo, currentLock))
			owned, err = tryLock(lock)
			require.NoError(t, err)
			require.False(t, owned, "interrupted owner must still exclude a second launcher at the barrier")
			require.NoError(t, command.Process.Kill())
			select {
			case err = <-done:
				reaped = true
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
			case <-time.After(2 * time.Second):
				t.Fatal("publication owner was not reaped")
			}
			owned, err = tryLock(lock)
			require.NoError(t, err)
			require.True(t, owned)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()

			if phase == "replaced" {
				require.NoError(t, os.Remove(paths.socket))
				foreign, before, err := unixsocket.ListenRetained(paths.socket)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, foreign.Close()) })
				require.False(t, os.SameFile(staged, before))
				require.ErrorContains(t, paths.clearStale(ctx, version), "occupied by a listener")
				require.NoError(t, foreign.Close())
				require.ErrorContains(t, paths.clearStale(ctx, version), "does not own this socket")
				after, err := privateInfo(paths.socket, os.ModeSocket|0o600)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after))
				token, err := paths.readToken()
				require.NoError(t, err)
				daemon := &Daemon{DataRoot: paths.data, Version: version, paths: paths, token: token}
				listener, _, err := daemon.Listen(http.NotFoundHandler(), func() bool { return true }, func() {})
				if listener != nil {
					t.Cleanup(func() { assert.NoError(t, listener.Close()) })
				}
				require.ErrorIs(t, err, os.ErrExist)
				after, err = privateInfo(paths.socket, os.ModeSocket|0o600)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after))
				record, err := paths.readRecord()
				require.NoError(t, err)
				require.Equal(t, instance, record.Instance)
				return
			}

			if phase == "replaced-during-retirement" || phase == "rollback-blocked" {
				assertRetirementPreservesReplacement(t, ctx, paths, version, staged, phase == "rollback-blocked")
			}
			require.NoError(t, paths.clearStale(ctx, version))
			requirePathAbsent(t, paths.socket)
			requirePathAbsent(t, retired)
			requirePathAbsent(t, retiredAnchor)
			if phase == "before-receipt" {
				current, err := privateInfo(anchor, os.ModeSocket|0o600)
				require.NoError(t, err)
				require.True(t, os.SameFile(staged, current), "do not remove an unrecorded socket")
			} else {
				requirePathAbsent(t, anchor)
			}
			token, err := paths.readToken()
			require.NoError(t, err)
			daemon := &Daemon{DataRoot: paths.data, Version: version, paths: paths, token: token}
			if phase == "before-publication" {
				assertPublicationPreservesLateArrival(t, daemon)
			}
			listener, _, err := daemon.Listen(http.NotFoundHandler(), func() bool { return true }, func() {})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, listener.Close()) })
			conn, err := unixsocket.DialContext(ctx, paths.socket)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			public, err := privateInfo(paths.socket, os.ModeSocket|0o600)
			require.NoError(t, err)
			restarted, err := paths.readReceipt(version, public)
			require.NoError(t, err)
			require.NotEqual(t, instance, restarted.Instance)
			require.NoError(t, listener.Close())
			requirePathAbsent(t, paths.socket)
			requirePathAbsent(t, paths.anchor(restarted.Instance))
			requirePathAbsent(t, retired)
			requirePathAbsent(t, filepath.Join(paths.run, retirementDir, filepath.Base(paths.anchor(restarted.Instance))))
		})
	}
}

func shortFixtureHome(prefix string) (string, error) {
	base, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(base, prefix)
}

func publicationReachedPublicSocket(phase string) bool {
	return phase != "before-receipt" && phase != "before-publication" && !isInterruptedRetirement(phase)
}

func isInterruptedRetirement(phase string) bool {
	return phase == "after-capture" || phase == "after-anchor-capture"
}

func assertRetirementPreservesReplacement(t *testing.T, ctx context.Context, paths layout, version string, stale os.FileInfo, blockRollback bool) {
	t.Helper()
	var first, second os.FileInfo
	var closeFirst, closeSecond func() error
	paths.beforeSocketMove = func(path string) {
		require.Equal(t, paths.socket, path)
		competing, err := openPrivate(paths.lock, unix.O_RDWR)
		require.NoError(t, err)
		defer competing.Close()
		owned, err := tryLock(competing)
		require.NoError(t, err)
		require.False(t, owned, "a second launcher cannot enter retirement")
		require.NoError(t, os.Remove(path))
		foreign, info, err := unixsocket.ListenRetained(path)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, foreign.Close()) })
		require.False(t, os.SameFile(stale, info))
		first, closeFirst = info, foreign.Close
	}
	if blockRollback {
		paths.afterSocketMove = func(path string) {
			newcomer, info, err := unixsocket.ListenRetained(path)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, newcomer.Close()) })
			second, closeSecond = info, newcomer.Close
		}
	}
	err := paths.clearStale(ctx, version)
	require.ErrorContains(t, err, "socket replaced during retirement")
	require.NotNil(t, first, "replacement must occur after the last validation")
	paths.beforeSocketMove, paths.afterSocketMove = nil, nil
	retired := filepath.Join(paths.run, retirementDir, publicRetirementSlot)
	if blockRollback {
		require.ErrorIs(t, err, os.ErrExist)
		require.NotNil(t, second)
		assertDialableSocket(t, ctx, paths.socket, second)
		assertDialableSocket(t, ctx, retired, first)
		require.ErrorIs(t, paths.clearStale(ctx, version), os.ErrExist)
		assertDialableSocket(t, ctx, paths.socket, second)
		require.NoError(t, closeSecond())
		require.NoError(t, os.Remove(paths.socket))
		require.ErrorContains(t, paths.clearStale(ctx, version), "socket replaced during retirement")
	}
	assertDialableSocket(t, ctx, paths.socket, first)
	requirePathAbsent(t, retired)
	require.NoError(t, closeFirst())
	require.ErrorContains(t, paths.clearStale(ctx, version), "does not own this socket")
	require.NoError(t, os.Remove(paths.socket))
}

func assertDialableSocket(t *testing.T, ctx context.Context, path string, expected os.FileInfo) {
	t.Helper()
	info, err := privateInfo(path, os.ModeSocket|0o600)
	require.NoError(t, err)
	require.True(t, os.SameFile(expected, info))
	conn, err := unixsocket.DialContext(ctx, path)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func assertPublicationPreservesLateArrival(t *testing.T, daemon *Daemon) {
	t.Helper()
	socket, err := daemon.bindSocket()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, socket.Close()) })
	_, err = socket.persist()
	require.NoError(t, err)
	foreign, err := unixsocket.Listen(daemon.paths.socket)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, foreign.Close()) })
	before, err := privateInfo(daemon.paths.socket, os.ModeSocket|0o600)
	require.NoError(t, err)
	require.ErrorIs(t, socket.publish(), os.ErrExist)
	require.NoError(t, socket.Close())
	after, err := privateInfo(daemon.paths.socket, os.ModeSocket|0o600)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	require.NoError(t, foreign.Close())
}

func runPublicationOwner(t *testing.T, phase string) {
	owner, err := Adopt(os.Getenv("MASS_TEST_SHARED_PUBLICATION_VERSION"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })
	socket, err := owner.bindSocket()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, socket.Close()) })
	if phase != "before-receipt" {
		_, err := socket.persist()
		require.NoError(t, err)
	}
	if phase != "before-receipt" && phase != "before-publication" {
		require.NoError(t, socket.publish())
	}
	if isInterruptedRetirement(phase) {
		captured := owner.paths.socket
		if phase == "after-anchor-capture" {
			captured = owner.paths.anchor(socket.record.Instance)
		}
		socket.paths.afterSocketMove = func(path string) {
			if path == captured {
				waitForPublicationInterruption(t, socket.record.Instance)
			}
		}
		require.NoError(t, socket.Close())
		t.Fatal("socket retirement did not reach its capture barrier")
	}
	waitForPublicationInterruption(t, socket.record.Instance)
}

func waitForPublicationInterruption(t *testing.T, instance string) {
	t.Helper()
	barrier := os.NewFile(4, "publication-barrier")
	_, err := fmt.Fprintln(barrier, instance)
	require.NoError(t, err)
	require.NoError(t, barrier.Close())
	<-time.After(15 * time.Second)
	t.Fatal("publication barrier was not interrupted")
}

func requirePathAbsent(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}
