package watchdog_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/watchdogfixture"
)

func TestWatchdogCompose(t *testing.T) {
	binary := watchdogfixture.BuildSuperagent(t)
	dir := t.TempDir()
	seedComposeReplies(t, filepath.Join(dir, "core-state"))
	peerDir, log := peerFixture(t, "gated-invalid")
	const interval = 300 * time.Millisecond
	path, _ := writeWatchdogCompose(t, dir, interval)
	pid, endpoint, logs, process := startWatchdogCompose(t, binary, path, peerDir)

	first := awaitComposeTurn(t, log, 1)
	require.Equal(t, pid, watchdogfixture.ParentPID(t, first.ParentPID), "Claude is a direct child of the Core process")
	require.Equal(t, corehttp.WatchdogSnapshot{Enabled: true, Running: true}, readWatchdogSnapshot(t, endpoint))
	require.Never(t, func() bool { return len(readPeerEvents(log)) > 1 }, 2*interval, 15*time.Millisecond)
	assertWatchdogPrompt(t, first)

	writePeerMode(t, peerDir, "suspected_missed_acceptance")
	require.NoError(t, os.WriteFile(filepath.Join(peerDir, "release"), nil, 0o600))
	second := awaitComposeTurn(t, log, 2)
	require.NotEqual(t, first.SessionID, second.SessionID)
	require.Equal(t, first.ParentPID, second.ParentPID)
	var snapshot corehttp.WatchdogSnapshot
	require.Eventually(t, func() bool {
		snapshot = readWatchdogSnapshot(t, endpoint)
		return snapshot.Latest != nil && snapshot.Latest.Status == "finding"
	}, 5*time.Second, 15*time.Millisecond)
	require.True(t, snapshot.Enabled)
	require.True(t, snapshot.Running)
	require.Equal(t, "mass-i1-t9", snapshot.Latest.TicketID)
	require.Equal(t, "mass-i1", snapshot.Latest.IssueID)
	require.Equal(t, "Fixture assessment.", snapshot.Latest.Judgment)
	require.Equal(t, "Review the fixture reply.", snapshot.Latest.Recommendation)
	data, err := os.ReadFile(logs)
	require.NoError(t, err)
	require.Contains(t, string(data), `"reason":"invalid_output"`)
	require.NotContains(t, string(data), snapshot.Latest.Judgment)
	require.NotContains(t, string(data), snapshot.Latest.Recommendation)

	writePeerMode(t, peerDir, "hang")
	active := awaitComposeTurn(t, log, 3)
	require.NoError(t, process.Stop(t))
	watchdogfixture.AssertReleased(t, []int{first.PID, second.PID, active.PID}, 3)
	require.NoDirExists(t, active.Cwd)
}

func seedComposeReplies(t *testing.T, coreDir string) {
	t.Helper()
	config, err := core.LoadComposeConfig(filepath.Join(filepath.Dir(coreDir), "stack.yaml"),
		strings.NewReader("dataDir: "+filepath.Base(coreDir)+"\n"))
	require.NoError(t, err)
	store, err := core.OpenStore(t.Context(), config, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	db, err := sql.Open("sqlite", filepath.Join(coreDir, "core.sqlite"))
	require.NoError(t, err)
	watchdogfixture.SeedReplies(t, db)
	require.NoError(t, db.Close())
}

func writeWatchdogCompose(t *testing.T, dir string, interval time.Duration) (string, string) {
	t.Helper()
	path := filepath.Join(dir, "stack.yaml")
	config := fmt.Sprintf(`rootDir: .
core:
  listen: 127.0.0.1:0
  externalURL: http://127.0.0.1:24370
  dataDir: core-state
  sessions:
    router: {workspace: ./core-state/router-workspace}
watchdog: {interval: %s}
`, interval)
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	return path, config
}

func readWatchdogSnapshot(t *testing.T, endpoint string) corehttp.WatchdogSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/apis/core/v1/watchdog", http.NoBody)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var snapshot corehttp.WatchdogSnapshot
	require.NoError(t, json.NewDecoder(response.Body).Decode(&snapshot))
	return snapshot
}

func startWatchdogCompose(t *testing.T, binary, path, peerDir string) (int, string, string, *watchdogfixture.Process) {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), binary, "compose", "--config", path)
	cmd.Env = append(os.Environ(), "PATH="+peerDir, "GORACE=atexit_sleep_ms=0", "OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none")
	process := watchdogfixture.StartProcess(t, cmd)
	var ready struct{ Status, Endpoint string }
	err := process.WaitReady(12*time.Second, 15*time.Millisecond, func() bool {
		data, _ := os.ReadFile(process.StdoutPath)
		return json.Unmarshal(data, &ready) == nil && ready.Status == "ready" && ready.Endpoint != ""
	})
	require.NoError(t, err, "start Watchdog Compose")
	return cmd.Process.Pid, ready.Endpoint, process.StderrPath, process
}

func awaitComposeTurn(t *testing.T, log string, count int) peerEvent {
	t.Helper()
	var turns []peerEvent
	require.Eventually(t, func() bool {
		turns = readPeerEvents(log)
		return len(turns) >= count
	}, 12*time.Second, 15*time.Millisecond)
	return turns[count-1]
}
