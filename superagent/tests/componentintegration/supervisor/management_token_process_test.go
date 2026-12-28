//go:build darwin || linux

package supervisor_test

import (
	"context"
	"crypto/subtle"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/supervisor"
)

const (
	managementTokenBeforePublish = "management_token_before_publish"
	managementTokenAfterPublish  = "management_token_after_publish"
)

func TestSupervisorManagementTokenPublishRecovery(t *testing.T) {
	for _, cut := range []string{managementTokenBeforePublish, managementTokenAfterPublish} {
		t.Run(cut, func(t *testing.T) {
			fixture := newServeFixture(t)
			entries, err := os.ReadDir(fixture.home)
			require.NoError(t, err)
			require.Empty(t, entries)
			process, relay, _ := pauseManagementTokenPublish(t, fixture, cut)
			beforePath := fixture.management
			temps := managementTokenTemps(t, fixture.state)
			if cut == managementTokenBeforePublish {
				require.NoFileExists(t, fixture.management)
				require.Len(t, temps, 1)
				beforePath = temps[0]
			} else {
				require.Empty(t, temps)
			}
			before, previous := readPrivateManagementToken(t, beforePath)
			killManagedSupervisor(t, process)
			awaitManagedExit(t, relay.pid)
			requireLifecycleGroupsGone(t, process.cmd.Process.Pid, relay.pid)
			require.True(t, managedLockAvailable(filepath.Join(fixture.state, ".supervisor.lock")))

			resumed, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
			final, token := readPrivateManagementToken(t, fixture.management)
			if cut == managementTokenAfterPublish {
				require.True(t, os.SameFile(before, final) && previous == token, "the published credential changed")
				require.Empty(t, managementTokenTemps(t, fixture.state))
			} else {
				remaining, abandoned := readPrivateManagementToken(t, beforePath)
				require.True(t, os.SameFile(before, remaining) && previous == abandoned, "the unpublished file was changed")
				require.False(t, os.SameFile(before, final) || previous == token, "an unpublished credential was reused")
				require.Equal(t, temps, managementTokenTemps(t, fixture.state))
			}
			statusPath := supervisor.APIPrefix + "/status"
			code, _ := fixture.request(t, endpoint, statusPath, "")
			require.Equal(t, http.StatusUnauthorized, code)
			code, _ = fixture.request(t, endpoint, statusPath, strings.TrimSpace(token))
			require.Equal(t, http.StatusOK, code)
			ready := fixture.awaitCore(t, endpoint, "ready", "")
			stopSupervisorFixture(t, resumed, endpoint)
			requireCoreReaped(t, ready.Core)
			requireDeploymentReleased(t, fixture.state, endpoint)
		})
	}
}

func TestSupervisorRejectsForeignManagementToken(t *testing.T) {
	t.Run("publish_collision", func(t *testing.T) {
		fixture := newServeFixture(t)
		process, relay, release := pauseManagementTokenPublish(t, fixture, managementTokenBeforePublish)
		require.NoFileExists(t, fixture.management)
		target := filepath.Join(fixture.root, "foreign-token")
		const foreign = "a fixture sentinel outside the deployment"
		require.NoError(t, os.WriteFile(target, []byte(foreign), 0o600))
		require.NoError(t, os.Symlink(target, fixture.management))
		before, err := os.Lstat(fixture.management)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(release, nil, 0o600))
		requireManagementTokenRejection(t, process, "publish management token")
		awaitManagedExit(t, relay.pid)
		requireLifecycleGroupsGone(t, relay.pid)
		require.Empty(t, managementTokenTemps(t, fixture.state))

		reopened := fixture.launch(t, "serve", "--listen", "127.0.0.1:0")
		requireManagementTokenRejection(t, reopened, "management.token must be a private unaliased credential")
		after, err := os.Lstat(fixture.management)
		require.NoError(t, err)
		require.True(t, os.SameFile(before, after) && after.Mode()&os.ModeSymlink != 0)
		require.Equal(t, foreign, readFixtureFile(t, target))
	})

	t.Run("legacy_hardlink", func(t *testing.T) {
		fixture := newServeFixture(t)
		process, relay, _ := pauseManagementTokenPublish(t, fixture, managementTokenBeforePublish)
		temps := managementTokenTemps(t, fixture.state)
		require.Len(t, temps, 1)
		original, token := readPrivateManagementToken(t, temps[0])
		require.NoError(t, os.Link(temps[0], fixture.management))
		killManagedSupervisor(t, process)
		awaitManagedExit(t, relay.pid)
		requireLifecycleGroupsGone(t, process.cmd.Process.Pid, relay.pid)

		reopened := fixture.launch(t, "serve", "--listen", "127.0.0.1:0")
		requireManagementTokenRejection(t, reopened, "management.token must be a private unaliased credential")
		for _, path := range []string{fixture.management, temps[0]} {
			info, err := os.Lstat(path)
			require.NoError(t, err)
			require.True(t, os.SameFile(original, info))
			require.EqualValues(t, 2, info.Sys().(*syscall.Stat_t).Nlink)
			require.Equal(t, 1, subtle.ConstantTimeCompare([]byte(token), []byte(readFixtureFile(t, path))), "the multiply linked credential was changed")
		}
	})
}

func pauseManagementTokenPublish(t *testing.T, fixture *serveFixture, stage string) (*fixtureProcess, lifecycleProcess, string) {
	t.Helper()
	instrumented := os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.True(t, filepath.IsAbs(instrumented), "provide the instrumented Core binary")
	binary := filepath.Join(fixture.root, "superagent-clock")
	require.NoError(t, testpeer.InstallBinary(instrumented, binary))
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	command := fixture.command(t, "serve", "--listen", "127.0.0.1:0")
	command.Path, command.Args[0] = binary, binary
	command.Env = append(command.Env, "SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	process := startFixtureProcess(t, command, fixture.root)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(release, nil, 0o600)) })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)), "did not hit %s", stage)
	relay := observeSupervisorRelay(t, process)
	t.Cleanup(func() {
		select {
		case <-process.done:
		default:
			killManagedSupervisor(t, process)
			awaitManagedExit(t, relay.pid)
		}
	})
	require.Empty(t, readFixtureFile(t, process.stdout), "must not publish listening before the token is durable")
	return process, relay, release
}

func managementTokenTemps(t *testing.T, dir string) []string {
	t.Helper()
	temps, err := filepath.Glob(filepath.Join(dir, ".management-token-*"))
	require.NoError(t, err)
	return temps
}

func readPrivateManagementToken(t *testing.T, path string) (os.FileInfo, string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	stat := info.Sys().(*syscall.Stat_t)
	require.EqualValues(t, os.Geteuid(), stat.Uid)
	require.EqualValues(t, 1, stat.Nlink)
	token := readFixtureFile(t, path)
	require.GreaterOrEqual(t, len(strings.TrimSpace(token)), 32)
	return info, token
}

func requireManagementTokenRejection(t *testing.T, process *fixtureProcess, reason string) {
	t.Helper()
	var exit *exec.ExitError
	require.ErrorAs(t, process.wait(t), &exit)
	require.Equal(t, 1, exit.ExitCode())
	requireLifecycleGroupsGone(t, process.cmd.Process.Pid)
	require.Empty(t, readFixtureFile(t, process.stdout))
	require.Contains(t, readFixtureFile(t, process.logs), reason)
}
