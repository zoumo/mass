package supervisor_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/supervisor"
	"github.com/zoumo/mass/superagent/watchdog"
)

func TestSupervisorWatchdogLifecycle(t *testing.T) {
	fixture := newSupervisorFixture(t)
	fixture.stall.Store(true)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 15*time.Second, "--watchdog")
	path := supervisor.APIPrefix + "/components/watchdog/"
	require.Equal(t, http.StatusUnauthorized, fixture.response(t, endpoint, http.MethodGet, path+"status", "", "", ""))
	require.Equal(t, http.StatusUnauthorized, fixture.response(t, endpoint, http.MethodPost, path+"check", "", "", ""))
	require.Equal(t, http.StatusForbidden, fixture.response(t, endpoint, http.MethodPost, path+"stop", supervisorTestToken, "https://foreign.invalid", ""))
	require.Equal(t, http.StatusNotFound, fixture.response(t, endpoint, http.MethodGet, watchdog.StatusPath, supervisorTestToken, "", ""))
	require.Equal(t, http.StatusNotFound, fixture.response(t, endpoint, http.MethodGet, corehttp.WatchdogMASSPath, supervisorTestToken, "", ""))
	require.Equal(t, http.StatusNotFound, fixture.response(t, endpoint, http.MethodGet, session.WatchdogEvidencePath, supervisorTestToken, "", ""))
	waiting := fixture.cli(t, endpoint, "status").Watchdog
	require.NotNil(t, waiting)
	require.Zero(t, waiting.PID)
	fixture.stall.Store(false)
	core := fixture.await(t, endpoint, "ready", "").Core
	first := awaitSupervisorWatchdog(t, fixture, endpoint, "ready", "")
	group, err := syscall.Getpgid(first.PID)
	require.NoError(t, err)
	require.Equal(t, first.PID, group)
	require.NotEqual(t, core.PID, first.PID)
	lockPath := filepath.Join(fixture.dir, "deployment", "watchdog", watchdog.InstanceLock)
	require.False(t, managedLockAvailable(lockPath))

	check := func(want string) {
		t.Helper()
		output, err := fixture.cliOutput(t, endpoint, "check-watchdog", "--timeout", "2s")
		require.NoError(t, err, "%s", output)
		var result watchdog.Result
		require.NoError(t, json.Unmarshal(output, &result))
		require.Equal(t, want, result.Reason)
	}
	check("no_candidate")
	fixture.stall.Store(true)
	fixture.cli(t, endpoint, "restart-core", "--request-id", "roll-core")
	check("evidence_unavailable")
	require.Equal(t, first, *fixture.cli(t, endpoint, "status").Watchdog)
	fixture.stall.Store(false)
	core = fixture.await(t, endpoint, "ready", core.Generation).Core
	check("no_candidate")
	require.Equal(t, first, *fixture.cli(t, endpoint, "status").Watchdog)

	settings := filepath.Join(fixture.dir, "watchdog.yaml")
	require.NoError(t, os.WriteFile(settings, []byte("runtime: claude\ntimeout: 4s\ninterval: 0s\n"), 0o600))
	output, err := fixture.cliOutput(t, endpoint, "save-watchdog-config", "--expected-revision", "1", "--file", settings)
	require.NoError(t, err, "%s", output)
	var saved corehttp.ConfigView
	require.NoError(t, json.Unmarshal(output, &saved))
	require.EqualValues(t, 2, saved.SavedRevision)
	require.EqualValues(t, 1, saved.AppliedRevision)
	require.True(t, saved.PendingRestart)
	applied := fixture.cli(t, endpoint, "apply-watchdog-config", "--expected-revision", "2", "--request-id", "apply-watchdog")
	second := awaitSupervisorWatchdog(t, fixture, endpoint, "ready", first.Generation)
	requireCoreReaped(t, first.CoreStatus)
	require.Equal(t, core, fixture.cli(t, endpoint, "status").Core)
	require.Equal(t, applied.OperationRevision, fixture.cli(t, endpoint, "apply-watchdog-config", "--expected-revision", "2", "--request-id", "apply-watchdog").OperationRevision)
	output, err = fixture.cliOutput(t, endpoint, "watchdog-config")
	require.NoError(t, err, "%s", output)
	require.NoError(t, json.Unmarshal(output, &saved))
	require.EqualValues(t, 2, saved.AppliedRevision)
	require.False(t, saved.PendingRestart)

	fixture.cli(t, endpoint, "stop-watchdog")
	stopped := awaitSupervisorWatchdog(t, fixture, endpoint, "stopped", "")
	require.False(t, stopped.Enabled)
	requireCoreReaped(t, second.CoreStatus)
	require.True(t, managedLockAvailable(lockPath))
	require.Equal(t, http.StatusServiceUnavailable, fixture.response(t, endpoint, http.MethodPost, path+"check", supervisorTestToken, "", ""))
	fixture.cli(t, endpoint, "start-watchdog")
	last := awaitSupervisorWatchdog(t, fixture, endpoint, "ready", second.Generation)
	fixture.cli(t, endpoint, "stop")
	fixture.await(t, endpoint, "stopped", "")
	requireCoreReaped(t, last.CoreStatus)
	requireCoreReaped(t, core)
	require.True(t, managedLockAvailable(lockPath))
	stopSupervisorFixture(t, process, endpoint)
}

func awaitSupervisorWatchdog(t *testing.T, fixture *supervisorFixture, endpoint, state, previous string) supervisor.WatchdogStatus {
	t.Helper()
	var observed supervisor.WatchdogStatus
	require.Eventually(t, func() bool {
		code, data, err := supervisorTriggerRequest(t.Context(), fixture, endpoint, http.MethodGet, supervisor.APIPrefix+"/status", nil)
		var sample supervisor.Status
		if err != nil || code != http.StatusOK || json.Unmarshal(data, &sample) != nil || sample.Watchdog == nil ||
			sample.Watchdog.State != state || previous != "" && sample.Watchdog.Generation == previous {
			return false
		}
		observed = *sample.Watchdog
		return true
	}, 12*time.Second, 50*time.Millisecond, "Watchdog did not reach %s", state)
	return observed
}
