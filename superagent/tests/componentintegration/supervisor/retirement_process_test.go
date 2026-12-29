package supervisor_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/supervisor"
)

type retirementEntry struct {
	mode          fs.FileMode
	modified      int64
	digest        [sha256.Size]byte
	inode, device uint64
	uid, gid      uint32
	link          string
}

func retirementSnapshot(t *testing.T, root string) map[string]retirementEntry {
	t.Helper()
	snapshot := make(map[string]retirementEntry)
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		stat := info.Sys().(*syscall.Stat_t)
		identity := corehttp.OpenedCredentialFileID(info)
		record := retirementEntry{mode: info.Mode(), modified: info.ModTime().UnixNano(), inode: identity.Inode, device: identity.Device, uid: stat.Uid, gid: stat.Gid}
		if info.Mode().IsRegular() {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			record.digest = sha256.Sum256(content)
		} else if info.Mode()&os.ModeSymlink != 0 {
			record.link, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}
		snapshot[path] = record
		return nil
	}))
	return snapshot
}

func TestRetiredEntrypointsLeaveLegacyDataUntouched(t *testing.T) {
	binary := corefixture.PrebuiltCore(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home, temp := filepath.Join(root, "home"), filepath.Join(root, "tmp")
	legacy := filepath.Join(home, ".mass", "superagent")
	data := filepath.Join(legacy, "data")
	shared := filepath.Join(home, ".massd", "run")
	for _, dir := range []string{temp, filepath.Join(data, "credentials"), filepath.Join(data, "mcp-files"), filepath.Join(data, "massd"), filepath.Join(legacy, "trigger-state"), shared} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	seed := filepath.Join(legacy, "stack.yaml")
	for _, path := range []string{
		filepath.Join(data, "core.sqlite"), filepath.Join(data, "core.sqlite-wal"), filepath.Join(data, "core.sqlite-shm"),
		filepath.Join(data, "massd", "metadata.sqlite"), filepath.Join(data, "credentials", "admin.token"), filepath.Join(data, "mcp-files", "router.env"),
		filepath.Join(legacy, "trigger-state", "github.sqlite"), filepath.Join(shared, "owner.lock"), filepath.Join(shared, "instance.json"),
	} {
		corefixture.WriteFile(t, path, "synthetic old state: "+filepath.Base(path))
	}
	alias := filepath.Join(root, "legacy-alias")
	require.NoError(t, os.Symlink(legacy, alias))
	state := filepath.Join(home, ".superagent")
	explicit := filepath.Join(root, "external-mass.yaml")
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := probe.Addr().String()
	require.NoError(t, probe.Close())
	require.NotEqual(t, "127.0.0.1:24370", address)
	corefixture.WriteFile(t, seed, fmt.Sprintf("core: {dataDir: ./data, listen: %q}\ntriggers: {github: {stateFile: ./trigger-state/github.sqlite}}\nwatchdog: {interval: 1m}\n", address))
	corefixture.WriteFile(t, explicit, fmt.Sprintf("dataDir: %q\nlisten: %q\nmassd: {endpoint: 'ws://127.0.0.1:1/jsonrpc'}\n", data, address))
	before := retirementSnapshot(t, root)
	for _, invocation := range []struct {
		args   []string
		reason string
	}{
		{[]string{"compose", "--config", seed}, "unknown command"},
		{[]string{"supervisor", "--config", seed}, "unknown command"},
		{[]string{"serve", "--config", seed, "--listen", address}, "unknown flag: --config"},
		{[]string{"serve", "--shared-massd", "--listen", address}, "unknown flag: --shared-massd"},
		{[]string{"__compose-log-relay", "2"}, "unknown command"},
		{[]string{"__managed-triggers", "github", "serve", "--compose-core-endpoint", "http://" + address}, "unknown command"},
		{[]string{"__managed-core", "--config", seed, "--compose-config-stdin"}, "unknown flag: --compose-config-stdin"},
		{[]string{"__managed-core", "--config", seed, "--compose-status-socket", filepath.Join(temp, "old.sock")}, "unknown flag: --compose-status-socket"},
		{[]string{"__managed-core", "--config", seed, "--compose-status-trigger", "github"}, "unknown flag: --compose-status-trigger"},
		{[]string{"__managed-core", "--config", seed, "--compose-watchdog-interval", "45s"}, "unknown flag: --compose-watchdog-interval"},
		{[]string{"watchdog"}, `unknown command "watchdog"`},
		{[]string{"__managed-watchdog"}, `unknown command "__managed-watchdog"`},
		{[]string{"serve", "--watchdog"}, "unknown flag: --watchdog"},
		{[]string{"deployment", "check-watchdog"}, `unknown command "check-watchdog"`},
		{[]string{"serve", "--state-dir", state, "--listen", address, "--core-config", seed}, "unknown or invalid fields"},
		{[]string{"core", "serve", "--config", seed}, "unknown or invalid fields"},
		{[]string{"inspect-session-binding", "synthetic", "--config", seed, "--endpoint", "http://" + address}, "unknown or invalid fields"},
		{[]string{"triggers", "github", "check", "--config", seed}, "invalid configuration YAML"},
		{[]string{"triggers", "dws", "serve", "--config", seed}, "invalid configuration YAML"},
		{[]string{"serve", "--state-dir", state, "--listen", address, "--trigger", "old:github:" + seed}, "invalid configuration YAML"},
		{[]string{"serve", "--state-dir", legacy, "--listen", address}, "overlaps reserved path"},
		{[]string{"serve", "--state-dir", alias, "--listen", address}, "aliased deployment path"},
		{[]string{"core", "serve", "--config", explicit}, "existing embedded MASS data directory"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		command := exec.CommandContext(ctx, binary, invocation.args...)
		command.Dir, command.Env = temp, testenv.ProcessEnv(home, temp)
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		command.WaitDelay = time.Second
		output, runErr := command.Output()
		timedOut := ctx.Err()
		cancel()
		var exit *exec.ExitError
		require.ErrorAs(t, runErr, &exit, "%v", invocation.args)
		require.Equal(t, 1, exit.ExitCode(), "%s", exit.Stderr)
		require.NoError(t, timedOut)
		require.Empty(t, output, "must not publish a ready or listening frame")
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(exit.Stderr, &failure), "%s", exit.Stderr)
		require.Contains(t, failure.Error.Message, invocation.reason, "%v", invocation.args)
		label := strings.Join(invocation.args[:min(3, len(invocation.args))], " ")
		require.ErrorIs(t, syscall.Kill(-command.Process.Pid, 0), syscall.ESRCH, "retired path left a process group")
		require.Equal(t, before, retirementSnapshot(t, root), "retired path changed paths, contents, modification time, ownership, links or permissions")
		require.NoDirExists(t, state)
		require.NoFileExists(t, filepath.Join(shared, "massd.sock"))
		require.NoFileExists(t, filepath.Join(temp, "old.sock"))
		listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", address)
		require.NoError(t, err, "fixture port was not reusable")
		require.NoError(t, listener.Close())
		t.Logf("rejected %q, waited pid=%d pgid=%d, files unchanged and port reusable", label, command.Process.Pid, command.Process.Pid)
	}
}

func TestSupervisorUpgradeIgnoresFormerWatchdog(t *testing.T) {
	fixture := newServeFixture(t)
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	initial := fixture.awaitCore(t, endpoint, "ready", "")
	stopSupervisorFixture(t, process, endpoint)

	intentFile := filepath.Join(fixture.state, "deployment.json")
	var intent map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, intentFile)), &intent))
	intent["watchdog"] = json.RawMessage(`{"enabled":true}`)
	intent["logDiagnostics"] = json.RawMessage(`{"components":{"watchdog":{"pipeDroppedBytes":1}}}`)
	legacyIntent, err := json.Marshal(intent)
	require.NoError(t, err)
	corefixture.WriteFile(t, intentFile, string(legacyIntent))

	configFile := filepath.Join(fixture.state, "core-config.json")
	var config map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, configFile)), &config))
	for _, name := range []string{"saved", "effective"} {
		var version map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(config[name], &version))
		version["configYaml"] = json.RawMessage(`"watchdogEvidenceTokenFile: missing.token\n"`)
		config[name], err = json.Marshal(version)
		require.NoError(t, err)
	}
	legacyConfig, err := json.Marshal(config)
	require.NoError(t, err)
	corefixture.WriteFile(t, configFile, string(legacyConfig))

	legacyDir := filepath.Join(fixture.state, "watchdog")
	require.NoError(t, os.Mkdir(legacyDir, 0o700))
	corefixture.WriteFile(t, filepath.Join(legacyDir, "watchdog-config.json"),
		`{"revision":1,"lastEffectiveRevision":1,"settings":{"Interval":1000000,"Timeout":1000000000,"Runtime":"claude"}}`)
	legacyFiles := retirementSnapshot(t, legacyDir)
	settlementFile := filepath.Join(fixture.state, "watchdog-settled.json")
	corefixture.WriteFile(t, settlementFile, `{"generation":"ABCDEFGHIJKLMNOPQRSTUVWXYZ","pid":123}`)
	legacySettlement := retirementSnapshot(t, settlementFile)

	restarted, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	status := fixture.awaitCore(t, endpoint, "ready", initial.Core.Generation)
	require.Equal(t, initial.DeploymentID, status.DeploymentID)
	require.Equal(t, initial.ExecutionState, status.ExecutionState)
	observed := fixture.cli(t, endpoint, "status")
	require.NotContains(t, string(observed), `"watchdog"`)

	token := strings.TrimSpace(readFixtureFile(t, fixture.management))
	managementPath := supervisor.APIPrefix + "/components/watchdog"
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, managementPath + "/status"},
		{http.MethodPost, managementPath + "/check"},
		{http.MethodPost, managementPath + "/start"},
		{http.MethodPost, managementPath + "/stop"},
		{http.MethodPost, managementPath + "/restart"},
		{http.MethodGet, managementPath + "/config"},
		{http.MethodPut, managementPath + "/config"},
		{http.MethodPost, managementPath + "/config/apply"},
		{http.MethodGet, "/internal/watchdog/evidence"},
		{http.MethodGet, "/internal/supervisor/core/watchdog-mass"},
		{http.MethodGet, "/apis/watchdog/v1/status"},
		{http.MethodPost, "/apis/watchdog/v1/check"},
		{http.MethodGet, "/apis/watchdog/v1/config"},
	} {
		request, err := http.NewRequestWithContext(t.Context(), route.method, endpoint+route.path, http.NoBody)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := fixture.http.Do(request)
		require.NoError(t, err, "%s %s", route.method, route.path)
		_, drainErr := io.Copy(io.Discard, response.Body)
		require.NoError(t, response.Body.Close())
		require.NoError(t, drainErr)
		require.Equal(t, http.StatusNotFound, response.StatusCode, "%s %s", route.method, route.path)
	}
	code, _ := fixture.request(t, endpoint, "/apis/core/v1/issues", "")
	require.Equal(t, http.StatusOK, code)
	stopSupervisorFixture(t, restarted, endpoint)
	require.Equal(t, legacyFiles, retirementSnapshot(t, legacyDir))
	require.Equal(t, legacySettlement, retirementSnapshot(t, settlementFile))
}

func TestInitializedSupervisorRejectsRetiredBootstrap(t *testing.T) {
	fixture := newServeFixture(t)
	bootstrap := filepath.Join(fixture.root, "bootstrap")
	require.NoError(t, os.Mkdir(bootstrap, 0o700))
	coreSeed := filepath.Join(bootstrap, "core.yaml")
	triggerSeed := filepath.Join(bootstrap, "trigger.yaml")
	retired := filepath.Join(bootstrap, "old-stack.yaml")
	const legacyYAML = "core: {dataDir: ./old}\ntriggers: {dws: {}}\nwatchdog: {interval: 1m}\n"
	corefixture.WriteFile(t, coreSeed, fmt.Sprintf("massd: {endpoint: 'ws://127.0.0.1:1/jsonrpc', socket: %q, tokenFile: missing.token}\n", filepath.Join(bootstrap, "mass.sock")))
	corefixture.WriteFile(t, triggerSeed, dwsSupervisorYAML("alpha", "ask"))
	corefixture.WriteFile(t, retired, legacyYAML)
	trigger := "alpha:dws:" + triggerSeed

	first, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0", "--core-config", coreSeed, "--trigger", trigger)
	original := fixture.awaitCore(t, endpoint, "backoff", "")
	require.Equal(t, "massd_unavailable", original.Core.Reason)
	require.True(t, original.Triggers["alpha"].Enabled)
	stopSupervisorFixture(t, first, endpoint)
	recordPath := filepath.Join(fixture.state, "core-config.json")
	saved := readFixtureFile(t, recordPath)

	restart := func(flags ...string) {
		process, endpoint := fixture.startSupervisor(t, append([]string{"--listen", "127.0.0.1:0"}, flags...)...)
		status := fixture.awaitCore(t, endpoint, "backoff", "")
		require.Equal(t, original.DeploymentID, status.DeploymentID)
		require.Equal(t, "massd_unavailable", status.Core.Reason)
		require.True(t, status.Triggers["alpha"].Enabled)
		stopSupervisorFixture(t, process, endpoint)
	}
	restart("--core-config", coreSeed, "--trigger", trigger)
	alternate := filepath.Join(bootstrap, "alternate.yaml")
	corefixture.WriteFile(t, alternate, "massd: {endpoint: 'ws://127.0.0.1:2/jsonrpc', tokenFile: another-missing.token}\n")
	restart("--core-config", alternate)
	require.Equal(t, saved, readFixtureFile(t, recordPath), "a valid alternate seed cannot replace initialized configuration")

	reject := func(reason string, flags ...string) {
		t.Helper()
		stateBefore := retirementSnapshot(t, fixture.home)
		inputBefore := retirementSnapshot(t, bootstrap)
		process := fixture.launch(t, append([]string{"serve", "--listen", "127.0.0.1:0"}, flags...)...)
		var exit *exec.ExitError
		require.ErrorAs(t, process.wait(t), &exit)
		require.Equal(t, 1, exit.ExitCode())
		require.Empty(t, readFixtureFile(t, process.stdout), "must reject before publishing a listening frame")
		require.Contains(t, readFixtureFile(t, process.logs), reason)
		require.ErrorIs(t, syscall.Kill(-process.cmd.Process.Pid, 0), syscall.ESRCH)
		require.Equal(t, stateBefore, retirementSnapshot(t, fixture.home))
		require.Equal(t, inputBefore, retirementSnapshot(t, bootstrap))
	}
	reject("unknown or invalid fields", "--core-config", retired)
	reject("invalid configuration YAML", "--trigger", "alpha:dws:"+retired)
	corefixture.WriteFile(t, coreSeed, legacyYAML)
	corefixture.WriteFile(t, triggerSeed, legacyYAML)
	reject("unknown or invalid fields", "--core-config", coreSeed)
	reject("invalid configuration YAML", "--trigger", trigger)
	restart()
	require.NoDirExists(t, filepath.Join(fixture.home, ".massd"))
}

func TestSupervisorRefusesIncompleteCoreBootstrapWithoutSeed(t *testing.T) {
	fixture := newServeFixture(t)
	require.NoError(t, os.Mkdir(fixture.state, 0o700))
	statePath := filepath.Join(fixture.state, "deployment.json")
	const pending = `{"deploymentId":"fixture","running":false,"coreBootstrapPending":true,"revision":1,"restarts":{}}`
	corefixture.WriteFile(t, statePath, pending)

	process := fixture.launch(t, "serve", "--listen", "127.0.0.1:0")
	var exit *exec.ExitError
	require.ErrorAs(t, process.wait(t), &exit)
	require.Equal(t, 1, exit.ExitCode())
	require.Empty(t, readFixtureFile(t, process.stdout))
	require.Contains(t, readFixtureFile(t, process.logs), "Core bootstrap requires a valid --core-config or a saved configuration")
	require.ErrorIs(t, syscall.Kill(-process.cmd.Process.Pid, 0), syscall.ESRCH)
	if readFixtureFile(t, statePath) != pending {
		t.Fatal("refused bootstrap rewrote the existing deployment record")
	}
	require.NoFileExists(t, filepath.Join(fixture.state, "core-config.json"))
	require.NoFileExists(t, filepath.Join(fixture.state, "core-settled.json"))
	require.NoDirExists(t, filepath.Join(fixture.home, ".massd"))
	require.True(t, managedLockAvailable(filepath.Join(fixture.state, ".supervisor.lock")))
	require.True(t, managedLockAvailable(filepath.Join(fixture.state, "core", ".core.lock")))
}
