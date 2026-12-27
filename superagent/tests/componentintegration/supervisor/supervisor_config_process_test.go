package supervisor_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/supervisor"
)

func TestSupervisorConfigLifecycle(t *testing.T) {
	fixture := newSupervisorFixture(t)
	process, endpoint := fixture.start(t, "127.0.0.1:0", 10*time.Second)
	first := fixture.await(t, endpoint, "ready", "")
	path := supervisor.APIPrefix + "/components/core/config"
	status, raw := supervisorConfigRequest(t, fixture, endpoint, http.MethodGet, path, "", "", nil)
	require.Equal(t, http.StatusUnauthorized, status)
	status, _ = supervisorConfigRequest(t, fixture, endpoint, http.MethodGet, corehttp.ComponentConfigPath, supervisorTestToken, "", nil)
	require.Equal(t, http.StatusNotFound, status)
	initial := readSupervisorConfig(t, fixture, endpoint)
	require.EqualValues(t, 1, initial.SavedRevision)
	require.Equal(t, initial.SavedRevision, initial.AppliedRevision)
	massToken, err := os.ReadFile(filepath.Join(fixture.dir, "mass.token"))
	require.NoError(t, err)
	require.NotContains(t, initial.ConfigYAML, string(massToken))
	require.Contains(t, initial.ConfigYAML, "mass.token")

	candidate := initial.ConfigYAML + "sessions:\n  ticket:\n    templates:\n      - name: review\n        runtimeRef: codex\n"
	save := corehttp.ConfigUpdate{ExpectedRevision: &initial.SavedRevision, ConfigYAML: candidate}
	status, raw = supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, path, supervisorTestToken, "", save)
	require.Equal(t, http.StatusOK, status, "%s", raw)
	staged := readSupervisorConfig(t, fixture, endpoint)
	require.EqualValues(t, 2, staged.SavedRevision)
	require.Equal(t, initial.AppliedRevision, staged.AppliedRevision)
	require.True(t, staged.PendingRestart)
	require.Equal(t, first.Core, fixture.cli(t, endpoint, "status").Core)
	status, _ = supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, path, supervisorTestToken, "", save)
	require.Equal(t, http.StatusConflict, status)
	status, _ = supervisorConfigRequest(t, fixture, endpoint, http.MethodPost, path+"/apply", supervisorTestToken, "stale", corehttp.ConfigApply{ExpectedRevision: &initial.SavedRevision})
	require.Equal(t, http.StatusConflict, status)
	apply := corehttp.ConfigApply{ExpectedRevision: &staged.SavedRevision}
	status, raw = supervisorConfigRequest(t, fixture, endpoint, http.MethodPost, path+"/apply", supervisorTestToken, "apply-review", apply)
	require.Equal(t, http.StatusAccepted, status, "%s", raw)
	var accepted supervisor.Status
	require.NoError(t, json.Unmarshal(raw, &accepted))
	second := fixture.await(t, endpoint, "ready", first.Core.Generation)
	requireCoreReaped(t, first.Core)
	current := readSupervisorConfig(t, fixture, endpoint)
	require.EqualValues(t, 2, current.AppliedRevision)
	require.False(t, current.PendingRestart)
	status, raw = supervisorConfigRequest(t, fixture, endpoint, http.MethodPost, path+"/apply", supervisorTestToken, "apply-review", apply)
	require.Equal(t, http.StatusAccepted, status, "%s", raw)
	var replay supervisor.Status
	require.NoError(t, json.Unmarshal(raw, &replay))
	require.Equal(t, accepted.OperationRevision, replay.OperationRevision)
	require.Equal(t, second.Core, replay.Core)

	bad := strings.Replace(candidate, "sessions:\n", "sessions:\n  router:\n    runtimeRef: different-router\n", 1)
	status, raw = supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, path, supervisorTestToken, "", corehttp.ConfigUpdate{ExpectedRevision: &current.SavedRevision, ConfigYAML: bad})
	require.Equal(t, http.StatusOK, status, "%s", raw)
	failing := readSupervisorConfig(t, fixture, endpoint)
	status, raw = supervisorConfigRequest(t, fixture, endpoint, http.MethodPost, path+"/apply", supervisorTestToken, "apply-incompatible", corehttp.ConfigApply{ExpectedRevision: &failing.SavedRevision})
	require.Equal(t, http.StatusAccepted, status, "%s", raw)
	fallback := fixture.await(t, endpoint, "ready", second.Core.Generation)
	requireCoreReaped(t, second.Core)
	rolledBack := readSupervisorConfig(t, fixture, endpoint)
	require.EqualValues(t, 3, rolledBack.SavedRevision)
	require.EqualValues(t, 2, rolledBack.AppliedRevision)
	require.True(t, rolledBack.PendingRestart)
	require.Equal(t, &corehttp.ConfigFailure{Revision: 3, Reason: "startup_failed"}, rolledBack.LastFailure)

	fixture.cli(t, endpoint, "stop")
	fixture.await(t, endpoint, "stopped", "")
	requireCoreReaped(t, fallback.Core)
	offline := readSupervisorConfig(t, fixture, endpoint)
	require.Zero(t, offline.AppliedRevision)
	require.EqualValues(t, 2, offline.LastEffectiveRevision)
	lock, err := childproc.LockFile(fixture.coreLock())
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	save = corehttp.ConfigUpdate{ExpectedRevision: &offline.SavedRevision, ConfigYAML: candidate}
	status, _ = supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, path, supervisorTestToken, "", save)
	require.Equal(t, http.StatusConflict, status)
	require.NoError(t, lock.Close())
	status, raw = supervisorConfigRequest(t, fixture, endpoint, http.MethodPut, path, supervisorTestToken, "", save)
	require.Equal(t, http.StatusOK, status, "%s", raw)
	stopSupervisorFixture(t, process, endpoint)

	command := exec.CommandContext(t.Context(), fixture.binary, "core-config", "read",
		"--state-dir", filepath.Join(fixture.dir, "deployment"), "--config", filepath.Join(fixture.dir, "core.yaml"))
	command.Env, command.Dir = fixture.environment(), fixture.dir
	output, err := command.Output()
	require.NoError(t, err)
	var direct corehttp.ConfigView
	require.NoError(t, json.Unmarshal(output, &direct))
	require.EqualValues(t, 4, direct.SavedRevision)
	require.Zero(t, direct.AppliedRevision)
	replacement, endpoint := fixture.start(t, strings.TrimPrefix(endpoint, "http://"), 10*time.Second)
	fixture.await(t, endpoint, "stopped", "")
	fixture.cli(t, endpoint, "start")
	last := fixture.await(t, endpoint, "ready", fallback.Core.Generation)
	require.EqualValues(t, 4, readSupervisorConfig(t, fixture, endpoint).AppliedRevision)
	stopSupervisorFixture(t, replacement, endpoint)
	requireCoreReaped(t, last.Core)
	fixture.checkMassd(t)
}

func readSupervisorConfig(t *testing.T, fixture *supervisorFixture, endpoint string) corehttp.ConfigView {
	t.Helper()
	status, raw := supervisorConfigRequest(t, fixture, endpoint, http.MethodGet, supervisor.APIPrefix+"/components/core/config", supervisorTestToken, "", nil)
	require.Equal(t, http.StatusOK, status, "%s", raw)
	var view corehttp.ConfigView
	require.NoError(t, json.Unmarshal(raw, &view))
	return view
}

func supervisorConfigRequest(t *testing.T, fixture *supervisorFixture, endpoint, method, path, token, requestID string, input any) (int, []byte) {
	t.Helper()
	var body io.Reader = http.NoBody
	if input != nil {
		raw, err := json.Marshal(input)
		require.NoError(t, err)
		body = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, body)
	require.NoError(t, err)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if requestID != "" {
		request.Header.Set("Idempotency-Key", requestID)
	}
	response, err := fixture.client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, raw
}
