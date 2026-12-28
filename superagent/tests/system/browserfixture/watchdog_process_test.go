package browserfixture

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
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

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/supervisor"
	"github.com/zoumo/mass/superagent/watchdog"
)

const (
	watchdogHostArg = "__watchdog_browser_host"
	watchdogGate    = "core_before_parent_check"
)

var errWatchdogHostEarlyExit = errors.New("injected host exit before readiness")

type watchdogLease struct {
	root, address string
	mass          *childproc.Handle
	host          *exec.Cmd
	input         io.WriteCloser
	done          chan struct{}
	waitErr       error
	supervisorPID int
	processes     map[int]testenv.ObservedProcess
	unconfirmed   map[[2]int]struct{}
	probe         *httptest.Server
	probeStarted  chan struct{}
}

func TestWatchdogBrowserFixture(t *testing.T) {
	if os.Getenv("SUPERAGENT_WATCHDOG_BROWSER_TEST") != "1" {
		t.Skip("explicit Watchdog browser fixture only")
	}
	stop := fixtureStop(t)
	lease, auth, started := startWatchdogLease(t, "browser")
	lease.await(t, auth, "ready", started)
	var result watchdog.Result
	lease.cli(t, &result, "check-watchdog", "--timeout", "30s")
	require.Equal(t, "no_candidate", result.Reason)
	require.False(t, result.ReleaseUnconfirmed)
	var status supervisor.WatchdogStatus
	lease.cli(t, &status, "watchdog-status")
	require.Equal(t, "ready", status.State)
	t.Log("README Watchdog CLI: check-watchdog=no_candidate, watchdog-status=ready")
	frame, err := json.Marshal(map[string]string{"endpoint": "http://" + lease.address, "token": auth})
	require.NoError(t, err)
	fmt.Printf("WATCHDOG_BROWSER_READY %s\n", frame)
	<-stop
}

func TestWatchdogBrowserFixtureCleanup(t *testing.T) {
	if testpeer.SharedBinary("superagent-web") == "" {
		t.Skip("requires revision-matched offline Watchdog fixtures")
	}
	for _, mode := range []string{"unready", "early-exit", "sigkill"} {
		t.Run(mode, func(t *testing.T) {
			lease, auth, started := startWatchdogLease(t, mode)
			state := "starting"
			if mode == "sigkill" {
				state = "ready"
			}
			core := lease.await(t, auth, state, started)
			if mode == "unready" {
				require.NoError(t, os.WriteFile(filepath.Join(lease.root, "gate", "release"), nil, 0o600))
				ctx, cancel := context.WithDeadline(t.Context(), started.Add(15*time.Second))
				defer cancel()
				select {
				case <-lease.probeStarted:
				case <-ctx.Done():
					t.Fatal("Core did not reach the held MASS initialize request after gate release")
				}
				probing := lease.await(t, auth, state, started)
				require.Equal(t, core.Generation, probing.Generation)
				require.Equal(t, core.PID, probing.PID)
				requireWatchdogLockHeld(t, filepath.Join(lease.root, "run", "core", ".core.lock"))
				t.Log("same unready Core entered cancellable MASS initialize before host shutdown")
			}
			if mode == "sigkill" {
				require.NoError(t, lease.host.Process.Kill())
			}
		})
	}
}

func TestWatchdogFixtureFallbackIdentity(t *testing.T) {
	observed := testenv.ObservedProcess{PID: 20, Parent: 10, Group: 20, State: "S", Birth: "fixture-start", Entry: "/private/fixture/superagent __supervisor-log-relay 10"}
	for name, adjust := range map[string]func(*testenv.ObservedProcess){
		"reused PID":     func(process *testenv.ObservedProcess) { process.Birth = "different-start" },
		"foreign group":  func(process *testenv.ObservedProcess) { process.Group++ },
		"unknown entry":  func(process *testenv.ObservedProcess) { process.Entry = "" },
		"foreign parent": func(process *testenv.ObservedProcess) { process.Parent++ },
		"terminal":       func(process *testenv.ObservedProcess) { process.State = "Z" },
	} {
		t.Run(name, func(t *testing.T) {
			current := observed
			adjust(&current)
			require.False(t, sameWatchdogProcess(observed, current))
		})
	}
	orphan := observed
	orphan.Parent = 1
	require.True(t, sameWatchdogProcess(observed, orphan))
	terminal := observed
	terminal.State, terminal.Entry, terminal.Parent = "Z", "[superagent] <defunct>", 99
	require.True(t, exitedWatchdogProcess(observed, terminal))
	require.False(t, sameWatchdogProcess(observed, terminal))
	terminal.Birth = "different-start"
	require.False(t, exitedWatchdogProcess(observed, terminal))
}

func startWatchdogLease(t *testing.T, mode string) (*watchdogLease, string, time.Time) {
	t.Helper()
	root, err := testpeer.ShortFixtureRoot(os.TempDir(), "wd-")
	require.NoError(t, err)
	lease := &watchdogLease{root: root, processes: make(map[int]testenv.ObservedProcess), unconfirmed: make(map[[2]int]struct{})}
	t.Cleanup(func() { lease.release(t, mode) })
	for _, name := range []string{"home", "gate", "mass"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o700))
	}
	binary := testpeer.SharedBinary("superagent-web")
	if configured := os.Getenv("SUPERAGENT_CORE_CLOCK"); mode == "browser" && configured != "" {
		binary = configured
	}
	mass := testpeer.SharedBinary("massd-race")
	if configured := os.Getenv("SUPERAGENT_WATCHDOG_MASS"); mode == "browser" && configured != "" {
		mass = configured
	}
	for source, dest := range map[string]string{binary: "superagent", mass: "massd"} {
		require.True(t, filepath.IsAbs(source), "requires same-source prebuilt %s", dest)
		require.NoError(t, testpeer.InstallBinary(source, filepath.Join(root, dest)))
	}
	auth := rand.Text() + rand.Text()
	massToken := rand.Text() + rand.Text()
	coreConfig := fmt.Sprintf("massd:\n  endpoint: ws://localhost/jsonrpc\n  socket: %q\n  tokenFile: ./mass.token\n", filepath.Join(root, "sock"))
	if mode == "unready" {
		lease.startUnreadyProbe(massToken)
		coreConfig = fmt.Sprintf("massd:\n  endpoint: %q\n  tokenFile: ./mass.token\n", "ws"+strings.TrimPrefix(lease.probe.URL, "http")+"/jsonrpc")
	}
	for name, contents := range map[string]string{
		"management.token": auth,
		"mass.token":       massToken,
		"core.yaml":        coreConfig,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lease.mass, err = childproc.Start(ctx, childproc.Spec{
		Program: filepath.Join(root, "massd"), Dir: root, Env: lease.environment(),
		Args:         []string{"--socket", filepath.Join(root, "sock"), "--data", filepath.Join(root, "mass"), "--token-file", filepath.Join(root, "mass.token")},
		StartupFrame: true, TermGrace: 15 * time.Second,
	})
	require.NoError(t, err)
	frame, err := lease.mass.Startup(ctx)
	require.NoError(t, err)
	var receipt struct{ Socket string }
	require.NoError(t, json.Unmarshal([]byte(frame), &receipt))
	require.Equal(t, filepath.Join(root, "sock"), receipt.Socket)
	socket, err := os.Lstat(receipt.Socket)
	require.NoError(t, err)
	require.NotZero(t, socket.Mode()&os.ModeSocket)
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	lease.address = listener.Addr().String()
	require.NoError(t, listener.Close())
	program, err := os.Executable()
	require.NoError(t, err)
	log, err := os.Create(filepath.Join(root, "host.log"))
	require.NoError(t, err)
	defer log.Close()
	host := exec.CommandContext(context.WithoutCancel(t.Context()), program, watchdogHostArg, root, lease.address, mode)
	host.Dir, host.Env, host.Stdout, host.Stderr = root, lease.environment(), log, log
	host.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	input, err := host.StdinPipe()
	require.NoError(t, err)
	if err := host.Start(); err != nil {
		require.NoError(t, errors.Join(err, input.Close()))
	}
	lease.host, lease.input, lease.done = host, input, make(chan struct{})
	go func() {
		defer close(lease.done)
		lease.waitErr = host.Wait()
	}()
	return lease, auth, time.Now()
}

func (lease *watchdogLease) startUnreadyProbe(token string) {
	started := make(chan struct{})
	lease.probeStarted = started
	var held atomic.Bool
	lease.probe = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/jsonrpc" || request.Header.Get("Authorization") != "Bearer "+token {
			response.WriteHeader(http.StatusUnauthorized)
			return
		}
		connection, err := (&websocket.Upgrader{}).Upgrade(response, request, nil)
		if err != nil {
			return
		}
		defer connection.Close()
		if connection.SetReadDeadline(time.Now().Add(25*time.Second)) != nil {
			return
		}
		var call struct{ Method string }
		if connection.ReadJSON(&call) != nil || call.Method != "initialize" || !held.CompareAndSwap(false, true) {
			return
		}
		close(started)
		_, _, _ = connection.ReadMessage()
	}))
}

func (lease *watchdogLease) environment() []string {
	return testenv.ProcessEnv(filepath.Join(lease.root, "home"), lease.root)
}

func runWatchdogHost(root, address, mode string) error {
	lease := watchdogLease{root: root}
	env := lease.environment()
	if mode == "early-exit" || mode == "unready" {
		env = append(env, "SUPERAGENT_TEST_GATE_STAGE="+watchdogGate, "SUPERAGENT_TEST_GATE_DIR="+filepath.Join(root, "gate"))
	}
	handle, err := childproc.Start(context.Background(), childproc.Spec{
		Program: filepath.Join(root, "superagent"), Dir: root, Env: env, TermGrace: 30 * time.Second,
		Args: []string{
			"serve", "--watchdog", "--listen", address, "--state-dir", filepath.Join(root, "run"),
			"--core-config", filepath.Join(root, "core.yaml"), "--token-file", filepath.Join(root, "management.token"),
			"--parent-pid", strconv.Itoa(os.Getpid()), "--startup-timeout", "20s",
		},
	})
	if err != nil {
		return err
	}
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		_, _ = io.Copy(io.Discard, os.Stdin)
	}()
	var unexpectedExit error
	select {
	case <-inputDone:
		if mode == "early-exit" {
			return errWatchdogHostEarlyExit
		}
	case <-handle.Done():
		unexpectedExit = errors.New("Supervisor exited before fixture host input closed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 37*time.Second)
	defer cancel()
	result, err := handle.Stop(ctx)
	if failure := errors.Join(unexpectedExit, err, confirmWatchdogWait("Supervisor", result)); failure != nil {
		return errors.Join(failure, os.WriteFile(filepath.Join(root, "supervisor.stderr"), []byte(result.StderrTail), 0o600))
	}
	fmt.Printf("Supervisor Wait confirmed: pid=%d pgid=%d exit=%d\n", result.PID, result.PGID, result.ExitCode)
	return nil
}

func confirmWatchdogWait(name string, result childproc.Result) error {
	if !result.CanReplace() || result.WaitErr != nil || result.LogErr != nil || result.Escalated ||
		strings.Contains(result.StdoutTail, "DATA RACE") || strings.Contains(result.StderrTail, "DATA RACE") {
		return errors.Join(fmt.Errorf("%s Wait: pid=%d reaped=%t escalated=%t exit=%d signal=%s",
			name, result.PID, result.Reaped, result.Escalated, result.ExitCode, result.Signal),
			result.WaitErr, result.CleanupErr, result.LogErr)
	}
	return nil
}

func (lease *watchdogLease) cli(t *testing.T, target any, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, filepath.Join(lease.root, "superagent"),
		append([]string{"deployment", "--endpoint", "http://" + lease.address, "--token-file", filepath.Join(lease.root, "management.token")}, args...)...)
	command.Dir, command.Env = lease.root, lease.environment()
	data, err := command.Output()
	require.NoError(t, err, "deployment %s", args[0])
	require.NoError(t, json.Unmarshal(data, target))
}

func (lease *watchdogLease) await(t *testing.T, auth, state string, started time.Time) supervisor.CoreStatus {
	t.Helper()
	client := &http.Client{Timeout: 400 * time.Millisecond, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithDeadline(t.Context(), started.Add(15*time.Second))
	defer cancel()
	var status supervisor.Status
	for ctx.Err() == nil {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+lease.address+supervisor.APIPrefix+"/status", http.NoBody)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer "+auth)
		if response, err := client.Do(request); err == nil {
			decode := json.NewDecoder(response.Body).Decode(&status)
			require.NoError(t, response.Body.Close())
			_, gate := os.Stat(filepath.Join(lease.root, "gate", watchdogGate))
			if response.StatusCode == http.StatusOK && decode == nil && status.Core.State == state &&
				status.Core.PID > 1 && status.Core.Generation != "" &&
				(state == "starting" && gate == nil ||
					state == "ready" && status.Watchdog != nil && status.Watchdog.State == "ready" && status.Watchdog.PID > 1) {
				break
			}
		}
		select {
		case <-lease.done:
			log, err := os.ReadFile(filepath.Join(lease.root, "host.log"))
			require.NoError(t, err)
			t.Fatalf("fixture host exited before Core %s: %v\n%s", state, lease.waitErr, log)
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
	require.NoError(t, ctx.Err(), "did not observe Core %s with PID and generation", state)
	if state == "starting" {
		require.FileExists(t, filepath.Join(lease.root, "gate", watchdogGate))
	}
	require.NoError(t, lease.capture(ctx))
	require.Positive(t, lease.supervisorPID)
	require.Equal(t, lease.supervisorPID, lease.processes[status.Core.PID].Parent)
	require.Equal(t, status.Core.PID, lease.processes[status.Core.PID].Group)
	require.Contains(t, lease.processes[status.Core.PID].Entry, " --supervisor-generation "+status.Core.Generation+" ")
	if state == "ready" {
		require.Equal(t, lease.supervisorPID, lease.processes[status.Watchdog.PID].Parent)
		require.Equal(t, status.Watchdog.PID, lease.processes[status.Watchdog.PID].Group)
	}
	relay := false
	for _, process := range lease.processes {
		t.Logf("owned fixture pid=%d ppid=%d pgid=%d birth=%s", process.PID, process.Parent, process.Group, process.Birth)
		if strings.Contains(process.Entry, " __supervisor-log-relay ") {
			require.Equal(t, lease.supervisorPID, process.Parent)
			require.Equal(t, process.PID, process.Group)
			relay = true
		}
	}
	require.True(t, relay, "did not observe the dedicated Supervisor relay")
	for _, path := range lease.locks(state == "ready") {
		requireWatchdogLockHeld(t, path)
	}
	t.Logf("Watchdog lease: host=%d supervisor=%d Core=%s/%d state=%s; relay observed", lease.host.Process.Pid, lease.supervisorPID, status.Core.Generation, status.Core.PID, state)
	return status.Core
}

func requireWatchdogLockHeld(t *testing.T, path string) {
	t.Helper()
	require.FileExists(t, path)
	lock, err := childproc.LockFile(path)
	if err == nil {
		require.NoError(t, lock.Close())
	}
	require.ErrorIs(t, err, childproc.ErrLockHeld)
}

func (lease *watchdogLease) locks(ready bool) []string {
	paths := []string{filepath.Join(lease.root, "mass", "writer.lock"), filepath.Join(lease.root, "run", ".supervisor.lock")}
	if ready {
		paths = append(paths, filepath.Join(lease.root, "run", "core", ".core.lock"), filepath.Join(lease.root, "run", "watchdog", watchdog.InstanceLock))
	}
	return paths
}

func (lease *watchdogLease) capture(ctx context.Context) error {
	table, err := testenv.ObserveProcesses(ctx)
	if err != nil {
		return err
	}
	program := filepath.Join(lease.root, "superagent") + " "
	host := strconv.Itoa(lease.host.Process.Pid)
	var problems error
	for _, row := range table {
		args, ok := strings.CutPrefix(row.Entry, program)
		if !ok || !strings.HasPrefix(args, "serve ") {
			continue
		}
		if (row.Parent != lease.host.Process.Pid && row.Parent != 1) || row.Group != row.PID ||
			!strings.Contains(args, " --parent-pid "+host+" ") ||
			!strings.Contains(args, " --state-dir "+filepath.Join(lease.root, "run")+" ") ||
			(lease.supervisorPID != 0 && lease.supervisorPID != row.PID) {
			problems = errors.Join(problems, lease.noteUnconfirmed(row))
			continue
		}
		lease.supervisorPID = row.PID
		problems = errors.Join(problems, lease.recordProcess(row))
	}
	parent := strconv.Itoa(lease.supervisorPID)
	for _, row := range table {
		previous, observed := lease.processes[row.PID]
		if observed && exitedWatchdogProcess(previous, row) {
			continue
		}
		args, private := strings.CutPrefix(row.Entry, program)
		if private && strings.HasPrefix(args, "serve ") {
			continue
		}
		entry, rest, _ := strings.Cut(args, " ")
		dependent := entry == "__managed-core" || entry == "__managed-watchdog"
		relay := entry == "__supervisor-log-relay"
		_, descendant := lease.processes[row.Parent]
		if !observed && !private && !descendant && row.Parent != lease.host.Process.Pid {
			continue
		}
		managedOwner := dependent && strings.HasSuffix(rest, " --parent-pid "+parent)
		relayOwner := relay && rest == parent
		if lease.supervisorPID <= 1 || !private || (row.Parent != lease.supervisorPID && row.Parent != 1) ||
			row.Group != row.PID || (!managedOwner && !relayOwner) {
			problems = errors.Join(problems, lease.noteUnconfirmed(row))
			continue
		}
		problems = errors.Join(problems, lease.recordProcess(row))
	}
	return problems
}

func (lease *watchdogLease) noteUnconfirmed(row testenv.ObservedProcess) error {
	lease.unconfirmed[[2]int{row.PID, row.Group}] = struct{}{}
	return fmt.Errorf("unconfirmed fixture identity pid=%d ppid=%d pgid=%d birth=%s state=%s",
		row.PID, row.Parent, row.Group, row.Birth, row.State)
}

func (lease *watchdogLease) recordProcess(row testenv.ObservedProcess) error {
	if !sameWatchdogProcess(row, row) {
		return lease.noteUnconfirmed(row)
	}
	if previous, ok := lease.processes[row.PID]; ok {
		if !sameWatchdogProcess(previous, row) {
			return lease.noteUnconfirmed(row)
		}
		return nil
	}
	lease.processes[row.PID] = row
	return nil
}

func sameWatchdogProcess(previous, current testenv.ObservedProcess) bool {
	return sameWatchdogBirth(previous, current) && current.State != "" && !terminalWatchdogState(current.State) &&
		current.Entry != "" && previous.Entry == current.Entry &&
		(previous.Parent == current.Parent || current.Parent == 1)
}

func exitedWatchdogProcess(previous, current testenv.ObservedProcess) bool {
	return sameWatchdogBirth(previous, current) && terminalWatchdogState(current.State)
}

func sameWatchdogBirth(previous, current testenv.ObservedProcess) bool {
	return previous.PID == current.PID && previous.Group == current.Group &&
		previous.Birth != "" && previous.Birth == current.Birth
}

func terminalWatchdogState(state string) bool {
	return strings.HasPrefix(state, "Z") || strings.HasPrefix(state, "X")
}

func (lease *watchdogLease) release(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 78*time.Second)
	defer cancel()
	var uncertain error
	if lease.host != nil {
		if err := lease.capture(ctx); err != nil {
			t.Logf("fixture snapshot before host Wait: %v", err)
		}
		_ = lease.input.Close()
		waited := false
		select {
		case <-lease.done:
			waited = true
		case <-time.After(39 * time.Second):
			t.Error("fixture host required a forced stop")
			if err := lease.capture(ctx); err != nil {
				t.Logf("fixture snapshot before forced host stop: %v", err)
			}
			_ = lease.host.Process.Kill()
			select {
			case <-lease.done:
				waited = true
			case <-time.After(3 * time.Second):
				uncertain = errors.Join(uncertain, errors.New("fixture host Wait not confirmed"))
			}
		}
		var waitFailure error
		if waited {
			waitErr := lease.waitErr
			t.Logf("Watchdog fixture host Wait: mode=%s exit=%v", mode, waitErr)
			var failure *exec.ExitError
			switch {
			case mode == "early-exit":
				if !errors.As(waitErr, &failure) || failure.ExitCode() != 23 {
					waitFailure = errors.Join(errors.New("expected injected host exit status 23"), waitErr)
				}
			case mode == "sigkill":
				if !errors.As(waitErr, &failure) || failure.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					waitFailure = errors.Join(errors.New("expected injected host SIGKILL"), waitErr)
				}
			case waitErr != nil:
				waitFailure = fmt.Errorf("fixture host clean Wait: %w", waitErr)
			}
			uncertain = errors.Join(uncertain, lease.releaseDependents(t, ctx))
		}
		log, err := os.ReadFile(filepath.Join(lease.root, "host.log"))
		if err != nil {
			uncertain = errors.Join(uncertain, fmt.Errorf("read fixture host log: %w", err))
		} else {
			if mode == "early-exit" && !strings.Contains(string(log), errWatchdogHostEarlyExit.Error()) {
				uncertain = errors.Join(uncertain, errors.New("missing injected early-exit receipt"))
			}
			if mode != "early-exit" && mode != "sigkill" && waited && lease.waitErr == nil {
				_, receipt, found := strings.Cut(string(log), "Supervisor Wait confirmed: ")
				if found {
					line, _, _ := strings.Cut(receipt, "\n")
					t.Logf("Supervisor Wait confirmed: %s", line)
				} else {
					uncertain = errors.Join(uncertain, errors.New("missing Supervisor Wait receipt"))
				}
			}
			if strings.Contains(string(log), "DATA RACE") {
				uncertain = errors.Join(uncertain, errors.New("fixture host reported a data race"))
			}
		}
		uncertain = errors.Join(uncertain, waitFailure)
	}
	if lease.mass != nil {
		result, err := lease.mass.Stop(ctx)
		report := confirmWatchdogWait("dedicated MASS", result)
		uncertain = errors.Join(uncertain, report, err)
		if report == nil && err == nil {
			t.Logf("dedicated MASS Wait confirmed: pid=%d pgid=%d exit=%d", result.PID, result.PGID, result.ExitCode)
		}
		if _, err := os.Lstat(filepath.Join(lease.root, "sock")); err == nil {
			uncertain = errors.Join(uncertain, errors.New("MASS socket still exists after Wait"))
		} else if !errors.Is(err, os.ErrNotExist) {
			uncertain = errors.Join(uncertain, fmt.Errorf("MASS socket removal not confirmed: %w", err))
		}
	}
	for _, path := range lease.locks(true) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		lock, err := childproc.LockFile(path)
		if err == nil {
			err = lock.Close()
		}
		uncertain = errors.Join(uncertain, err)
	}
	var addresses []string
	if lease.address != "" {
		addresses = append(addresses, lease.address)
	}
	if lease.probe != nil {
		addresses = append(addresses, lease.probe.Listener.Addr().String())
		lease.probe.Close()
	}
	for _, address := range addresses {
		listener, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
		if err == nil {
			err = listener.Close()
		}
		uncertain = errors.Join(uncertain, err)
	}
	if uncertain != nil {
		t.Errorf("preserving fixture root %s and host.log: release unconfirmed: %v", lease.root, uncertain)
		return
	}
	if t.Failed() {
		t.Logf("fixture resources released; preserving failed fixture root %s", lease.root)
		return
	}
	require.NoError(t, os.RemoveAll(lease.root))
	require.NoDirExists(t, lease.root)
	t.Logf("Watchdog fixture release confirmed mode=%s: host Wait, process groups, locks, management port, MASS socket and isolated root", mode)
}

func (lease *watchdogLease) releaseDependents(t *testing.T, ctx context.Context) error {
	t.Helper()
	releaseStatus := func(probe context.Context) error {
		problems := lease.capture(probe)
		if !errors.Is(syscall.Kill(-lease.host.Process.Pid, 0), syscall.ESRCH) {
			problems = errors.Join(problems, fmt.Errorf("fixture host group %d still present", lease.host.Process.Pid))
		}
		for _, observed := range lease.processes {
			if !errors.Is(syscall.Kill(observed.PID, 0), syscall.ESRCH) ||
				!errors.Is(syscall.Kill(-observed.Group, 0), syscall.ESRCH) {
				problems = errors.Join(problems, fmt.Errorf("fixture pid=%d or pgid=%d still present", observed.PID, observed.Group))
			}
		}
		for pair := range lease.unconfirmed {
			if !errors.Is(syscall.Kill(pair[0], 0), syscall.ESRCH) || !errors.Is(syscall.Kill(-pair[1], 0), syscall.ESRCH) {
				problems = errors.Join(problems, fmt.Errorf("unconfirmed pid=%d or pgid=%d still present", pair[0], pair[1]))
			} else {
				delete(lease.unconfirmed, pair)
			}
		}
		return problems
	}
	await := func(budget time.Duration) error {
		probe, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			last := releaseStatus(probe)
			if last == nil {
				return nil
			}
			select {
			case <-probe.Done():
				return last
			case <-ticker.C:
			}
		}
	}
	if err := await(12 * time.Second); err == nil {
		return nil
	} else {
		t.Logf("fixture natural release deadline after host Wait: %v", err)
	}
	var uncertain error
	for _, observed := range lease.processes {
		if errors.Is(syscall.Kill(observed.PID, 0), syscall.ESRCH) {
			continue
		}
		table, err := testenv.ObserveProcesses(ctx)
		if err != nil {
			return err
		}
		confirmed := false
		for _, current := range table {
			if exitedWatchdogProcess(observed, current) {
				confirmed = true
				t.Logf("terminal fixture pid=%d pgid=%d awaits reap; no fallback signal", current.PID, current.Group)
				break
			}
			if sameWatchdogProcess(observed, current) {
				confirmed = true
				t.Errorf("Watchdog fixture fallback required: pid=%d pgid=%d birth=%s", current.PID, current.Group, current.Birth)
				if err := syscall.Kill(current.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					uncertain = errors.Join(uncertain, err)
				}
				break
			}
		}
		if !confirmed && !errors.Is(syscall.Kill(observed.PID, 0), syscall.ESRCH) {
			t.Logf("refusing fallback signal for unconfirmed PID %d", observed.PID)
		}
	}
	if err := await(3 * time.Second); err != nil {
		uncertain = errors.Join(uncertain, fmt.Errorf("fixture dependents or process groups not released after host Wait and fallback: %w", err))
	}
	return uncertain
}
