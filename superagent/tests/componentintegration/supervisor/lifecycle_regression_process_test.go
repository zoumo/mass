//go:build darwin || linux

package supervisor_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/supervisor"
)

func TestSupervisorDWSPreflightParentLoss(t *testing.T) {
	fixture := newSupervisorFixture(t)
	flags := prepareSupervisorTriggerFixtures(t, fixture)
	require.NoError(t, os.WriteFile(filepath.Join(fixture.dir, "hold-dws-version"), nil, 0o600))
	process, endpoint := fixture.start(t, "127.0.0.1:0", 12*time.Second, flags[0], flags[1])
	parent := process.cmd.Process.Pid
	parentIdentity := observeLifecycleProcess(t, parent, os.Getpid(), parent, " serve ")
	core := fixture.await(t, endpoint, "ready", "").Core
	observeOrphanCandidate(t, process, core.PID, parent, core.PID, " __managed-core ")
	relay := observeSupervisorRelay(t, process)

	receipt := filepath.Join(fixture.dir, "dws-version.json")
	startup, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(startup, receipt), "did not reach the real DWS version preflight")
	var observed struct {
		PID, Parent int
		Args        []string
	}
	require.NoError(t, json.Unmarshal([]byte(readFixtureFile(t, receipt)), &observed))
	require.Equal(t, []string{"--version"}, observed.Args)
	trigger := awaitSupervisorTrigger(t, fixture, endpoint, "alpha", "starting", "")
	require.Equal(t, trigger.PID, observed.Parent)
	observeOrphanCandidate(t, process, trigger.PID, parent, trigger.PID, " __supervised-trigger ")
	helper := observeOrphanCandidate(t, process, observed.PID, trigger.PID, trigger.PID, " --version")
	deployment := filepath.Join(fixture.dir, "deployment")
	lock := filepath.Join(deployment, "triggers", "alpha", ".trigger.lock")
	consumer := filepath.Join(fixture.dir, "dws-consume-entered")
	require.FileExists(t, lock)
	require.False(t, managedLockAvailable(lock))
	require.NoFileExists(t, consumer)
	require.Equal(t, helper, readLifecycleProcess(helper.pid), "DWS version probe was no longer live at fault injection")
	parentIdentity.signal(t, syscall.SIGKILL)
	require.Error(t, process.wait(t))
	require.True(t, managedSupervisorKilled(process))
	awaitManagedExit(t, core.PID, trigger.PID, helper.pid, relay.pid)
	requireLifecycleGroupsGone(t, parent, core.PID, trigger.PID, relay.pid)
	require.True(t, managedLockAvailable(lock))
	require.NoFileExists(t, consumer, "DWS must not start consuming after parent loss during preflight")
	requireDeploymentReleased(t, deployment, endpoint)
}

func TestSupervisorBlockedStderrDoesNotDelayShutdown(t *testing.T) {
	fixture := newServeFixture(t)
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	process := fixture.launchWithStderr(t, writer, "serve", "--listen", "127.0.0.1:0")
	parent := process.cmd.Process.Pid
	parentIdentity := observeLifecycleProcess(t, parent, os.Getpid(), parent, " serve ")
	endpoint := awaitManagementEndpoint(t, process)
	relay := observeSupervisorRelay(t, process)
	first := fixture.awaitCore(t, endpoint, "ready", "").Core
	coreIdentity := observeOrphanCandidate(t, process, first.PID, parent, first.PID, " __managed-core ")

	const clearMarker = "regression-stderr-relay-before-fill"
	requestCoreLog(t, t.Context(), fixture, endpoint, clearMarker)
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(2*time.Second)))
	buffered := bufio.NewReader(reader)
	for {
		line, err := buffered.ReadString('\n')
		require.NoError(t, err, "Core's real access log never reached the external stderr pipe")
		require.NotContains(t, line, "DATA RACE")
		if strings.Contains(line, clearMarker) {
			break
		}
	}
	const fillMarker = "regression-stderr-relay-fill"
	padding := fillMarker + strings.Repeat("x", 200)
	flood, cancelFlood := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelFlood()
	fixture.fillStderrPipe(flood, t, endpoint, writer, padding)
	for range 256 {
		requestCoreLog(t, flood, fixture, endpoint, padding)
	}
	require.False(t, stderrPipeWritable(t, writer), "the unread stderr pipe became writable during the flood")
	require.NoError(t, writer.Close())
	cancelFlood()
	require.Equal(t, relay, readLifecycleProcess(relay.pid), "the relay must remain live with a full pipe")
	coreIdentity.signal(t, syscall.SIGTERM)
	second := fixture.awaitCore(t, endpoint, "ready", first.Generation).Core
	observeOrphanCandidate(t, process, second.PID, parent, second.PID, " __managed-core ")
	requireCoreReaped(t, first)
	diagnostic := readLogDiagnostics(t, fixture.state, fillMarker).Components["core"]
	require.Equal(t, first.Generation, diagnostic.Generation)
	require.Positive(t, diagnostic.PipeDroppedBytes)
	require.False(t, diagnostic.PipeWriteFailed, "backpressure is not a broken pipe")
	const blockedMarker = "regression-stderr-relay-while-full"
	requestCoreLog(t, t.Context(), fixture, endpoint, blockedMarker)
	parentIdentity.signal(t, syscall.SIGTERM)
	select {
	case <-process.done:
		require.NoError(t, process.err)
	case <-time.After(5 * time.Second):
		t.Fatal("Supervisor waited for the blocked stderr reader")
	}
	requireCoreReaped(t, second)
	awaitManagedExit(t, relay.pid)
	requireLifecycleGroupsGone(t, parent, first.PID, second.PID, relay.pid)
	requireDeploymentReleased(t, fixture.state, endpoint)
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(time.Second)))
	output, err := io.ReadAll(buffered)
	require.NoError(t, err, "a live writer retained the external stderr pipe")
	require.Contains(t, string(output), fillMarker, "the unread pipe must contain real Core logs")
	require.NotContains(t, string(output), blockedMarker, "the external pipe did not remain blocked")
	require.NotContains(t, string(output), "DATA RACE")
	require.Equal(t, "drain_cutoff", readLogDiagnostics(t, fixture.state, blockedMarker).Relay.Outcome)
	require.NoError(t, fixture.rpc(t).Initialize(t.Context(), nil, nil))
	t.Log("relayed a real Core access log, saturated stderr with Core traffic, recovered Core, then reached EOF after graceful Wait")
}

func TestServeFixtureFindsUnreadyCoreAfterSupervisorWait(t *testing.T) {
	fixture := newServeFixture(t)
	instrumented := os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.True(t, filepath.IsAbs(instrumented), "provide the instrumented Core binary")
	binary := filepath.Join(fixture.root, "superagent-clock")
	require.NoError(t, testpeer.InstallBinary(instrumented, binary))
	gate := filepath.Join(fixture.root, "core-gate")
	require.NoError(t, os.Mkdir(gate, 0o700))
	release := filepath.Join(gate, "release")
	const stage = "core_before_parent_check"
	command := fixture.command(t, "serve", "--listen", "127.0.0.1:0")
	command.Path, command.Args[0] = binary, binary
	command.Env = append(command.Env, "SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	process := fixture.launchCommand(t, command, nil)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(release, nil, 0o600)) })
	endpoint := awaitManagementEndpoint(t, process)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	require.True(t, awaitFixtureFile(ctx, filepath.Join(gate, stage)), "Core did not pause before parent admission")
	starting := fixture.awaitStartingCorePID(ctx, t, endpoint)
	require.Empty(t, process.dependents, "the cleanup observer must first see this generation after Supervisor Wait")

	killManagedSupervisor(t, process)
	require.True(t, process.captureFixtureDependents(t))
	discovered := false
	for _, owned := range process.dependents {
		if owned.pid == starting.PID && owned.group == starting.PID &&
			strings.Contains(owned.entry, " --supervisor-generation "+starting.Generation+" ") {
			discovered = true
		}
	}
	require.True(t, discovered, "did not discover the unready Core after Supervisor Wait")
	t.Logf("found unready generation %s pid=%d after Supervisor Wait", starting.Generation, starting.PID)
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	require.True(t, process.cleanupObservedDependents(t))
	requireCoreReaped(t, starting)
	requireLifecycleGroupsGone(t, process.cmd.Process.Pid, starting.PID)
	require.True(t, managedLockAvailable(filepath.Join(fixture.state, ".supervisor.lock")))
	address, err := new(net.ListenConfig).Listen(t.Context(), "tcp", strings.TrimPrefix(endpoint, "http://"))
	require.NoError(t, err, "management listener was not released")
	require.NoError(t, address.Close())
}

func (fixture *serveFixture) awaitStartingCorePID(ctx context.Context, t *testing.T, endpoint string) supervisor.CoreStatus {
	t.Helper()
	token := strings.TrimSpace(readFixtureFile(t, fixture.management))
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var generation string
	for ctx.Err() == nil {
		code, body := fixture.requestWithContext(ctx, t, endpoint, supervisor.APIPrefix+"/status", token)
		require.Equal(t, http.StatusOK, code)
		var status supervisor.Status
		require.NoError(t, json.Unmarshal(body, &status))
		if status.Core.State == "starting" && status.Core.Generation != "" {
			if generation == "" {
				generation = status.Core.Generation
			}
			require.Equal(t, generation, status.Core.Generation, "the paused Core generation changed")
			if status.Core.PID > 1 {
				return status.Core
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	t.Fatalf("paused Core generation %q did not publish its PID: %v", generation, ctx.Err())
	return supervisor.CoreStatus{}
}

func (fixture *serveFixture) fillStderrPipe(ctx context.Context, t *testing.T, endpoint string, writer *os.File, marker string) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	requests := 0
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("real Core logs did not saturate stderr after %d successful requests: %v", requests, ctx.Err())
		default:
		}
		if requests != 0 && !stderrPipeWritable(t, writer) {
			t.Logf("unread stderr pipe saturated after %d real Core requests", requests)
			return
		}
		if requests < 512 {
			for range 16 {
				requestCoreLog(t, ctx, fixture, endpoint, marker)
				requests++
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func stderrPipeWritable(t *testing.T, writer *os.File) bool {
	t.Helper()
	raw, err := writer.SyscallConn()
	require.NoError(t, err)
	var pollErr error
	poll := []unix.PollFd{{Events: unix.POLLOUT}}
	require.NoError(t, raw.Control(func(fd uintptr) {
		poll[0].Fd = int32(fd)
		_, pollErr = unix.Poll(poll, 0)
	}))
	require.NoError(t, pollErr)
	require.Zero(t, poll[0].Revents&^unix.POLLOUT, "stderr pipe is not open")
	return poll[0].Revents&unix.POLLOUT != 0
}

func TestSupervisorReportsBrokenStderrIndependently(t *testing.T) {
	fixture := newServeFixture(t)
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	process := fixture.launchWithStderr(t, writer, "serve", "--listen", "127.0.0.1:0")
	parent := process.cmd.Process.Pid
	parentIdentity := observeLifecycleProcess(t, parent, os.Getpid(), parent, " serve ")
	endpoint := awaitManagementEndpoint(t, process)
	core := fixture.awaitCore(t, endpoint, "ready", "").Core
	relay := observeSupervisorRelay(t, process)
	require.NoError(t, writer.Close())
	require.NoError(t, reader.Close())
	const marker = "regression-stderr-relay-broken-sink"
	requestCoreLog(t, t.Context(), fixture, endpoint, marker)
	require.Eventually(t, func() bool {
		return readLogDiagnostics(t, fixture.state, marker).Relay.Outcome == "sink_write_failed"
	}, 3*time.Second, 25*time.Millisecond)
	awaitManagedExit(t, relay.pid)

	requestCoreLog(t, t.Context(), fixture, endpoint, marker)
	parentIdentity.signal(t, syscall.SIGTERM)
	select {
	case <-process.done:
		require.NoError(t, process.err)
	case <-time.After(5 * time.Second):
		t.Fatal("Supervisor did not exit after the stderr sink failed")
	}
	requireCoreReaped(t, core)
	requireLifecycleGroupsGone(t, parent, core.PID, relay.pid)
	requireDeploymentReleased(t, fixture.state, endpoint)
	logs := readLogDiagnostics(t, fixture.state, marker)
	require.Equal(t, "sink_write_failed", logs.Relay.Outcome)
	diagnostic := logs.Components["core"]
	require.Equal(t, core.Generation, diagnostic.Generation)
	require.Positive(t, diagnostic.PipeDroppedBytes)
	require.True(t, diagnostic.LogError)
	require.True(t, diagnostic.PipeWriteFailed)
	require.NoError(t, fixture.rpc(t).Initialize(t.Context(), nil, nil))
}

func requestCoreLog(t *testing.T, ctx context.Context, fixture *serveFixture, endpoint, marker string) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/apis/core/v1/issues", http.NoBody)
	require.NoError(t, err)
	request.Header.Set("User-Agent", marker)
	response, err := fixture.http.Do(request)
	require.NoError(t, err, "Core access-log request did not reach a response")
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
}

type savedLogDiagnostics struct {
	Components map[string]struct {
		Generation       string
		PipeDroppedBytes uint64
		LogError         bool
		PipeWriteFailed  bool
	}
	Relay struct{ Outcome string }
}

func readLogDiagnostics(t *testing.T, state, redactedMarker string) savedLogDiagnostics {
	t.Helper()
	data := readFixtureFile(t, filepath.Join(state, "deployment.json"))
	require.NotContains(t, data, redactedMarker)
	var saved struct{ LogDiagnostics savedLogDiagnostics }
	require.NoError(t, json.Unmarshal([]byte(data), &saved))
	return saved.LogDiagnostics
}

func TestSupervisorRestartLeavesLegacyDataUntouched(t *testing.T) {
	fixture := newServeFixture(t)
	legacy := filepath.Join(fixture.home, ".mass", "superagent")
	oldIssue, title, runtimeName := seedLegacyDeployment(t, legacy)
	alias := filepath.Join(fixture.root, "legacy-alias")
	require.NoError(t, os.Symlink(legacy, alias))
	before, beforeAlias := retirementSnapshot(t, legacy), retirementSnapshot(t, alias)
	unchanged := func(phase string) {
		t.Helper()
		require.Equal(t, before, retirementSnapshot(t, legacy), "%s: legacy tree changed", phase)
		require.Equal(t, beforeAlias, retirementSnapshot(t, alias), "%s: legacy alias changed", phase)
		t.Logf("%s: %d legacy paths and the alias retain content, metadata and identity", phase, len(before))
	}
	require.NotEmpty(t, before)
	require.NoDirExists(t, fixture.state)
	assertNoImport := func(endpoint string) {
		t.Helper()
		code, body := fixture.request(t, endpoint, "/apis/core/v1/issues", "")
		require.Equal(t, http.StatusOK, code)
		require.NotContains(t, string(body), title)
		code, _ = fixture.request(t, endpoint, "/apis/core/v1/issues/"+oldIssue, "")
		require.Equal(t, http.StatusNotFound, code, "the old Issue ID must not resolve in the new deployment")
		require.NoDirExists(t, filepath.Join(fixture.state, "core", "massd"))
		require.NoDirExists(t, filepath.Join(fixture.state, "triggers"))
		require.NoFileExists(t, filepath.Join(fixture.state, "core", "credentials", "legacy-only.token"))
		require.NoFileExists(t, filepath.Join(fixture.state, "core", "mcp-files", "legacy-only.env"))
	}

	first, origin := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	firstParent := first.cmd.Process.Pid
	firstIdentity := observeLifecycleProcess(t, firstParent, os.Getpid(), firstParent, " serve ")
	initial := fixture.awaitCore(t, origin, "ready", "")
	require.Equal(t, "not_configured", initial.ExecutionState)
	require.True(t, initial.DesiredRunning)
	firstRelay := observeSupervisorRelay(t, first)
	observeOrphanCandidate(t, first, initial.Core.PID, firstParent, initial.Core.PID, " __managed-core ")
	assertNoImport(origin)
	massIdentity := fixture.identity(t)
	socketBefore, err := os.Lstat(fixture.socket)
	require.NoError(t, err)
	require.NotZero(t, socketBefore.Mode()&os.ModeSocket)
	assertSharedMASS := func() {
		t.Helper()
		require.Equal(t, massIdentity, fixture.identity(t))
		socket, err := os.Lstat(fixture.socket)
		require.NoError(t, err)
		require.True(t, os.SameFile(socketBefore, socket))
		rpc := fixture.rpc(t)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		require.NoError(t, rpc.Initialize(ctx, nil, nil))
		var runtimes []resource.Runtime
		require.NoError(t, rpc.ListRuntimes(ctx, resource.RuntimeQuery{}, &runtimes))
		for _, observed := range runtimes {
			require.NotEqual(t, runtimeName, observed.Metadata.Name, "legacy runtime merged into shared MASS")
		}
	}
	assertSharedMASS()
	unchanged("first ready")

	firstIdentity.signal(t, syscall.SIGKILL)
	require.Error(t, first.wait(t))
	require.True(t, managedSupervisorKilled(first))
	unchanged("SIGKILL and Wait")
	awaitManagedExit(t, initial.Core.PID, firstRelay.pid)
	requireLifecycleGroupsGone(t, firstParent, initial.Core.PID, firstRelay.pid)
	requireDeploymentReleased(t, fixture.state, origin)
	assertSharedMASS()
	unchanged("first generation reaped")

	second, origin := fixture.startSupervisor(t, "--listen", "127.0.0.1:0")
	secondParent := second.cmd.Process.Pid
	secondIdentity := observeLifecycleProcess(t, secondParent, os.Getpid(), secondParent, " serve ")
	restarted := fixture.awaitCore(t, origin, "ready", initial.Core.Generation)
	require.Equal(t, initial.DeploymentID, restarted.DeploymentID)
	require.Equal(t, initial.ExecutionState, restarted.ExecutionState)
	secondRelay := observeSupervisorRelay(t, second)
	assertNoImport(origin)
	assertSharedMASS()
	unchanged("restart ready")

	secondIdentity.signal(t, syscall.SIGTERM)
	require.NoError(t, second.wait(t))
	awaitManagedExit(t, secondRelay.pid)
	requireCoreReaped(t, restarted.Core)
	requireLifecycleGroupsGone(t, secondParent, secondRelay.pid)
	requireDeploymentReleased(t, fixture.state, origin)
	assertSharedMASS()
	unchanged("graceful Wait")
	t.Log("both Core generations rejected the old Issue; the same shared MASS socket and instance stayed live without the old runtime")
}

func seedLegacyDeployment(t *testing.T, root string) (string, string, string) {
	t.Helper()
	data := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(data, 0o700))
	source := filepath.Join(t.TempDir(), "db")
	store, err := storage.Open(t.Context(), storage.Config{
		DataDir: source, RouterWorkspace: filepath.Join(source, "router-workspace"),
		CredentialsDir: "credentials", EmbeddedMassdDir: "massd", MCPCredentialsDir: "mcp-files",
	}, storage.OpenOptions{})
	require.NoError(t, err)
	const title, runtimeName = "legacy-only issue never imported", "legacy-only-runtime"
	const stamp = "2026-12-01T00:00:00.000000000Z"
	var issueID string
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.DB().QueryRowContext(t.Context(), `INSERT INTO work_items
 (type,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES ('issue',?,'','active',1,?,?,?) RETURNING id`, title, "legacy-only-issue", stamp, stamp).Scan(&issueID))
	for _, name := range []string{"core.sqlite", "core.sqlite-wal", "core.sqlite-shm"} {
		content, err := os.ReadFile(filepath.Join(source, name))
		require.NoError(t, err)
		require.NotEmpty(t, content)
		require.NoError(t, os.WriteFile(filepath.Join(data, name), content, 0o600))
	}
	massDir := filepath.Join(data, "massd")
	require.NoError(t, os.MkdirAll(massDir, 0o700))
	oldMASS, err := backend.Open(massDir, metastore.Config{}, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, oldMASS.Close()) }()
	_, err = oldMASS.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: runtimeName}, Spec: resource.RuntimeSpec{Type: "codex"}})
	require.NoError(t, err)
	for name, content := range map[string]string{
		"stack.yaml":                         "core: {dataDir: ./data}\ntriggers: {github: {stateFile: ./trigger-state/github.sqlite}}\nwatchdog: {interval: 1m}\n",
		"data/credentials/legacy-only.token": "synthetic-legacy-only-credential",
		"data/mcp-files/legacy-only.env":     "LEGACY_ONLY=synthetic\n",
		"trigger-state/github.sqlite":        "synthetic legacy Trigger cursor",
		"shared-run/owner.lock":              "synthetic legacy owner",
		"shared-run/instance.json":           `{"instance":"legacy-only"}`,
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	return issueID, title, runtimeName
}

type lifecycleProcess struct {
	pid, parent, group int
	birth, entry       string
}

func readLifecycleProcess(pid int) lifecycleProcess {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "ppid=,pgid=,lstart=,command=").Output()
	if err != nil {
		return lifecycleProcess{}
	}
	return parseLifecycleProcess(pid, string(data))
}

func parseLifecycleProcess(pid int, line string) lifecycleProcess {
	fields := strings.Fields(line)
	if len(fields) < 8 {
		return lifecycleProcess{}
	}
	parent, parentErr := strconv.Atoi(fields[0])
	group, groupErr := strconv.Atoi(fields[1])
	if parentErr != nil || groupErr != nil {
		return lifecycleProcess{}
	}
	return lifecycleProcess{pid: pid, parent: parent, group: group, birth: strings.Join(fields[2:7], " "), entry: strings.Join(fields[7:], " ")}
}

func observeLifecycleProcess(t *testing.T, pid, parent, group int, entry string) lifecycleProcess {
	t.Helper()
	require.Greater(t, pid, 1)
	observed := readLifecycleProcess(pid)
	require.Equal(t, parent, observed.parent)
	require.Equal(t, group, observed.group)
	require.Contains(t, observed.entry, entry)
	t.Logf("observed pid=%d ppid=%d pgid=%d birth=%s entry=%s", pid, parent, group, observed.birth, observed.entry)
	return observed
}

func (process lifecycleProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	require.Equal(t, process, readLifecycleProcess(process.pid), "refusing to signal a changed process identity")
	require.NoError(t, syscall.Kill(process.pid, sig))
}

func observeOrphanCandidate(t *testing.T, supervisor *fixtureProcess, pid, parent, group int, entry string) lifecycleProcess {
	t.Helper()
	observed := observeLifecycleProcess(t, pid, parent, group, entry)
	supervisor.rememberDependent(observed)
	return observed
}

func (process *fixtureProcess) rememberDependent(observed lifecycleProcess) {
	for _, known := range process.dependents {
		if known.pid == observed.pid && known.group == observed.group && known.birth == observed.birth && known.entry == observed.entry {
			return
		}
	}
	process.dependents = append(process.dependents, observed)
}

func (process *fixtureProcess) captureFixtureDependents(t *testing.T) bool {
	t.Helper()
	if process.ownedProgram == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/bin/ps", "-ax", "-ww", "-o", "pid=,ppid=,pgid=,lstart=,command=").Output()
	if err != nil {
		t.Errorf("cannot confirm fixture process ownership: %v", err)
		return false
	}
	program := strings.Join(strings.Fields(process.ownedProgram), " ") + " "
	parent := strconv.Itoa(process.cmd.Process.Pid)
	confirmed := true
	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pidText := strings.Fields(line)[0]
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid <= 1 {
			continue
		}
		observed := parseLifecycleProcess(pid, strings.TrimPrefix(line, pidText))
		args, owned := strings.CutPrefix(observed.entry, program)
		if !owned {
			continue
		}
		entry, rest, _ := strings.Cut(args, " ")
		switch entry {
		case "__supervisor-log-relay":
			if rest != parent {
				continue
			}
		case "__managed-core", "__supervised-trigger", "__managed-watchdog":
			if !strings.HasSuffix(args, " --parent-pid "+parent) {
				continue
			}
		default:
			continue
		}
		if observed.group != observed.pid {
			t.Errorf("fixture descendant pid=%d lacks its own process group", observed.pid)
			confirmed = false
			continue
		}
		process.rememberDependent(observed)
	}
	return confirmed
}

func (process *fixtureProcess) cleanupObservedDependents(t *testing.T) bool {
	t.Helper()
	select {
	case <-process.done:
	default:
		t.Error("refusing dependent fallback before Supervisor Wait")
		return false
	}
	captured := process.captureFixtureDependents(t)
	released := func() bool {
		if process.ownedProgram != "" && !errors.Is(syscall.Kill(-process.cmd.Process.Pid, 0), syscall.ESRCH) {
			return false
		}
		for _, observed := range process.dependents {
			if !errors.Is(syscall.Kill(observed.pid, 0), syscall.ESRCH) ||
				!errors.Is(syscall.Kill(-observed.group, 0), syscall.ESRCH) {
				return false
			}
		}
		return true
	}
	if waitForFixtureCleanup(released, 3*time.Second) {
		return captured
	}
	for _, observed := range process.dependents {
		if errors.Is(syscall.Kill(observed.pid, 0), syscall.ESRCH) {
			continue
		}
		current := readLifecycleProcess(observed.pid)
		if current.parent == 1 {
			current.parent = observed.parent
		}
		if current != observed {
			t.Errorf("refusing fallback signal for changed fixture identity pid=%d", observed.pid)
			continue
		}
		target := observed.pid
		if observed.group == observed.pid {
			target = -observed.group
		}
		if err := syscall.Kill(target, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("fixture fallback pid=%d: %v", observed.pid, err)
		}
		t.Errorf("fixture pid=%d required fallback rather than natural parent-loss cleanup", observed.pid)
	}
	if waitForFixtureCleanup(released, 3*time.Second) {
		return captured
	}
	t.Error("observed fixture PIDs or process groups survived Supervisor Wait and fallback")
	return false
}

func waitForFixtureCleanup(released func() bool, budget time.Duration) bool {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if released() {
			return true
		}
		select {
		case <-timer.C:
			return released()
		case <-ticker.C:
		}
	}
}

func observeSupervisorRelay(t *testing.T, process *fixtureProcess) lifecycleProcess {
	t.Helper()
	parent := process.cmd.Process.Pid
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/bin/ps", "-ax", "-o", "pid=,ppid=").Output()
	require.NoError(t, err)
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != strconv.Itoa(parent) {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		require.NoError(t, err)
		if strings.HasSuffix(readLifecycleProcess(pid).entry, " __supervisor-log-relay "+strconv.Itoa(parent)) {
			return observeOrphanCandidate(t, process, pid, parent, pid, " __supervisor-log-relay ")
		}
	}
	t.Fatal("Supervisor has no dedicated log relay")
	return lifecycleProcess{}
}

func requireLifecycleGroupsGone(t *testing.T, groups ...int) {
	t.Helper()
	for _, group := range groups {
		require.Greater(t, group, 1)
		require.ErrorIs(t, syscall.Kill(-group, 0), syscall.ESRCH, "fixture process group %d remains", group)
	}
}

func requireDeploymentReleased(t *testing.T, state, endpoint string) {
	t.Helper()
	for _, name := range []string{".supervisor.lock", "core/.core.lock"} {
		require.True(t, managedLockAvailable(filepath.Join(state, name)), "deployment lock %s was not released", name)
	}
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", strings.TrimPrefix(endpoint, "http://"))
	require.NoError(t, err, "management listener was not released")
	require.NoError(t, listener.Close())
	t.Logf("deployment locks and management address released: %s", endpoint)
}
