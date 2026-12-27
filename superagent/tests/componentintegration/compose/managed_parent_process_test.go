package compose_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestManagedParentCompose(t *testing.T) {
	massdPeer := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(massdPeer.Close)
	coreSection := func(t *testing.T, dir string) string {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "massd.token"), []byte(strings.Repeat("m", 48)), 0o600))
		return fmt.Sprintf("  massd:\n    endpoint: %q\n    tokenFile: ./massd.token\n", "ws"+strings.TrimPrefix(massdPeer.URL, "http")+"/jsonrpc")
	}
	composeConfig := func(t *testing.T, dir string, dws bool) string {
		t.Helper()
		config := composeFixtureConfig("127.0.0.1:0", false, dws)
		core, triggers, _ := strings.Cut(config, "triggers:\n")
		config = core + coreSection(t, dir)
		if dws {
			config += "triggers:\n" + triggers
		}
		return config
	}

	t.Run("before initial check with replacement", func(t *testing.T) {
		dir := t.TempDir()
		config := composeConfig(t, dir, false)
		old := startComposeFixture(t, dir, config, "HOME="+dir, "TEST_COMPOSE_HOLD_CORE_PARENT_CHECK=1")
		core := observeManagedCore(t, dir, old)
		lockPath := filepath.Join(dir, "core-state", ".core.lock")
		require.NoFileExists(t, lockPath)
		killManagedSupervisor(t, old)

		replacement := startComposeFixture(t, dir, config, "HOME="+dir)
		startup := replacement.startup(t)
		lockInfo, err := os.Stat(lockPath)
		require.NoError(t, err)
		release := filepath.Join(dir, "core-parent-check-release")
		require.NoError(t, os.WriteFile(release, nil, 0o600))
		rejected := awaitComposeEvent(t, dir, "core:parent-rejected")
		require.Equal(t, core.PID, rejected.PID)
		require.Equal(t, core.Parent, managedExpectedParent(t, core))
		require.NotEqual(t, core.Parent, rejected.Parent)
		require.Contains(t, readComposeFile(t, filepath.Join(dir, "core-parent-check-error")), "managed parent lost")
		awaitManagedExit(t, core)
		current, err := os.Stat(lockPath)
		require.NoError(t, err)
		require.True(t, os.SameFile(lockInfo, current), "stale generation replaced the slot lock")
		require.False(t, managedLockAvailable(lockPath), "stale generation released the replacement's lock")
		alias := filepath.Join(t.TempDir(), "deployment")
		require.NoError(t, os.Symlink(dir, alias))
		aliasLock := filepath.Join(alias, "core-state", ".core.lock")
		aliased, err := os.Stat(aliasLock)
		require.NoError(t, err)
		require.True(t, os.SameFile(current, aliased))
		require.False(t, managedLockAvailable(aliasLock), "a path alias bypassed the slot lock")
		require.Contains(t, composeHTTPBody(t, startup.Endpoint+"/readyz"), "ready")
		require.NoError(t, replacement.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, replacement.wait(t))
		require.True(t, managedLockAvailable(aliasLock))
	})

	t.Run("during DWS preflight", func(t *testing.T) {
		dir := t.TempDir()
		process := startComposeFixture(t, dir, composeConfig(t, dir, true), "HOME="+dir, "TEST_COMPOSE_HOLD_DWS_PREFLIGHT=1")
		core := observeManagedCore(t, dir, process)
		check := awaitComposeEvent(t, dir, "dws:check")
		require.Equal(t, process.cmd.Process.Pid, check.Parent)
		require.Equal(t, check.Parent, managedExpectedParent(t, check))
		protectManagedFixture(t, process, check.PID, check.PID)
		helper := awaitComposeEvent(t, dir, "dws-cli:preflight")
		require.Equal(t, check.PID, helper.Parent)
		protectManagedFixture(t, process, helper.PID, check.PID)
		checkLock := filepath.Join(dir, "trigger-state", "dws.sqlite.managed.lock")
		require.FileExists(t, checkLock)
		require.False(t, managedLockAvailable(checkLock))
		killManagedSupervisor(t, process)
		awaitManagedExit(t, core, check, helper)
		require.True(t, managedLockAvailable(checkLock))
		require.True(t, managedLockAvailable(filepath.Join(dir, "core-state", ".core.lock")))
		require.Empty(t, readComposeFile(t, process.stdout))
		require.False(t, slices.ContainsFunc(composeEvents(dir), func(event composeFixtureEvent) bool {
			return event.Name == "dws:serve"
		}))
	})

	t.Run("after readiness with standalone unaffected", func(t *testing.T) {
		standaloneDir := t.TempDir()
		self, err := os.Executable()
		require.NoError(t, err)
		standalone := startSuperagentProcess(t, self, "serve", standaloneDir,
			"listen: '127.0.0.1:0'\ndataDir: ./core-state\nexternalURL: http://127.0.0.1:24370\nmassd:\n"+
				strings.TrimPrefix(coreSection(t, standaloneDir), "  massd:\n"),
			composeFixtureDir+"="+standaloneDir, "HOME="+standaloneDir)
		standaloneReady := standalone.startup(t)
		require.NoFileExists(t, filepath.Join(standaloneDir, "core-state", ".managed-core.lock"))
		standaloneLock := filepath.Join(standaloneDir, "core-state", ".core.lock")
		require.FileExists(t, standaloneLock)
		require.False(t, managedLockAvailable(standaloneLock))

		dir := t.TempDir()
		process := startComposeFixture(t, dir, composeConfig(t, dir, true), "HOME="+dir, "TEST_COMPOSE_CORE_GROUP_HELPER=1")
		core := observeManagedCore(t, dir, process)
		ready := process.startup(t)
		coreHelper := awaitComposeEvent(t, dir, "group-helper:start")
		require.Equal(t, core.PID, coreHelper.Parent)
		protectManagedFixture(t, process, coreHelper.PID, core.PID)
		trigger := awaitComposeEvent(t, dir, "dws:serve")
		require.Equal(t, process.cmd.Process.Pid, trigger.Parent)
		require.Equal(t, trigger.Parent, managedExpectedParent(t, trigger))
		protectManagedFixture(t, process, trigger.PID, trigger.PID)
		consumer := awaitComposeEvent(t, dir, "consumer:start")
		require.Equal(t, trigger.PID, consumer.Parent)
		protectManagedFixture(t, process, consumer.PID, trigger.PID)
		killManagedSupervisor(t, process)
		awaitManagedExit(t, core, coreHelper, trigger, consumer)
		awaitComposeEvent(t, dir, "group-helper:stop")
		require.True(t, managedLockAvailable(filepath.Join(dir, "core-state", ".core.lock")))
		require.True(t, managedLockAvailable(filepath.Join(dir, "trigger-state", "dws.sqlite.managed.lock")))
		client := http.Client{Timeout: time.Second}
		for _, endpoint := range []string{ready.Endpoint + "/readyz", ready.TriggerEndpoints["dws"] + "/status"} {
			response, err := client.Get(endpoint)
			if response != nil {
				_ = response.Body.Close()
			}
			require.Error(t, err, "%s remained reachable", endpoint)
		}
		require.Contains(t, composeHTTPBody(t, standaloneReady.Endpoint+"/readyz"), "ready")
		require.False(t, managedLockAvailable(standaloneLock))
	})
}

func managedExpectedParent(t *testing.T, event composeFixtureEvent) int {
	t.Helper()
	index := slices.Index(event.Args, "--parent-pid")
	require.True(t, index >= 0 && index+1 < len(event.Args))
	pid, err := strconv.Atoi(event.Args[index+1])
	require.NoError(t, err)
	return pid
}

func observeManagedCore(t *testing.T, dir string, parent *composeProcess) composeFixtureEvent {
	t.Helper()
	core := awaitComposeEvent(t, dir, "core:start")
	require.Equal(t, parent.cmd.Process.Pid, core.Parent)
	protectManagedFixture(t, parent, core.PID, core.PID)
	index := slices.Index(core.Args, "--compose-status-socket")
	require.True(t, index >= 0 && index+1 < len(core.Args))
	socket := core.Args[index+1]
	directory := filepath.Dir(socket)
	require.Equal(t, "s", filepath.Base(socket))
	require.Equal(t, "/tmp", filepath.Dir(directory))
	require.True(t, strings.HasPrefix(filepath.Base(directory), "mass-status-"))
	t.Cleanup(func() {
		if !managedSupervisorKilled(parent) {
			return
		}
		for _, path := range []string{socket, directory} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("remove fixture status path: %v", err)
			}
		}
	})
	return core
}

func protectManagedFixture(t *testing.T, parent *composeProcess, pid, group int) {
	t.Helper()
	actual, err := syscall.Getpgid(pid)
	require.NoError(t, err)
	require.Equal(t, group, actual)
	identity := managedFixtureIdentity(pid)
	require.NotEmpty(t, identity)
	t.Cleanup(func() {
		if !managedSupervisorKilled(parent) || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || identity != managedFixtureIdentity(pid) {
			return
		}
		if actual, err := syscall.Getpgid(pid); err != nil || actual != group {
			return
		}
		if pid == group {
			_ = syscall.Kill(-group, syscall.SIGKILL)
		} else {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		t.Errorf("fixture PID %d still live; sent cleanup SIGKILL", pid)
		require.Eventually(t, func() bool {
			return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		}, 3*time.Second, 20*time.Millisecond, "fixture PID %d did not settle after fallback", pid)
	})
}

func managedFixtureIdentity(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "lstart=", "-o", "command=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func killManagedSupervisor(t *testing.T, process *composeProcess) {
	t.Helper()
	require.NoError(t, process.cmd.Process.Kill())
	require.Error(t, process.wait(t))
	require.True(t, managedSupervisorKilled(process))
}

func managedSupervisorKilled(process *composeProcess) bool {
	select {
	case <-process.done:
		var exit *exec.ExitError
		return errors.As(process.err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
	default:
		return false
	}
}

func awaitManagedExit(t *testing.T, events ...composeFixtureEvent) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, event := range events {
			if !errors.Is(syscall.Kill(event.PID, 0), syscall.ESRCH) {
				return false
			}
		}
		return true
	}, 8*time.Second, 20*time.Millisecond, "orphaned fixture processes did not exit")
}

func managedLockAvailable(path string) bool {
	lock, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer lock.Close()
	return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}
