//go:build darwin || linux

package supervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/supervisor"
)

type serveFixture struct {
	*sharedFixture
	root, temp, state, management string
	http                          *http.Client
}

func newServeFixture(t *testing.T) *serveFixture {
	t.Helper()
	root, err := testpeer.ShortFixtureRoot(os.TempDir(), "s11-")
	require.NoError(t, err)
	home, temp := filepath.Join(root, "h"), filepath.Join(root, "t")
	run := filepath.Join(home, ".massd", "run")
	fixture := &serveFixture{
		sharedFixture: &sharedFixture{
			home: home, core: filepath.Join(root, "superagent"), massd: filepath.Join(root, "massd"),
			run: run, socket: filepath.Join(run, "massd.sock"), receipt: filepath.Join(run, "instance.json"), lock: filepath.Join(run, "owner.lock"),
		},
		root: root, temp: temp, state: filepath.Join(home, ".superagent"),
		management: filepath.Join(home, ".superagent", supervisor.ManagementTokenFile),
		http:       &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}},
	}
	fixture.stopBinary = fixture.massd
	t.Cleanup(func() {
		fixture.http.CloseIdleConnections()
		if err := errors.Join(fixture.stop(), fixture.waitForExit()); err != nil || fixture.unreaped {
			t.Errorf("preserving fixture %s, shutdown not confirmed: %v", root, err)
			return
		}
		fixture.checkLog(t, filepath.Join(run, "massd.log"))
		require.NoError(t, os.RemoveAll(root))
		require.NoDirExists(t, root)
		t.Logf("fixture owner lock, socket and isolated root released: %s", root)
	})
	require.NoError(t, os.Mkdir(home, 0o700))
	require.NoError(t, os.Mkdir(temp, 0o700))
	installSharedBinary(t, "superagent", fixture.core)
	installSharedBinary(t, "massd-race", fixture.massd)
	return fixture
}

func (fixture *serveFixture) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	command := exec.CommandContext(context.WithoutCancel(t.Context()), fixture.core, args...)
	command.Dir, command.Env = fixture.temp, testenv.ProcessEnv(fixture.home, fixture.temp)
	return command
}

func (fixture *serveFixture) launch(t *testing.T, args ...string) *fixtureProcess {
	t.Helper()
	return fixture.launchWithStderr(t, nil, args...)
}

func (fixture *serveFixture) launchWithStderr(t *testing.T, sink *os.File, args ...string) *fixtureProcess {
	t.Helper()
	return fixture.launchCommand(t, fixture.command(t, args...), sink)
}

func (fixture *serveFixture) launchCommand(t *testing.T, command *exec.Cmd, sink *os.File) *fixtureProcess {
	t.Helper()
	require.Equal(t, fixture.root, filepath.Dir(command.Path), "Supervisor must run a fixture-owned executable")
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := os.CreateTemp(fixture.root, "stdout-")
	require.NoError(t, err)
	defer stdout.Close()
	stderr, err := os.CreateTemp(fixture.root, "stderr-")
	require.NoError(t, err)
	defer stderr.Close()
	command.Stdout, command.Stderr = stdout, stderr
	if sink != nil {
		command.Stderr = sink
	}
	require.NoError(t, command.Start())
	process := &fixtureProcess{cmd: command, stdout: stdout.Name(), logs: stderr.Name(), done: make(chan struct{}), ownedProgram: command.Path}
	go func() {
		defer close(process.done)
		process.err = command.Wait()
	}()
	t.Cleanup(func() {
		if !process.captureFixtureDependents(t) {
			fixture.unreaped = true
		}
		select {
		case <-process.done:
		default:
			_ = command.Process.Signal(syscall.SIGTERM)
			select {
			case <-process.done:
			case <-time.After(10 * time.Second):
				t.Error("fixture required forced cleanup")
				_ = command.Process.Kill()
				select {
				case <-process.done:
				case <-time.After(time.Second):
					fixture.unreaped = true
				}
			}
		}
		if !process.cleanupObservedDependents(t) {
			fixture.unreaped = true
		}
		fixture.checkLog(t, process.logs)
	})
	return process
}

func (fixture *serveFixture) startSupervisor(t *testing.T, flags ...string) (*fixtureProcess, string) {
	t.Helper()
	process := fixture.launch(t, append([]string{"serve"}, flags...)...)
	return process, awaitManagementEndpoint(t, process)
}

func awaitManagementEndpoint(t *testing.T, process *fixtureProcess) string {
	t.Helper()
	var endpoint string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(process.stdout)
		var frame processStartup
		if err != nil || json.Unmarshal(data, &frame) != nil || frame.Status != "listening" || frame.Endpoint == "" {
			return false
		}
		endpoint = frame.Endpoint
		return true
	}, 5*time.Second, 20*time.Millisecond, "Supervisor did not open the management endpoint")
	t.Logf("Supervisor pid=%d management=%s", process.cmd.Process.Pid, endpoint)
	return endpoint
}

func (fixture *serveFixture) request(t *testing.T, origin, path, credential string) (int, []byte) {
	t.Helper()
	return fixture.requestWithContext(t.Context(), t, origin, path, credential)
}

func (fixture *serveFixture) requestWithContext(ctx context.Context, t *testing.T, origin, path, credential string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path, http.NoBody)
	require.NoError(t, err)
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	response, err := fixture.http.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, data
}

func (fixture *serveFixture) awaitCore(t *testing.T, origin, state, previousGeneration string) supervisor.Status {
	t.Helper()
	token := strings.TrimSpace(readFixtureFile(t, fixture.management))
	var status supervisor.Status
	require.Eventually(t, func() bool {
		code, data := fixture.request(t, origin, supervisor.APIPrefix+"/status", token)
		var observed supervisor.Status
		if code != http.StatusOK || json.Unmarshal(data, &observed) != nil {
			return false
		}
		status = observed
		return observed.Core.State == state && (previousGeneration == "" || observed.Core.Generation != previousGeneration)
	}, 12*time.Second, 30*time.Millisecond, "Core did not reach %s; last observation %+v", state, status.Core)
	t.Logf("Core state=%s generation=%s pid=%d execution=%s", status.Core.State, status.Core.Generation, status.Core.PID, status.ExecutionState)
	return status
}

func (fixture *serveFixture) cli(t *testing.T, endpoint string, args ...string) []byte {
	t.Helper()
	command := fixture.command(t, append([]string{"deployment", "--endpoint", endpoint}, args...)...)
	output, err := command.Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		var problem struct {
			Error struct{ Message string } `json:"error"`
		}
		if json.Unmarshal(exit.Stderr, &problem) == nil {
			switch problem.Error.Message {
			case "massd.endpoint must be a ws/wss MASS endpoint",
				"massd.tokenFile must be a readable private regular file",
				"Core configuration revision has changed",
				"Supervisor request failed":
				t.Fatalf("deployment %s: %v: %s", args[0], err, problem.Error.Message)
			}
		}
	}
	require.NoError(t, err, "deployment %s (unrecognized stderr withheld)", args[0])
	return output
}

func TestSupervisorServeZeroConfig(t *testing.T) {
	fixture := newServeFixture(t)
	entries, err := os.ReadDir(fixture.home)
	require.NoError(t, err)
	require.Empty(t, entries)
	process, endpoint := fixture.startSupervisor(t)
	require.Equal(t, "http://127.0.0.1:24370", endpoint)
	first := fixture.awaitCore(t, endpoint, "ready", "")
	require.True(t, first.DesiredRunning)
	require.Equal(t, "not_configured", first.ExecutionState)
	require.Empty(t, first.Triggers)
	require.NoDirExists(t, filepath.Join(fixture.state, "core", "massd"))
	tokenInfo, err := os.Lstat(fixture.management)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), tokenInfo.Mode())
	massIdentity := fixture.identity(t)
	socketBefore, err := os.Lstat(fixture.socket)
	require.NoError(t, err)
	require.NotZero(t, socketBefore.Mode()&os.ModeSocket)

	code, _ := fixture.request(t, endpoint, supervisor.APIPrefix+"/status", "")
	require.Equal(t, http.StatusUnauthorized, code)
	code, _ = fixture.request(t, endpoint, "/apis/core/v1/issues", "")
	require.Equal(t, http.StatusOK, code)
	code, _ = fixture.request(t, endpoint, "/internal/supervisor/core/execution-config", strings.TrimSpace(readFixtureFile(t, fixture.management)))
	require.Equal(t, http.StatusNotFound, code)
	var observed supervisor.Status
	require.NoError(t, json.Unmarshal(fixture.cli(t, endpoint, "status"), &observed))
	require.Equal(t, first, observed)
	var operation supervisor.Status
	require.NoError(t, json.Unmarshal(fixture.cli(t, endpoint, "restart-core", "--request-id", "zero-config-restart"), &operation))
	second := fixture.awaitCore(t, endpoint, "ready", first.Core.Generation)
	require.Equal(t, first.DeploymentID, second.DeploymentID)
	require.Equal(t, operation.OperationRevision, second.Revision)
	requireCoreReaped(t, first.Core)
	stopSupervisorFixture(t, process, endpoint)
	requireCoreReaped(t, second.Core)
	require.True(t, managedLockAvailable(filepath.Join(fixture.state, ".supervisor.lock")))
	require.True(t, managedLockAvailable(filepath.Join(fixture.state, "core", ".core.lock")))
	require.Equal(t, massIdentity, fixture.identity(t))
	socketAfter, err := os.Lstat(fixture.socket)
	require.NoError(t, err)
	require.True(t, os.SameFile(socketBefore, socketAfter))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, fixture.rpc(t).Initialize(ctx, nil, nil))
	var runtimesPage resource.RuntimePage
	require.NoError(t, fixture.rpc(t).ListRuntimes(ctx, resource.RuntimeQuery{}, &runtimesPage))
	require.Empty(t, runtimesPage.Items)
}

func TestSupervisorServeDiscoversSharedRuntimes(t *testing.T) {
	fixture := newServeFixture(t)
	for _, cli := range []struct{ name, version string }{
		{"codex", "codex-cli 99.0.0"}, {"claude", "99.0.0 (Claude Code)"},
	} {
		source := fmt.Sprintf("#!/bin/sh\nif [ \"$#\" = 1 ] && [ \"$1\" = --version ]; then\n  printf x >> '%s'\n  printf '%%s\\n' '%s'\nelse\n  printf x >> '%s'\n  exit 79\nfi\n",
			filepath.Join(fixture.root, cli.name+".probes"), cli.version, filepath.Join(fixture.root, cli.name+".business"))
		require.NoError(t, os.WriteFile(filepath.Join(fixture.home, cli.name), []byte(source), 0o700))
	}
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	first := fixture.awaitCore(t, endpoint, "ready", "")
	require.Equal(t, "configured", first.ExecutionState)
	identity := fixture.identity(t)
	rpc := fixture.rpc(t)
	var beforePage resource.RuntimePage
	require.NoError(t, rpc.ListRuntimes(t.Context(), resource.RuntimeQuery{}, &beforePage))
	before := beforePage.Items
	require.Len(t, before, 2)
	for _, item := range before {
		require.Contains(t, []string{"claude", "codex"}, item.Metadata.Name)
		require.Equal(t, resource.RuntimeSpec{
			Type: item.Metadata.Name, Config: runtime.Config{}, PermissionPreset: agent.PermissionPresetFullAccess,
		}, item.Spec)
		require.Equal(t, "stopped", item.Status.State)
	}
	fixture.cli(t, endpoint, "restart-core", "--request-id", "discovery-reuse")
	second := fixture.awaitCore(t, endpoint, "ready", first.Core.Generation)
	require.Equal(t, "configured", second.ExecutionState)
	require.Equal(t, identity, fixture.identity(t))
	var afterPage resource.RuntimePage
	require.NoError(t, rpc.ListRuntimes(t.Context(), resource.RuntimeQuery{}, &afterPage))
	require.Equal(t, before, afterPage.Items)
	for _, name := range []string{"claude", "codex"} {
		require.Equal(t, "x", readFixtureFile(t, filepath.Join(fixture.root, name+".probes")))
		require.NoFileExists(t, filepath.Join(fixture.root, name+".business"))
	}
	stopSupervisorFixture(t, process, endpoint)
	requireCoreReaped(t, second.Core)
}

func TestSupervisorServeExplicitMASSDoesNotFallBack(t *testing.T) {
	testSupervisorBootstrapMASSDoesNotFallBack(t, false)
}

func TestSupervisorServeMissingBootstrapMASSCredentialDoesNotFallBack(t *testing.T) {
	testSupervisorBootstrapMASSDoesNotFallBack(t, true)
}

func testSupervisorBootstrapMASSDoesNotFallBack(t *testing.T, missingCredential bool) {
	t.Helper()
	fixture := newServeFixture(t)
	var requests atomic.Int64
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer external.Close()
	massEndpoint, err := client.WebSocketEndpoint("ws" + strings.TrimPrefix(external.URL, "http"))
	require.NoError(t, err)
	raw := fmt.Sprintf("massd:\n  endpoint: %s\n", massEndpoint)
	if missingCredential {
		raw += "  tokenFile: missing-external.token\n"
	}
	config := filepath.Join(fixture.root, "core.yaml")
	require.NoError(t, os.WriteFile(config, []byte(raw), 0o600))
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0", "--core-config", config)
	first := fixture.awaitCore(t, endpoint, "backoff", "")
	require.Equal(t, "massd_unavailable", first.Core.Reason)
	require.NotNil(t, first.Core.RetryAt)
	require.NoDirExists(t, filepath.Join(fixture.home, ".massd"))
	stopSupervisorFixture(t, process, endpoint)
	require.FileExists(t, filepath.Join(fixture.state, "core-config.json"))
	require.NoError(t, os.Remove(config))

	var sharedIdentity string
	var sharedSocket os.FileInfo
	if !missingCredential {
		standaloneConfig := filepath.Join(fixture.root, "standalone.yaml")
		standaloneYAML := fmt.Sprintf("listen: 127.0.0.1:0\nexternalURL: http://127.0.0.1:23999\ndataDir: %s\n", filepath.Join(fixture.root, "standalone"))
		require.NoError(t, os.WriteFile(standaloneConfig, []byte(standaloneYAML), 0o600))
		standalone := fixture.launch(t, "core", "serve", "--config", standaloneConfig, "--shared-massd")
		stopSupervisorFixture(t, standalone, standalone.startup(t).Endpoint)
		sharedIdentity = fixture.identity(t)
		sharedSocket, err = os.Lstat(fixture.socket)
		require.NoError(t, err)
	}
	beforeRestart := requests.Load()
	if !missingCredential {
		require.Positive(t, beforeRestart, "first startup must attempt the explicit external endpoint")
	}

	restarted, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	second := fixture.awaitCore(t, endpoint, "backoff", "")
	require.Equal(t, first.DeploymentID, second.DeploymentID)
	require.Equal(t, "massd_unavailable", second.Core.Reason)
	require.NotNil(t, second.Core.RetryAt)
	if missingCredential {
		require.Zero(t, requests.Load(), "neither startup may dial without the required credential")
		require.NoDirExists(t, filepath.Join(fixture.home, ".massd"))
	} else {
		require.Greater(t, requests.Load(), beforeRestart, "restart must attempt the saved external endpoint even with shared MASS available")
		require.Equal(t, sharedIdentity, fixture.identity(t))
		socket, err := os.Lstat(fixture.socket)
		require.NoError(t, err)
		require.True(t, os.SameFile(sharedSocket, socket))
	}
	fixture.cli(t, endpoint, "stop")
	fixture.awaitCore(t, endpoint, "stopped", "")
	var saved corehttp.ConfigView
	require.NoError(t, json.Unmarshal(fixture.cli(t, endpoint, "core-config"), &saved))
	require.EqualValues(t, 1, saved.SavedRevision)
	require.Zero(t, saved.AppliedRevision)
	require.Zero(t, saved.LastEffectiveRevision)
	require.Contains(t, saved.ConfigYAML, massEndpoint)
	if missingCredential {
		require.Contains(t, saved.ConfigYAML, "tokenFile: missing-external.token")
	}
	require.Equal(t, &corehttp.ConfigFailure{Revision: 1, Reason: "massd_unavailable"}, saved.LastFailure)
	stopSupervisorFixture(t, restarted, endpoint)
}

func TestSupervisorServeConfiguredSharedRuntimes(t *testing.T) {
	fixture := newServeFixture(t)
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	first := fixture.awaitCore(t, endpoint, "ready", "")
	require.Equal(t, "not_configured", first.ExecutionState)
	mass := fixture.rpc(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, mass.Initialize(ctx, nil, nil))
	for _, name := range []string{"claude", "codex"} {
		require.NoError(t, mass.CreateRuntime(ctx, resource.Runtime{
			Metadata: resource.Metadata{Name: name},
			Spec:     resource.RuntimeSpec{Type: name, Config: runtime.Config{}},
		}, nil))
	}
	observation := fixture.awaitCore(t, endpoint, "ready", "")
	require.Equal(t, "configured", observation.ExecutionState)
	require.Equal(t, first.Core, observation.Core)
	var priorPage resource.RuntimePage
	require.NoError(t, mass.ListRuntimes(ctx, resource.RuntimeQuery{}, &priorPage))
	prior := priorPage.Items
	require.Len(t, prior, 2)
	stopSupervisorFixture(t, process, endpoint)
	requireCoreReaped(t, first.Core)

	var changed resource.Runtime
	connect := runtime.Config{"connect": map[string]any{"url": "unix://" + filepath.Join(fixture.root, "codex-peer.sock")}}
	require.NoError(t, mass.UpdateRuntime(t.Context(), "codex", resource.RuntimeSpec{Type: "codex", Config: connect}, &changed))
	replacement, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	resumed := fixture.awaitCore(t, endpoint, "ready", first.Core.Generation)
	require.Equal(t, "configured", resumed.ExecutionState)
	var afterPage resource.RuntimePage
	require.NoError(t, mass.ListRuntimes(t.Context(), resource.RuntimeQuery{}, &afterPage))
	after := afterPage.Items
	require.Len(t, after, 2)
	require.Contains(t, after, changed)
	for _, original := range prior {
		if original.Metadata.Name == "claude" {
			require.Contains(t, after, original)
		}
	}
	stopSupervisorFixture(t, replacement, endpoint)
	requireCoreReaped(t, resumed.Core)
}

func TestSupervisorServeApplyMissingExternalMASSCredentialDoesNotFallBack(t *testing.T) {
	fixture := newServeFixture(t)
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	first := fixture.awaitCore(t, endpoint, "ready", "")
	originalMASS := fixture.identity(t)
	var prior, staged corehttp.ConfigView
	require.NoError(t, json.Unmarshal(fixture.cli(t, endpoint, "core-config"), &prior))
	require.EqualValues(t, 1, prior.AppliedRevision)

	var requests atomic.Int64
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer external.Close()
	tokenFile := filepath.Join(fixture.root, "external.token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("synthetic-external-token\n"), 0o600))
	configFile := filepath.Join(fixture.root, "external.yaml")
	massEndpoint, err := client.WebSocketEndpoint("ws" + strings.TrimPrefix(external.URL, "http"))
	require.NoError(t, err)
	config := fmt.Sprintf("massd:\n  endpoint: %s\n  tokenFile: %s\n", massEndpoint, tokenFile)
	require.NoError(t, os.WriteFile(configFile, []byte(config), 0o600))
	require.NoError(t, json.Unmarshal(fixture.cli(t, endpoint, "save-core-config", "--file", configFile,
		"--expected-revision", strconv.FormatUint(prior.SavedRevision, 10)), &staged))
	require.Equal(t, prior.SavedRevision+1, staged.SavedRevision)
	require.Equal(t, prior.AppliedRevision, staged.AppliedRevision)
	require.NoError(t, os.Remove(tokenFile))
	require.NoError(t, fixture.stop())
	require.NoFileExists(t, fixture.socket)

	fixture.cli(t, endpoint, "apply-core-config", "--expected-revision", strconv.FormatUint(staged.SavedRevision, 10),
		"--request-id", "missing-external-credential")
	failure := fixture.awaitCore(t, endpoint, "backoff", "")
	require.Equal(t, "massd_unavailable", failure.Core.Reason)
	require.NotNil(t, failure.Core.RetryAt)
	requireCoreReaped(t, first.Core)
	credential := strings.TrimSpace(readFixtureFile(t, fixture.management))
	require.Eventually(t, func() bool {
		code, data := fixture.request(t, endpoint, supervisor.APIPrefix+"/status", credential)
		var next supervisor.Status
		return code == http.StatusOK && json.Unmarshal(data, &next) == nil &&
			next.Core.State == "backoff" && next.Core.Reason == "massd_unavailable" &&
			next.Core.RetryAt != nil && next.Core.RetryAt.After(*failure.Core.RetryAt)
	}, 5*time.Second, 30*time.Millisecond, "retry must keep the failed external revision")
	require.NoFileExists(t, fixture.socket)
	require.Equal(t, originalMASS, fixture.identity(t))
	require.Zero(t, requests.Load(), "Core must not dial without the required credential")

	fixture.cli(t, endpoint, "stop")
	fixture.awaitCore(t, endpoint, "stopped", "")
	var stopped corehttp.ConfigView
	require.NoError(t, json.Unmarshal(fixture.cli(t, endpoint, "core-config"), &stopped))
	require.Equal(t, staged.SavedRevision, stopped.SavedRevision)
	require.Equal(t, prior.AppliedRevision, stopped.LastEffectiveRevision)
	require.Zero(t, stopped.AppliedRevision)
	require.Equal(t, &corehttp.ConfigFailure{Revision: staged.SavedRevision, Reason: "massd_unavailable"}, stopped.LastFailure)
	stopSupervisorFixture(t, process, endpoint)
}

func TestStandaloneCoreDoesNotFollowSupervisor(t *testing.T) {
	fixture := newServeFixture(t)
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	fixture.awaitCore(t, endpoint, "ready", "")
	config := filepath.Join(fixture.root, "standalone.yaml")
	yaml := fmt.Sprintf("listen: 127.0.0.1:0\nexternalURL: http://127.0.0.1:23999\ndataDir: %s\n", filepath.Join(fixture.root, "standalone"))
	require.NoError(t, os.WriteFile(config, []byte(yaml), 0o600))
	standalone := fixture.launch(t, "core", "serve", "--config", config, "--shared-massd")
	address := standalone.startup(t).Endpoint
	stopSupervisorFixture(t, process, endpoint)
	code, _ := fixture.request(t, address, "/readyz", "")
	require.Equal(t, http.StatusOK, code)
	stopSupervisorFixture(t, standalone, address)
}

func TestDataIsolationRejectsLegacyRootsAndAliases(t *testing.T) {
	fixture := newServeFixture(t)
	legacy := filepath.Join(fixture.home, ".mass", "superagent")
	require.NoError(t, os.MkdirAll(legacy, 0o700))
	sentinel := filepath.Join(legacy, "core.sqlite")
	require.NoError(t, os.WriteFile(sentinel, []byte("old-data"), 0o600))
	alias := filepath.Join(fixture.root, "legacy-alias")
	require.NoError(t, os.Symlink(legacy, alias))
	for _, path := range []string{legacy, filepath.Join(legacy, "new"), alias} {
		denied := fixture.launch(t, "serve", "--listen", "127.0.0.1:0", "--state-dir", path)
		require.Error(t, denied.wait(t))
		require.Empty(t, readFixtureFile(t, denied.stdout))
	}
	require.NoDirExists(t, filepath.Join(fixture.home, ".massd"))
	process, endpoint := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	fixture.awaitCore(t, endpoint, "ready", "")
	stopSupervisorFixture(t, process, endpoint)
	require.Equal(t, "old-data", readFixtureFile(t, sentinel))
	entries, err := os.ReadDir(legacy)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "core.sqlite", entries[0].Name())
}
