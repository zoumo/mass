//go:build darwin || linux

package supervisor_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/internal/sharedmassd"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type sharedFixture struct {
	home, core, massd, primary, stopBinary, run, socket, receipt, lock string
	unreaped                                                           bool
	coreRuns                                                           int
}

func newSharedFixture(t *testing.T) *sharedFixture {
	t.Helper()
	home, err := testpeer.ShortFixtureRoot("/tmp", "m4-")
	require.NoError(t, err)
	run := filepath.Join(home, ".massd", "run")
	fixture := &sharedFixture{
		home: home, core: filepath.Join(home, "superagent"), massd: filepath.Join(home, "massd"),
		primary: filepath.Join(home, "massd-primary"),
		run:     run, socket: filepath.Join(run, "massd.sock"), receipt: filepath.Join(run, "instance.json"),
		lock: filepath.Join(run, "owner.lock"),
	}
	t.Cleanup(func() {
		stopErr := fixture.stop()
		exitErr := fixture.waitForExit()
		fixture.checkLog(t, filepath.Join(fixture.run, "massd.log"))
		if err := errors.Join(stopErr, exitErr); err != nil {
			t.Errorf("preserving shared massd fixture at %s: %v", home, err)
			return
		}
		if fixture.unreaped {
			t.Errorf("preserving shared massd fixture at %s: child exit was not confirmed", home)
			return
		}
		if err := os.RemoveAll(home); err != nil {
			t.Errorf("remove shared massd fixture at %s: %v", home, err)
		}
	})
	installSharedBinary(t, "superagent", fixture.core)
	installSharedBinary(t, "massd-race", fixture.primary)
	fixture.replaceMassd(t, fixture.primary)
	fixture.stopBinary = fixture.primary
	return fixture
}

func installSharedBinary(t *testing.T, name, destination string) {
	t.Helper()
	source := testpeer.SharedBinary(name)
	require.True(t, filepath.IsAbs(source), "set MASS_OFFLINE_FIXTURES to an absolute path containing prebuilt fixtures from this candidate, including %s", name)
	info, err := os.Stat(source)
	require.NoError(t, err, "missing prebuilt shared massd fixture %s", source)
	require.True(t, info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0, "fixture is not executable: %s", source)
	require.NoError(t, testpeer.InstallBinary(source, destination))
}

func (f *sharedFixture) replaceMassd(t *testing.T, source string) {
	t.Helper()
	next := f.massd + ".next"
	require.NoError(t, testpeer.InstallBinary(source, next))
	require.NoError(t, os.Rename(next, f.massd))
}

func (f *sharedFixture) env() []string {
	return []string{
		"HOME=" + f.home, "TMPDIR=" + f.home, "PATH=/usr/bin:/bin",
		"OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none", "GORACE=atexit_sleep_ms=0",
	}
}

func (f *sharedFixture) serve(t *testing.T, extra string, shared bool) *fixtureProcess {
	t.Helper()
	f.coreRuns++
	dir := filepath.Join(f.home, "core-"+strconv.Itoa(f.coreRuns))
	require.NoError(t, os.Mkdir(dir, 0o700))
	config := filepath.Join(dir, "core.yaml")
	require.NoError(t, os.WriteFile(config, []byte("listen: 127.0.0.1:0\nexternalURL: http://127.0.0.1:24370\n"+extra), 0o600))
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), f.core, "core", "serve", "--config", config)
	if shared {
		cmd.Args = append(cmd.Args, "--shared-massd")
	}
	return f.start(t, cmd, dir)
}

func (f *sharedFixture) start(t *testing.T, cmd *exec.Cmd, dir string) *fixtureProcess {
	t.Helper()
	cmd.Dir, cmd.Env = f.home, f.env()
	stdout, err := os.CreateTemp(dir, "stdout-")
	require.NoError(t, err)
	defer stdout.Close()
	stderr, err := os.CreateTemp(dir, "stderr-")
	require.NoError(t, err)
	defer stderr.Close()
	cmd.Stdout, cmd.Stderr = stdout, stderr
	require.NoError(t, cmd.Start())
	p := &fixtureProcess{cmd: cmd, stdout: stdout.Name(), logs: stderr.Name(), done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.done:
			case <-time.After(12 * time.Second):
				_ = cmd.Process.Kill()
				select {
				case <-p.done:
					t.Error("fixture required forced cleanup")
				case <-time.After(2 * time.Second):
					f.unreaped = true
					t.Error("fixture subprocess exit was not confirmed")
				}
			}
		}
		f.checkLog(t, p.logs)
	})
	return p
}

func (f *sharedFixture) stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 33*time.Second)
	defer cancel()
	lock, err := os.OpenFile(f.lock, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return f.socketGone()
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	stopAttempted := false
	var stopErr error
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return errors.Join(stopErr, f.socketGone())
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return errors.Join(stopErr, err)
		}
		if !stopAttempted {
			if info, err := os.Lstat(f.socket); err == nil {
				if info.Mode()&os.ModeSocket == 0 {
					return fmt.Errorf("unexpected fixture socket type: %s", f.socket)
				}
				if f.stopBinary == "" {
					return errors.New("no registered binary for the shared massd fixture")
				}
				cmd := exec.CommandContext(ctx, f.stopBinary, "shared", "stop")
				cmd.Env, cmd.Dir = f.env(), f.home
				stopAttempted = true
				if output, err := cmd.CombinedOutput(); err != nil {
					stopErr = fmt.Errorf("stop shared massd: %w: %s", err, output)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(stopErr, fmt.Errorf("shared massd owner lock remained held: %w", ctx.Err()))
		case <-tick.C:
		}
	}
}

func (f *sharedFixture) socketGone() error {
	_, err := os.Lstat(f.socket)
	if err == nil {
		return fmt.Errorf("socket remains at %s", f.socket)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (f *sharedFixture) waitForExit() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	prefix := filepath.Dir(f.core) + string(filepath.Separator)
	for {
		output, err := exec.CommandContext(ctx, "/bin/ps", "-ww", "-axo", "args=").Output()
		if err != nil {
			return fmt.Errorf("read back shared massd fixture processes: %w", err)
		}
		running := false
		for line := range strings.SplitSeq(string(output), "\n") {
			line = strings.TrimPrefix(strings.TrimSpace(line), "/bin/sh ")
			if strings.HasPrefix(line, prefix) {
				running = true
				break
			}
		}
		if !running {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("still running a process from %s: %w", f.home, ctx.Err())
		case <-tick.C:
		}
	}
}

func (f *sharedFixture) checkLog(t *testing.T, path string) {
	t.Helper()
	log, err := os.ReadFile(path)
	if err != nil && (path != filepath.Join(f.run, "massd.log") || !errors.Is(err, os.ErrNotExist)) {
		t.Errorf("read fixture log %s: %v", path, err)
	}
	if strings.Contains(string(log), "DATA RACE") {
		t.Errorf("race reported in fixture log %s: %s", path, log)
	}
}

func (f *sharedFixture) assertStopped(t *testing.T) {
	t.Helper()
	require.NoError(t, errors.Join(f.stop(), f.waitForExit()))
	f.checkLog(t, filepath.Join(f.run, "massd.log"))
}

func (f *sharedFixture) identity(t *testing.T) string {
	t.Helper()
	var record struct {
		Instance string `json:"instance"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, f.receipt)), &record))
	require.NotEmpty(t, record.Instance)
	return record.Instance
}

func (f *sharedFixture) rpc(t *testing.T) *client.Client {
	t.Helper()
	token, err := os.ReadFile(filepath.Join(f.run, "token"))
	require.NoError(t, err)
	rpc, err := client.New("ws://localhost", strings.TrimSpace(string(token)), client.Options{
		SocketPath: f.socket, WriteTimeout: time.Second, SubscriptionQueueCapacity: 16,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rpc.Close()) })
	return rpc
}

func (f *sharedFixture) fail(t *testing.T, process *fixtureProcess, message string) {
	t.Helper()
	require.Error(t, process.wait(t))
	require.Empty(t, readFixtureFile(t, process.stdout))
	require.Contains(t, readFixtureFile(t, process.logs), message)
}

func checkSharedCoreStatus(t *testing.T, endpoint, overall, massdState string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+"/status?endpoint=http://example.invalid", http.NoBody)
	require.NoError(t, err)
	httpClient := &http.Client{Timeout: 3 * time.Second}
	defer httpClient.CloseIdleConnections()
	response, err := httpClient.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NotContains(t, string(body), endpoint)
	require.NotContains(t, string(body), "external-only")
	var status struct {
		Status   string                   `json:"status"`
		Core     coreserver.CoreStatus    `json:"core"`
		Massd    corehttp.ComponentStatus `json:"massd"`
		Triggers corehttp.TriggerStatuses `json:"triggers"`
	}
	require.NoError(t, json.Unmarshal(body, &status))
	require.Equal(t, overall, status.Status)
	require.Equal(t, "ready", status.Core.Status)
	require.NotNil(t, status.Core.ScheduledTaskStates)
	require.Equal(t, massdState, status.Massd.Status)
	require.Equal(t, "not_managed", status.Triggers.GitHub.Status)
	require.Equal(t, "not_managed", status.Triggers.DWS.Status)
}

func TestSharedMassdConcurrentDiscoveryAndSessionContinuity(t *testing.T) {
	f := newSharedFixture(t)
	peer := filepath.Join(f.home, "lifecycle-peer")
	installSharedBinary(t, "mass-integration/fixtures/lifecycle-peer", peer)
	alternate := filepath.Join(f.home, "massd-alternate")
	installSharedBinary(t, "mass-integration/massd", alternate)
	require.NoError(t, os.Mkdir(filepath.Join(f.home, ".mass"), 0o700))
	old := filepath.Join(f.home, ".mass", "config.yaml")
	require.NoError(t, os.WriteFile(old, []byte("invalid legacy content: ["), 0o600))
	first, second := f.serve(t, "", true), f.serve(t, "", true)
	firstAddress, secondAddress := first.startup(t), second.startup(t)
	require.NotEqual(t, firstAddress.Endpoint, secondAddress.Endpoint)
	for _, process := range []*fixtureProcess{first, second} {
		require.NotContains(t, readFixtureFile(t, process.stdout), "massdEndpoint")
	}
	checkSharedCoreStatus(t, firstAddress.Endpoint, "ready", "ready")
	checkSharedCoreStatus(t, secondAddress.Endpoint, "ready", "ready")
	original := f.identity(t)
	require.Equal(t, 1, strings.Count(readFixtureFile(t, filepath.Join(f.run, "massd.log")), "\"url\":"))
	socketBefore, err := os.Lstat(f.socket)
	require.NoError(t, err)

	rpc := f.rpc(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var originalInit rpcwire.Initialized
	require.NoError(t, rpc.Initialize(ctx, nil, &originalInit))
	env := testpeer.RuntimeEnv(map[string]string{
		"HOME": f.home, "CODEX_HOME": filepath.Join(f.home, "codex"),
		"PEER_PID":     filepath.Join(f.home, "peer.pid"),
		"PEER_CONTROL": "external-resume",
	})
	require.NoError(t, rpc.CreateRuntime(ctx, resource.Runtime{
		Metadata: resource.Metadata{Name: "shared-offline"},
		Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{
			"launch": map[string]any{"executable": peer, "env": env},
		}},
	}, nil))
	require.NoError(t, rpc.StartRuntime(ctx, "shared-offline", nil))
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(rpc.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "shared-test", Name: "continuity"},
		Spec:     resource.SessionSpec{RuntimeRef: "shared-offline", SessionSpec: runtime.SessionSpec{Cwd: f.home}},
	})))
	require.NotEmpty(t, session.Status.Agent.SessionID)
	ref := resource.SessionRef{NativeID: session.Status.Agent.SessionID}
	require.NoError(t, rpc.Close())
	require.NoError(t, first.cmd.Process.Kill())
	require.Error(t, first.wait(t))
	require.NoError(t, second.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, second.wait(t))

	reopened := f.serve(t, "", true)
	checkSharedCoreStatus(t, reopened.startup(t).Endpoint, "ready", "ready")
	require.Equal(t, original, f.identity(t))
	socketAfter, err := os.Lstat(f.socket)
	require.NoError(t, err)
	require.True(t, os.SameFile(socketBefore, socketAfter))
	follow := f.rpc(t)
	var resumed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&resumed)(follow.GetSessionV7(ctx, ref)))
	require.Equal(t, session.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
	subscription, err := follow.Subscribe(ctx, ref)
	require.NoError(t, err)
	require.NoError(t, rpcfixture.DiscardResult(follow.SendPromptV7(ctx, ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("continue after reconnect")}}).WithID(), nil)))
	for {
		event, err := subscription.Next(ctx)
		require.NoError(t, err)
		raw, err := json.Marshal(event)
		require.NoError(t, err)
		if strings.Contains(string(raw), "reply: continue after reconnect") {
			break
		}
	}
	require.NoError(t, subscription.Close())
	require.NoError(t, reopened.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, reopened.wait(t))

	f.replaceMassd(t, alternate)
	f.fail(t, f.serve(t, "", true), "version conflict")
	require.Equal(t, original, f.identity(t))
	f.assertStopped(t)
	f.stopBinary = alternate
	upgraded := f.serve(t, "", true)
	upgraded.startup(t)
	require.NotEqual(t, original, f.identity(t))
	upgradedRPC := f.rpc(t)
	var upgradedInit rpcwire.Initialized
	require.NoError(t, upgradedRPC.Initialize(ctx, nil, &upgradedInit))
	require.NotEqual(t, originalInit.ServerInfo.Version, upgradedInit.ServerInfo.Version)
	require.NoError(t, rpcfixture.SaveResult(&resumed)(upgradedRPC.GetSessionV7(ctx, ref)))
	var history store.HistoryPage
	require.NoError(t, rpcfixture.SaveResult(&history)(upgradedRPC.HistoryV7(ctx, ref, store.HistoryQuery{})))
	raw, err := json.Marshal(history)
	require.NoError(t, err)
	require.Contains(t, string(raw), "reply: continue after reconnect")
	require.NoError(t, upgraded.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, upgraded.wait(t))
	f.assertStopped(t)
	f.replaceMassd(t, f.primary)
	f.stopBinary = f.primary
	f.serve(t, "", true).startup(t)
	rolledBack := f.rpc(t)
	var rollbackInit rpcwire.Initialized
	require.NoError(t, rolledBack.Initialize(ctx, nil, &rollbackInit))
	require.Equal(t, originalInit.ServerInfo.Version, rollbackInit.ServerInfo.Version)
	require.NoError(t, rpcfixture.SaveResult(&resumed)(rolledBack.GetSessionV7(ctx, ref)))
	require.Equal(t, session.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
	require.Equal(t, "invalid legacy content: [", readFixtureFile(t, old))
}

func TestSharedMassdStaleSocketRequiresOwnership(t *testing.T) {
	f := newSharedFixture(t)
	require.NoError(t, os.MkdirAll(f.run, 0o700))
	lock, err := os.OpenFile(f.lock, os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	executable, err := os.Open(f.massd)
	require.NoError(t, err)
	hash := sha256.New()
	_, err = io.Copy(hash, executable)
	require.NoError(t, errors.Join(err, executable.Close()))
	command := exec.CommandContext(context.WithoutCancel(t.Context()), f.massd, sharedmassd.ServeCommand, "sha256:"+hex.EncodeToString(hash.Sum(nil)))
	command.ExtraFiles = []*os.File{lock}
	owned := f.start(t, command, f.home)
	require.NoError(t, lock.Close())
	require.Eventually(t, func() bool {
		conn, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(t.Context(), "unix", f.socket)
		if err != nil {
			return false
		}
		_ = conn.Close()
		_, err = os.Stat(f.receipt)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	original := f.identity(t)
	require.NoError(t, owned.cmd.Process.Kill())
	require.Error(t, owned.wait(t))
	_, err = os.Lstat(f.socket)
	require.NoError(t, err)
	recovered := f.serve(t, "", true)
	recovered.startup(t)
	require.NotEqual(t, original, f.identity(t))
	require.NoError(t, recovered.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, recovered.wait(t))
	f.assertStopped(t)

	foreign, err := net.ListenUnix("unix", &net.UnixAddr{Name: f.socket, Net: "unix"})
	require.NoError(t, err)
	foreign.SetUnlinkOnClose(false)
	var before os.FileInfo
	t.Cleanup(func() {
		if err := foreign.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
		current, err := os.Lstat(f.socket)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			t.Error(err)
		case before == nil || !os.SameFile(before, current):
			t.Errorf("leaving unverified fixture socket at %s", f.socket)
		default:
			if err := os.Remove(f.socket); err != nil {
				t.Error(err)
			}
		}
	})
	before, err = os.Lstat(f.socket)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(f.socket, 0o600))
	f.fail(t, f.serve(t, "", true), "occupied by a listener")
	require.NoError(t, foreign.Close())
	f.fail(t, f.serve(t, "", true), "cannot verify ownership of stale shared massd socket")
	after, err := os.Lstat(f.socket)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
}

func TestSharedMassdInterruptedLauncherAndFalseReady(t *testing.T) {
	f := newSharedFixture(t)
	started, release := filepath.Join(f.home, "started"), filepath.Join(f.home, "release")
	defer func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
	}()
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '{\"url\":\"ws://localhost/jsonrpc\"}'\ntouch %q\nfor i in 1 2 3 4 5 6 7 8 9 10; do\n  [ ! -f %q ] || exit 42\n  sleep 1\ndone\nexit 42\n", started, release)
	launcher := f.massd + ".script"
	require.NoError(t, os.WriteFile(launcher, []byte(script), 0o700))
	require.NoError(t, os.Rename(launcher, f.massd))
	first := f.serve(t, "", true)
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 5*time.Second, 20*time.Millisecond)
	second := f.serve(t, "", true)
	require.NoError(t, first.cmd.Process.Kill())
	require.Error(t, first.wait(t))
	lock, err := os.OpenFile(f.lock, os.O_RDWR, 0)
	require.NoError(t, err)
	defer lock.Close()
	require.ErrorIs(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB), syscall.EWOULDBLOCK)
	require.Empty(t, readFixtureFile(t, second.stdout))
	require.NoError(t, second.cmd.Process.Kill())
	require.Error(t, second.wait(t))
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	require.Eventually(t, func() bool {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_UN))
	f.replaceMassd(t, f.primary)

	data := filepath.Join(f.home, "tls-data")
	badCert := filepath.Join(f.home, "invalid.pem")
	require.NoError(t, os.WriteFile(badCert, []byte("not a keypair"), 0o600))
	tls := f.start(t, exec.CommandContext(context.WithoutCancel(t.Context()), f.massd, "--listen", "127.0.0.1:0", "--data", data,
		"--tls-cert", badCert, "--tls-key", badCert), f.home)
	f.fail(t, tls, "invalid_tls_keypair")
	require.NoDirExists(t, data)
	next := f.serve(t, "", true)
	next.startup(t)
	require.NotEmpty(t, f.identity(t))
}

func TestSharedMassdRejectsUntrustedStateAndNoExternalFallback(t *testing.T) {
	f := newSharedFixture(t)
	data := filepath.Join(f.home, ".massd", "data")
	require.NoError(t, os.MkdirAll(data, 0o700))
	sentinel := filepath.Join(data, "legacy")
	require.NoError(t, os.WriteFile(sentinel, []byte("preserve"), 0o600))
	f.fail(t, f.serve(t, "", true), "unrecognized shared massd data directory")
	require.NoDirExists(t, f.run)
	require.Equal(t, "preserve", readFixtureFile(t, sentinel))
	require.NoError(t, os.Rename(data, data+".legacy"))
	require.NoError(t, os.Symlink(data+".legacy", data))
	f.fail(t, f.serve(t, "", true), "expected a user-owned")
	require.NoDirExists(t, f.run)
	require.NoError(t, os.Remove(data))
	externalExtra := "massd: {endpoint: 'ws://localhost/jsonrpc', socket: " + f.socket + ", tokenFile: " + filepath.Join(f.home, "external.token") + "}\n"
	require.NoError(t, os.WriteFile(filepath.Join(f.home, "external.token"), []byte("external-only"), 0o600))
	external := f.serve(t, externalExtra, false)
	address := external.startup(t)
	require.NotContains(t, readFixtureFile(t, external.stdout), "massdEndpoint")
	checkSharedCoreStatus(t, address.Endpoint, "degraded", "unavailable")
	f.fail(t, f.serve(t, externalExtra, true), "cannot be used with")
	require.NoDirExists(t, f.run)
	reserved := f.serve(t, "dataDir: "+data+"\n", true)
	require.Error(t, reserved.wait(t))
	require.Empty(t, readFixtureFile(t, reserved.stdout))
	var rejection struct {
		Error *model.Error `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, reserved.logs)), &rejection))
	require.NotNil(t, rejection.Error)
	require.Equal(t, "invalid_argument", rejection.Error.Code)
	require.Equal(t, fmt.Sprintf("deployment path %q overlaps reserved path %q", data, filepath.Dir(data)), rejection.Error.Message)
	require.NoDirExists(t, f.run)
	require.NoDirExists(t, data)

	owner := f.serve(t, "", true)
	owner.startup(t)
	original := f.identity(t)
	tokenPath := filepath.Join(f.run, "token")
	token, err := os.ReadFile(tokenPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(tokenPath, token, 0o600)) })
	require.NoError(t, os.WriteFile(tokenPath, []byte(strings.Repeat("a", 64)+"\n"), 0o600))
	f.fail(t, f.serve(t, "", true), "HTTP status 401")
	require.NoError(t, os.WriteFile(tokenPath, token, 0o600))
	receipt, err := os.ReadFile(f.receipt)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(f.receipt, receipt, 0o600)) })
	tampered := strings.Replace(string(receipt), data+"\"", data+".legacy\"", 1)
	require.NotEqual(t, string(receipt), tampered)
	require.NoError(t, os.WriteFile(f.receipt, []byte(tampered), 0o600))
	f.fail(t, f.serve(t, "", true), "data root identity does not match")
	require.NoError(t, os.WriteFile(f.receipt, receipt, 0o600))
	t.Cleanup(func() {
		if err := os.Chmod(f.socket, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	require.NoError(t, os.Chmod(f.socket, 0o660))
	f.fail(t, f.serve(t, "", true), "expected a user-owned")
	require.Equal(t, original, f.identity(t))
	require.NoError(t, os.Chmod(f.socket, 0o600))
}

func TestSharedMassdUnresponsiveOwnerDoesNotGetReplaced(t *testing.T) {
	f := newSharedFixture(t)
	require.NoError(t, os.MkdirAll(f.run, 0o700))
	lock, err := os.OpenFile(f.lock, os.O_RDWR|os.O_CREATE, 0o600)
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	listener, err := unixsocket.Listen(f.socket)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	require.NoError(t, os.WriteFile(filepath.Join(f.run, "token"), []byte(strings.Repeat("a", 64)+"\n"), 0o600))
	f.fail(t, f.serve(t, "", true), "identity probe")
	_, err = os.Lstat(f.socket)
	require.NoError(t, err)
	require.NoFileExists(t, f.receipt)
}
