package supervisor_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/supervisor"
)

var supervisorTestToken = strings.Repeat("s", 40)

func TestSupervisorCoreLifecycle(t *testing.T) {
	fixture := newSupervisorFixture(t)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 10*time.Second)
	first := fixture.await(t, endpoint, "ready", "")
	require.Greater(t, first.Core.PID, 1)
	require.False(t, managedLockAvailable(fixture.coreLock()))
	require.Equal(t, http.StatusOK, fixture.response(t, endpoint, http.MethodGet, "/apis/core/v1/issues", "", "", ""))
	require.Equal(t, http.StatusUnauthorized, fixture.response(t, endpoint, http.MethodGet, supervisor.APIPrefix+"/status", "", "", ""))
	require.Equal(t, http.StatusForbidden, fixture.response(t, endpoint, http.MethodPost, supervisor.APIPrefix+"/deployment/stop", supervisorTestToken, "http://foreign.invalid", ""))
	for _, role := range []string{"router", "issue", "ticket"} {
		require.Equal(t, http.StatusUnauthorized, fixture.response(t, endpoint, http.MethodPost, "/apis/mcp/"+role, supervisorTestToken, endpoint, ""))
	}
	require.Equal(t, http.StatusBadRequest, fixture.response(t, endpoint, http.MethodPost, supervisor.APIPrefix+"/components/core/restart", supervisorTestToken, "", ""))
	require.Equal(t, http.StatusNotFound, fixture.response(t, endpoint, http.MethodPost, supervisor.APIPrefix+"/components/core/stop", supervisorTestToken, "", ""))

	require.NoError(t, syscall.Kill(first.Core.PID, syscall.SIGKILL))
	backoff := fixture.await(t, endpoint, "backoff", "")
	require.NotNil(t, backoff.Core.RetryAt)
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	second := fixture.await(t, endpoint, "ready", first.Core.Generation)
	require.Equal(t, first.Revision, second.Revision)
	requireCoreReaped(t, first.Core)
	require.Equal(t, second.Core, fixture.cli(t, endpoint, "status").Core)

	require.NoError(t, syscall.Kill(second.Core.PID, syscall.SIGSTOP))
	resumed := false
	t.Cleanup(func() {
		if !resumed {
			_ = syscall.Kill(second.Core.PID, syscall.SIGCONT)
		}
	})
	fixture.await(t, endpoint, "stopping", "")
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	require.NoError(t, syscall.Kill(second.Core.PID, syscall.SIGCONT))
	resumed = true
	failedHealth := second
	second = fixture.await(t, endpoint, "ready", failedHealth.Core.Generation)
	requireCoreReaped(t, failedHealth.Core)

	request := fixture.cli(t, endpoint, "restart-core", "--request-id", "restart-once")
	third := fixture.await(t, endpoint, "ready", second.Core.Generation)
	require.Equal(t, request.OperationRevision, third.Revision)
	replayed := fixture.cli(t, endpoint, "restart-core", "--request-id", "restart-once")
	require.Equal(t, request.OperationRevision, replayed.OperationRevision)
	require.Equal(t, third.Core, replayed.Core)
	requireCoreReaped(t, second.Core)

	stopped := fixture.cli(t, endpoint, "stop")
	require.Equal(t, stopped.Revision, fixture.cli(t, endpoint, "stop").Revision)
	fixture.await(t, endpoint, "stopped", "")
	requireCoreReaped(t, third.Core)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	require.NoDirExists(t, filepath.Join(fixture.dir, "deployment", "core", "massd"))
	stopSupervisorFixture(t, process, endpoint)

	replacement, sameEndpoint := fixture.start(t, strings.TrimPrefix(endpoint, "http://"), 10*time.Second)
	require.Equal(t, endpoint, sameEndpoint)
	restored := fixture.await(t, endpoint, "stopped", "")
	require.Equal(t, first.DeploymentID, restored.DeploymentID)
	require.Equal(t, stopped.Revision, restored.Revision)
	require.Equal(t, request.OperationRevision, fixture.cli(t, endpoint, "restart-core", "--request-id", "restart-once").OperationRevision)
	require.Equal(t, http.StatusConflict, fixture.response(t, endpoint, http.MethodPost, supervisor.APIPrefix+"/components/core/restart", supervisorTestToken, "", "new-request"))
	started := fixture.cli(t, endpoint, "start")
	require.Equal(t, started.Revision, fixture.cli(t, endpoint, "start").Revision)
	fourth := fixture.await(t, endpoint, "ready", third.Core.Generation)
	stopSupervisorFixture(t, replacement, endpoint)
	requireCoreReaped(t, fourth.Core)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	require.True(t, managedLockAvailable(filepath.Join(fixture.dir, "deployment", ".supervisor.lock")))

	active, sameEndpoint := fixture.start(t, strings.TrimPrefix(endpoint, "http://"), 10*time.Second)
	require.Equal(t, endpoint, sameEndpoint)
	fifth := fixture.await(t, endpoint, "ready", fourth.Core.Generation)
	require.Equal(t, started.Revision, fifth.Revision)
	stopSupervisorFixture(t, active, endpoint)
	requireCoreReaped(t, fifth.Core)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	require.True(t, managedLockAvailable(filepath.Join(fixture.dir, "deployment", ".supervisor.lock")))
	fixture.checkMassd(t)
}

func TestSupervisorCoreWaitsForIndexCommit(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, fixture.binary, "provide the instrumented Core binary")
	first, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second)
	ready := fixture.await(t, endpoint, "ready", "").Core
	stopSupervisorFixture(t, first, endpoint)
	requireCoreReaped(t, ready)

	db, err := sql.Open("sqlite", filepath.Join(fixture.dir, "deployment", "core", "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "DROP INDEX outbox_delivery_pending")
	require.NoError(t, err)
	indexCount := func() int {
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='outbox_delivery_pending'").Scan(&count))
		return count
	}
	require.Zero(t, indexCount())

	const stage = "query_indexes_before_commit"
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	fixture.childEnv = []string{"SUPERAGENT_TEST_GATE_STAGE=" + stage, "SUPERAGENT_TEST_GATE_DIR=" + gate}
	migrating, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second)
	t.Cleanup(func() { corefixture.WriteFile(t, release, "released") })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)))
	starting := fixture.await(t, endpoint, "starting", ready.Generation).Core
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/apis/core/v1/issues", "", "", ""))
	require.Zero(t, indexCount())
	corefixture.WriteFile(t, release, "released")
	ready = fixture.await(t, endpoint, "ready", "").Core
	require.Equal(t, starting.Generation, ready.Generation)
	require.Equal(t, 1, indexCount())
	stopSupervisorFixture(t, migrating, endpoint)
	requireCoreReaped(t, ready)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	fixture.checkMassd(t)
}

func TestSupervisorCoreProbeDeadline(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.stall.Store(true)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 500*time.Millisecond)
	backoff := fixture.await(t, endpoint, "backoff", "")
	require.Equal(t, "startup_timeout", backoff.Core.Reason)
	require.Zero(t, backoff.Core.PID)
	require.NotNil(t, backoff.Core.RetryAt)
	fixture.cli(t, endpoint, "stop")
	fixture.await(t, endpoint, "stopped", "")
	fixture.requireSavedExternalBootstrap(t)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	attempts := fixture.probes.Load()
	require.Positive(t, attempts)
	require.Never(t, func() bool { return fixture.probes.Load() > attempts }, 750*time.Millisecond, 25*time.Millisecond)
	stopSupervisorFixture(t, process, endpoint)
	fixture.stall.Store(false)
	fixture.checkMassd(t)
}

func TestSupervisorCoreRejectsLostParentBeforeAdmission(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, fixture.binary, "provide the instrumented Core binary")
	const stage = "core_before_parent_check"
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	fixture.childEnv = []string{"SUPERAGENT_TEST_GATE_STAGE=" + stage, "SUPERAGENT_TEST_GATE_DIR=" + gate}
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	t.Cleanup(func() { corefixture.WriteFile(t, release, "released") })
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)))
	starting := fixture.await(t, endpoint, "starting", "").Core
	require.Greater(t, starting.PID, 1)
	protectManagedFixture(t, process, starting.PID, starting.PID)
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodGet, "/readyz", "", "", ""))
	fixture.requireSavedExternalBootstrap(t)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	killManagedSupervisor(t, process)
	corefixture.WriteFile(t, release, "released")
	awaitManagedExit(t, starting.PID)
	require.ErrorIs(t, syscall.Kill(-starting.PID, 0), syscall.ESRCH)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	fixture.requireSavedExternalBootstrap(t)
	proofPath := filepath.Join(fixture.dir, "deployment", "core-settled.json")
	var proof struct{ Phase string }
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, proofPath)), &proof))
	require.Equal(t, "prepared", proof.Phase, "the orphan must not have been admitted or written a settlement")
	require.NoError(t, os.Remove(proofPath))

	fixture.childEnv = nil
	replacement, sameEndpoint := fixture.start(t, strings.TrimPrefix(endpoint, "http://"), 15*time.Second)
	require.Equal(t, endpoint, sameEndpoint)
	blocked := fixture.await(t, endpoint, "blocked", "").Core
	require.Equal(t, "cleanup_unknown", blocked.Reason)
	require.Equal(t, starting.Generation, blocked.Generation)
	require.Zero(t, blocked.PID)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	fixture.requireSavedExternalBootstrap(t)
	require.Zero(t, fixture.probes.Load())
	require.NoError(t, replacement.cmd.Process.Signal(syscall.SIGTERM))
	require.Error(t, replacement.wait(t))
	require.True(t, managedLockAvailable(filepath.Join(fixture.dir, "deployment", ".supervisor.lock")))
	fixture.checkMassd(t)
}

func TestSupervisorCoreRecoversWhenParentDiesBeforeFork(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, fixture.binary, "provide the instrumented Core binary")
	const stage = "core_launch_persisted_before_fork"
	gate := t.TempDir()
	fixture.childEnv = []string{"SUPERAGENT_TEST_GATE_STAGE=" + stage, "SUPERAGENT_TEST_GATE_DIR=" + gate}
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second)
	relay := observeSupervisorRelay(t, process)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)))
	starting := fixture.await(t, endpoint, "starting", "")
	require.Zero(t, starting.Core.PID)
	stateDir := filepath.Join(fixture.dir, "deployment")
	var persisted struct{ UnsettledGeneration string }
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, filepath.Join(stateDir, "deployment.json"))), &persisted))
	require.Equal(t, starting.Core.Generation, persisted.UnsettledGeneration)
	fixture.requireSavedExternalBootstrap(t)
	require.Zero(t, fixture.probes.Load(), "the parent must not probe before Core admission")
	require.True(t, managedLockAvailable(fixture.coreLock()))

	killManagedSupervisor(t, process)
	awaitManagedExit(t, relay.pid)
	requireLifecycleGroupsGone(t, process.cmd.Process.Pid, relay.pid)
	require.True(t, managedLockAvailable(fixture.coreLock()))

	require.NoError(t, os.Remove(filepath.Join(fixture.dir, "core.yaml")))
	fixture.childEnv = nil
	replacement, sameEndpoint := fixture.startUsingCoreConfig(t, strings.TrimPrefix(endpoint, "http://"), 15*time.Second, "")
	require.Equal(t, endpoint, sameEndpoint)
	ready := fixture.await(t, endpoint, "ready", starting.Core.Generation)
	require.Equal(t, starting.DeploymentID, ready.DeploymentID)
	require.Equal(t, starting.Revision, ready.Revision)
	require.Positive(t, fixture.probes.Load(), "replacement must reach the configured external MASS")
	require.NoDirExists(t, filepath.Join(fixture.dir, ".massd"))
	stopSupervisorFixture(t, replacement, endpoint)
	requireCoreReaped(t, ready.Core)
	requireDeploymentReleased(t, stateDir, endpoint)
	fixture.checkMassd(t)
}

func TestStoppedSupervisorSavesFirstExternalCoreBootstrap(t *testing.T) {
	t.Run("unsettled", func(t *testing.T) {
		testStoppedSupervisorSavesFirstExternalCoreBootstrap(t, false)
	})
	t.Run("settled", func(t *testing.T) {
		testStoppedSupervisorSavesFirstExternalCoreBootstrap(t, true)
	})
}

func testStoppedSupervisorSavesFirstExternalCoreBootstrap(t *testing.T, settleFirst bool) {
	t.Helper()
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, fixture.binary, "provide the instrumented Core binary")
	const stage = "core_launch_persisted_before_fork"
	gate := t.TempDir()
	fixture.childEnv = []string{"SUPERAGENT_TEST_GATE_STAGE=" + stage, "SUPERAGENT_TEST_GATE_DIR=" + gate}
	original, endpoint := fixture.startUsingCoreConfig(t, "127.0.0.1:0", 15*time.Second, "")
	relay := observeSupervisorRelay(t, original)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)))
	starting := fixture.await(t, endpoint, "starting", "")
	require.Zero(t, starting.Core.PID)
	stateDir := filepath.Join(fixture.dir, "deployment")
	require.NoFileExists(t, filepath.Join(stateDir, "core-config.json"))

	stopping := fixture.cli(t, endpoint, "stop")
	require.False(t, stopping.DesiredRunning)
	type launchIntent struct {
		Running             bool
		UnsettledGeneration string
	}
	var persisted launchIntent
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, filepath.Join(stateDir, "deployment.json"))), &persisted))
	require.False(t, persisted.Running)
	require.Equal(t, starting.Core.Generation, persisted.UnsettledGeneration)
	proofPath := filepath.Join(stateDir, "core-settled.json")
	var proof struct{ Phase string }
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, proofPath)), &proof))
	require.Equal(t, "prepared", proof.Phase)
	killManagedSupervisor(t, original)
	awaitManagedExit(t, relay.pid)
	requireLifecycleGroupsGone(t, original.cmd.Process.Pid, relay.pid)

	fixture.childEnv = nil
	listen := strings.TrimPrefix(endpoint, "http://")
	if settleFirst {
		settler, sameEndpoint := fixture.startUsingCoreConfig(t, listen, 15*time.Second, "")
		require.Equal(t, endpoint, sameEndpoint)
		settled := fixture.await(t, endpoint, "stopped", "")
		require.False(t, settled.DesiredRunning)
		require.Equal(t, starting.DeploymentID, settled.DeploymentID)
		require.Equal(t, stopping.Revision, settled.Revision)
		require.NoFileExists(t, filepath.Join(stateDir, "core-config.json"))
		stopSupervisorFixture(t, settler, endpoint)
	}

	explicit, sameEndpoint := fixture.start(t, listen, 15*time.Second)
	require.Equal(t, endpoint, sameEndpoint)
	fixture.requireSavedExternalBootstrap(t)
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, proofPath)), &proof))
	require.Equal(t, "revoked", proof.Phase)
	var settledIntent launchIntent
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, filepath.Join(stateDir, "deployment.json"))), &settledIntent))
	require.Empty(t, settledIntent.UnsettledGeneration)
	require.False(t, settledIntent.Running)
	stopped := fixture.await(t, endpoint, "stopped", "")
	require.False(t, stopped.DesiredRunning)
	require.Equal(t, starting.DeploymentID, stopped.DeploymentID)
	require.Equal(t, stopping.Revision, stopped.Revision)
	require.Zero(t, stopped.Core.PID)
	require.Zero(t, fixture.probes.Load(), "saving the seed must not start a stopped deployment")
	require.NoDirExists(t, filepath.Join(fixture.dir, ".massd"))
	stopSupervisorFixture(t, explicit, endpoint)

	require.NoError(t, os.Remove(filepath.Join(fixture.dir, "core.yaml")))
	restored, sameEndpoint := fixture.startUsingCoreConfig(t, listen, 15*time.Second, "")
	require.Equal(t, endpoint, sameEndpoint)
	stopped = fixture.await(t, endpoint, "stopped", "")
	require.False(t, stopped.DesiredRunning)
	require.Equal(t, stopping.Revision, stopped.Revision)
	fixture.requireSavedExternalBootstrap(t)
	require.Zero(t, fixture.probes.Load())
	require.True(t, fixture.cli(t, endpoint, "start").DesiredRunning)
	ready := fixture.await(t, endpoint, "ready", starting.Core.Generation)
	require.Equal(t, starting.DeploymentID, ready.DeploymentID)
	require.Positive(t, fixture.probes.Load(), "enabling the deployment must reach the saved external MASS")
	require.NoDirExists(t, filepath.Join(fixture.dir, ".massd"))
	stopSupervisorFixture(t, restored, endpoint)
	requireCoreReaped(t, ready.Core)
	requireDeploymentReleased(t, stateDir, endpoint)
	fixture.checkMassd(t)
}

func TestSupervisorCoreRecoversBeforeLateUnadmittedChildResumes(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.binary = os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, fixture.binary, "provide the instrumented Core binary")
	const stage = "core_before_parent_check"
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	fixture.childEnv = []string{"SUPERAGENT_TEST_GATE_STAGE=" + stage, "SUPERAGENT_TEST_GATE_DIR=" + gate}
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second)
	relay := observeSupervisorRelay(t, process)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)))
	starting := fixture.await(t, endpoint, "starting", "")
	observeOrphanCandidate(t, process, starting.Core.PID, process.cmd.Process.Pid, starting.Core.PID, " __managed-core ")
	t.Cleanup(func() { corefixture.WriteFile(t, release, "released") })
	fixture.requireSavedExternalBootstrap(t)
	require.Zero(t, fixture.probes.Load(), "the paused child must not probe before admission")
	require.True(t, managedLockAvailable(fixture.coreLock()))
	killManagedSupervisor(t, process)
	awaitManagedExit(t, relay.pid)

	require.NoError(t, os.Remove(filepath.Join(fixture.dir, "core.yaml")))
	fixture.childEnv = nil
	replacement, sameEndpoint := fixture.startUsingCoreConfig(t, strings.TrimPrefix(endpoint, "http://"), 15*time.Second, "")
	require.Equal(t, endpoint, sameEndpoint)
	status := fixture.await(t, endpoint, "ready", starting.Core.Generation)
	require.Equal(t, starting.DeploymentID, status.DeploymentID)
	require.Equal(t, starting.Revision, status.Revision)
	require.Positive(t, fixture.probes.Load(), "replacement must reach the configured external MASS")
	require.NoDirExists(t, filepath.Join(fixture.dir, ".massd"))
	ready := status.Core
	require.NoError(t, syscall.Kill(starting.Core.PID, 0), "the old unadmitted process must still be paused")
	corefixture.WriteFile(t, release, "released")
	awaitManagedExit(t, starting.Core.PID)
	requireCoreReaped(t, starting.Core)
	require.Equal(t, ready.Generation, fixture.await(t, endpoint, "ready", "").Core.Generation)
	stopSupervisorFixture(t, replacement, endpoint)
	requireCoreReaped(t, ready)
	requireLifecycleGroupsGone(t, process.cmd.Process.Pid, relay.pid)
	requireDeploymentReleased(t, filepath.Join(fixture.dir, "deployment"), endpoint)
	fixture.checkMassd(t)
}

func TestSupervisorCoreParentLoss(t *testing.T) {
	fixture := newSupervisorFixture(t)
	original, endpoint := fixture.start(t, "127.0.0.1:0", 10*time.Second)
	first := fixture.await(t, endpoint, "ready", "")
	protectManagedFixture(t, original, first.Core.PID, first.Core.PID)
	killManagedSupervisor(t, original)
	awaitManagedExit(t, first.Core.PID)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	replacement, sameEndpoint := fixture.start(t, strings.TrimPrefix(endpoint, "http://"), 10*time.Second)
	require.Equal(t, endpoint, sameEndpoint)
	second := fixture.await(t, endpoint, "ready", first.Core.Generation)
	require.Equal(t, first.DeploymentID, second.DeploymentID)
	require.Equal(t, first.Revision, second.Revision)
	stopSupervisorFixture(t, replacement, endpoint)
	require.True(t, managedLockAvailable(fixture.coreLock()))
	fixture.checkMassd(t)
}

func TestSupervisorCoreUnconfirmedCleanup(t *testing.T) {
	fixture := newSupervisorFixture(t)
	stateDir := filepath.Join(fixture.dir, "deployment")
	require.NoError(t, os.Mkdir(stateDir, 0o700))
	statePath := filepath.Join(stateDir, "deployment.json")
	initial := `{"deploymentId":"fixture","running":true,"revision":1,"restarts":{},"unsettledGeneration":"ABCDEFGHIJKLMNOPQRSTUVWXYZ","cleanupBlocked":true}`
	require.NoError(t, os.WriteFile(statePath, []byte(initial), 0o600))
	denied := fixture.launchUsingCoreConfig(t, "127.0.0.1:0", time.Second, filepath.Join(fixture.dir, "core.yaml"))
	var exit *exec.ExitError
	require.ErrorAs(t, denied.wait(t), &exit)
	require.Equal(t, 1, exit.ExitCode())
	requireLifecycleGroupsGone(t, denied.cmd.Process.Pid)
	require.Empty(t, readFixtureFile(t, denied.stdout))
	require.Contains(t, readFixtureFile(t, denied.logs), "cannot save first Core configuration")
	require.Contains(t, readFixtureFile(t, denied.logs), "omit --core-config")
	require.Contains(t, readFixtureFile(t, denied.logs), "cleanup_unknown")
	require.Equal(t, initial, readFixtureFile(t, statePath))
	require.NoDirExists(t, filepath.Join(stateDir, "core"))
	require.NoFileExists(t, filepath.Join(stateDir, "core-config.json"))
	require.Zero(t, fixture.probes.Load())

	process, endpoint := fixture.startUsingCoreConfig(t, "127.0.0.1:0", time.Second, "")
	status := fixture.await(t, endpoint, "blocked", "")
	require.Equal(t, "cleanup_unknown", status.Core.Reason)
	require.Equal(t, http.StatusConflict, fixture.response(t, endpoint, http.MethodPost, supervisor.APIPrefix+"/components/core/restart", supervisorTestToken, "", "retry"))
	require.Equal(t, http.StatusConflict, fixture.response(t, endpoint, http.MethodPost, supervisor.APIPrefix+"/deployment/start", supervisorTestToken, "", ""))
	require.False(t, fixture.cli(t, endpoint, "stop").DesiredRunning)
	require.Zero(t, fixture.probes.Load())
	require.NoDirExists(t, filepath.Join(stateDir, "core"))
	require.NoFileExists(t, filepath.Join(stateDir, "core-config.json"))
	require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
	require.Error(t, process.wait(t))
	require.Contains(t, readFixtureFile(t, process.logs), "cleanup_unknown")
	require.True(t, managedLockAvailable(filepath.Join(stateDir, ".supervisor.lock")))
}

type supervisorFixture struct {
	binary       string
	dir          string
	massEndpoint string
	stall        atomic.Bool
	probes       atomic.Int32
	client       *http.Client
	childEnv     []string
}

func newSupervisorFixture(t *testing.T) *supervisorFixture {
	t.Helper()
	binary := corefixture.PrebuiltCore(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	fixture := &supervisorFixture{binary: binary, dir: dir, client: &http.Client{Timeout: time.Second}}
	t.Cleanup(fixture.client.CloseIdleConnections)
	massToken := strings.Repeat("m", 40)
	instance, err := massd.Start(t.Context(), massd.Options{
		DataDir: filepath.Join(dir, "mass"), ExplicitRuntimesOnly: true, Transport: transport.Options{FixtureV7Methods: true, Token: massToken, WriteTimeout: time.Second},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		require.NoError(t, instance.Shutdown(ctx))
		t.Log("external MASS storage and RPC shut down by the test host")
	})
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		fixture.probes.Add(1)
		if fixture.stall.Load() {
			<-request.Context().Done()
			return
		}
		instance.Handler().ServeHTTP(w, request)
	}))
	t.Cleanup(func() {
		address := external.Listener.Addr().String()
		external.Close()
		listener, err := new(net.ListenConfig).Listen(context.WithoutCancel(t.Context()), "tcp", address)
		require.NoError(t, err, "external MASS listener was not released")
		require.NoError(t, listener.Close())
		t.Logf("external MASS TCP listener released: %s", address)
	})
	fixture.massEndpoint = "ws" + strings.TrimPrefix(external.URL, "http") + "/jsonrpc"
	t.Logf("external MASS owned by test host pid=%d: %s", os.Getpid(), fixture.massEndpoint)
	config := fmt.Sprintf("dataDir: ./deployment/core\nmassd:\n  endpoint: %q\n  tokenFile: ./mass.token\n", fixture.massEndpoint)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "core.yaml"), []byte(config), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mass.token"), []byte(massToken), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "management.token"), []byte(supervisorTestToken), 0o600))
	return fixture
}

func (fixture *supervisorFixture) environment() []string {
	return []string{
		"HOME=" + fixture.dir, "PATH=" + fixture.dir, "TMPDIR=" + fixture.dir,
		"GORACE=atexit_sleep_ms=0", "OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none",
	}
}

func (fixture *supervisorFixture) start(t *testing.T, listen string, timeout time.Duration, flags ...string) (*fixtureProcess, string) {
	t.Helper()
	return fixture.startUsingCoreConfig(t, listen, timeout, filepath.Join(fixture.dir, "core.yaml"), flags...)
}

func (fixture *supervisorFixture) startUsingCoreConfig(t *testing.T, listen string, timeout time.Duration, coreConfig string, flags ...string) (*fixtureProcess, string) {
	t.Helper()
	process := fixture.launchUsingCoreConfig(t, listen, timeout, coreConfig, flags...)
	var frame processStartup
	require.Eventually(t, func() bool {
		data, _ := os.ReadFile(process.stdout)
		return json.Unmarshal(data, &frame) == nil && frame.Status == "listening" && frame.Endpoint != ""
	}, 5*time.Second, 20*time.Millisecond, "Supervisor did not publish its management endpoint")
	t.Logf("Supervisor pid=%d pgid=%d listening at %s", process.cmd.Process.Pid, process.cmd.Process.Pid, frame.Endpoint)
	return process, frame.Endpoint
}

func (fixture *supervisorFixture) launchUsingCoreConfig(t *testing.T, listen string, timeout time.Duration, coreConfig string, flags ...string) *fixtureProcess {
	t.Helper()
	output, err := os.CreateTemp(fixture.dir, "supervisor-stdout-")
	require.NoError(t, err)
	defer output.Close()
	logs, err := os.CreateTemp(fixture.dir, "supervisor-stderr-")
	require.NoError(t, err)
	defer logs.Close()
	args := []string{
		"serve", "--state-dir", filepath.Join(fixture.dir, "deployment"),
		"--token-file", filepath.Join(fixture.dir, "management.token"), "--listen", listen,
		"--parent-pid", strconv.Itoa(os.Getpid()), "--startup-timeout", timeout.String(),
	}
	if coreConfig != "" {
		args = append(args, "--core-config", coreConfig)
	}
	command := exec.CommandContext(context.WithoutCancel(t.Context()), fixture.binary, append(args, flags...)...)
	command.Env, command.Dir = append(fixture.environment(), fixture.childEnv...), fixture.dir
	command.Stdout, command.Stderr = output, logs
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, command.Start())
	process := &fixtureProcess{cmd: command, stdout: output.Name(), logs: logs.Name(), done: make(chan struct{})}
	go func() {
		defer close(process.done)
		process.err = command.Wait()
	}()
	t.Cleanup(func() {
		select {
		case <-process.done:
		default:
			_ = command.Process.Signal(syscall.SIGTERM)
			select {
			case <-process.done:
			case <-time.After(35 * time.Second):
				_ = command.Process.Kill()
				t.Error("Supervisor cleanup exceeded the deadline")
				select {
				case <-process.done:
				case <-time.After(2 * time.Second):
					t.Error("Supervisor was not reaped")
				}
			}
		}
		process.cleanupObservedDependents(t)
		require.NotContains(t, readFixtureFile(t, process.logs), "DATA RACE")
		require.NotContains(t, readFixtureFile(t, process.logs), supervisorTestToken)
	})
	return process
}

func (fixture *supervisorFixture) await(t *testing.T, endpoint, state, previousGeneration string) supervisor.Status {
	t.Helper()
	var status supervisor.Status
	require.Eventually(t, func() bool {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+supervisor.APIPrefix+"/status", http.NoBody)
		if err != nil {
			return false
		}
		request.Header.Set("Authorization", "Bearer "+supervisorTestToken)
		response, err := fixture.client.Do(request)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		var sample supervisor.Status
		if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&sample) != nil {
			return false
		}
		core := sample.Core
		if core.State != state || (previousGeneration != "" && core.Generation == previousGeneration) {
			return false
		}
		status = sample
		return true
	}, 12*time.Second, 20*time.Millisecond, "Core did not reach %s", state)
	if state == "ready" {
		group, err := syscall.Getpgid(status.Core.PID)
		require.NoError(t, err)
		require.Equal(t, status.Core.PID, group)
		t.Logf("Core generation=%s ready pid=%d pgid=%d", status.Core.Generation, status.Core.PID, group)
	}
	return status
}

func (fixture *supervisorFixture) response(t *testing.T, endpoint, method, path, token, origin, key string) int {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, http.NoBody)
	require.NoError(t, err)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := fixture.client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	return response.StatusCode
}

func (fixture *supervisorFixture) cli(t *testing.T, endpoint, action string, flags ...string) supervisor.Status {
	t.Helper()
	output, err := fixture.cliOutput(t, endpoint, action, flags...)
	require.NoError(t, err, "%s", output)
	var status supervisor.Status
	require.NoError(t, json.Unmarshal(output, &status), "%s", output)
	return status
}

func (fixture *supervisorFixture) cliOutput(t *testing.T, endpoint, action string, flags ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	args := []string{"deployment", action, "--endpoint", endpoint, "--token-file", filepath.Join(fixture.dir, "management.token")}
	command := exec.CommandContext(ctx, fixture.binary, append(args, flags...)...)
	command.Env, command.Dir = fixture.environment(), fixture.dir
	command.WaitDelay = time.Second
	return command.CombinedOutput()
}

func (fixture *supervisorFixture) coreLock() string {
	return filepath.Join(fixture.dir, "deployment", "core", ".core.lock")
}

func (fixture *supervisorFixture) requireSavedExternalBootstrap(t *testing.T) {
	t.Helper()
	state := filepath.Join(fixture.dir, "deployment")
	var record struct {
		Source string
		Saved  struct {
			Revision   uint64
			ConfigYAML string
		}
	}
	data := readFixtureFile(t, filepath.Join(state, "core-config.json"))
	require.NoError(t, json.Unmarshal([]byte(data), &record))
	require.Equal(t, filepath.Join(fixture.dir, "core.yaml"), record.Source)
	require.EqualValues(t, 1, record.Saved.Revision)
	require.Contains(t, record.Saved.ConfigYAML, fixture.massEndpoint)
	require.Contains(t, record.Saved.ConfigYAML, "tokenFile: ./mass.token")
	require.NotContains(t, data, strings.Repeat("m", 40))
	require.NoFileExists(t, filepath.Join(state, "core", "core.sqlite"))
}

func (fixture *supervisorFixture) checkMassd(t *testing.T) {
	t.Helper()
	mass, err := client.New(fixture.massEndpoint, strings.Repeat("m", 40), client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 1,
	})
	require.NoError(t, err)
	defer mass.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, mass.Initialize(ctx, nil, nil))
	t.Logf("external MASS still responds after Supervisor exit: %s", fixture.massEndpoint)
}

func requireCoreReaped(t *testing.T, core supervisor.CoreStatus) {
	t.Helper()
	require.Greater(t, core.PID, 1)
	require.ErrorIs(t, syscall.Kill(core.PID, 0), syscall.ESRCH)
	require.ErrorIs(t, syscall.Kill(-core.PID, 0), syscall.ESRCH)
	t.Logf("Core generation=%s reaped pid=%d; pgid=%d is absent", core.Generation, core.PID, core.PID)
}

func stopSupervisorFixture(t *testing.T, process *fixtureProcess, endpoint string) {
	t.Helper()
	require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, process.wait(t), "%s", readFixtureFile(t, process.logs))
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", strings.TrimPrefix(endpoint, "http://"))
	require.NoError(t, err, "management listener was not released")
	require.NoError(t, listener.Close())
	require.ErrorIs(t, syscall.Kill(process.cmd.Process.Pid, 0), syscall.ESRCH)
	t.Logf("Supervisor Wait settled pid=%d; management listener released: %s", process.cmd.Process.Pid, endpoint)
}
