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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
			lease.await(t, auth, state, started)
			if mode == "sigkill" {
				require.NoError(t, lease.host.Process.Kill())
			}
		})
	}
}

func TestWatchdogFixtureFallbackIdentity(t *testing.T) {
	observed := testenv.ObservedProcess{PID: 20, Parent: 10, Group: 20, Birth: "fixture-start", Entry: "/private/fixture/superagent __supervisor-log-relay 10"}
	for name, adjust := range map[string]func(*testenv.ObservedProcess){
		"reused PID":     func(process *testenv.ObservedProcess) { process.Birth = "different-start" },
		"foreign group":  func(process *testenv.ObservedProcess) { process.Group++ },
		"unknown entry":  func(process *testenv.ObservedProcess) { process.Entry = "" },
		"foreign parent": func(process *testenv.ObservedProcess) { process.Parent++ },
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
}

func startWatchdogLease(t *testing.T, mode string) (*watchdogLease, string, time.Time) {
	t.Helper()
	root, err := testpeer.ShortFixtureRoot(os.TempDir(), "wd-")
	require.NoError(t, err)
	lease := &watchdogLease{root: root, processes: make(map[int]testenv.ObservedProcess)}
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
	for name, contents := range map[string]string{
		"management.token": auth,
		"mass.token":       rand.Text() + rand.Text(),
		"core.yaml":        fmt.Sprintf("massd:\n  endpoint: ws://localhost/jsonrpc\n  socket: %q\n  tokenFile: ./mass.token\n", filepath.Join(root, "sock")),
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
	return errors.Join(unexpectedExit, err, confirmWatchdogWait("Supervisor", result))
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

func (lease *watchdogLease) await(t *testing.T, auth, state string, started time.Time) {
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
		require.FileExists(t, path)
		lock, err := childproc.LockFile(path)
		if err == nil {
			require.NoError(t, lock.Close())
		}
		require.ErrorIs(t, err, childproc.ErrLockHeld)
	}
	t.Logf("Watchdog lease: host=%d supervisor=%d Core=%s/%d state=%s; relay observed", lease.host.Process.Pid, lease.supervisorPID, status.Core.Generation, status.Core.PID, state)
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
			problems = errors.Join(problems, fmt.Errorf("unconfirmed Supervisor identity pid=%d group=%d", row.PID, row.Group))
			continue
		}
		lease.supervisorPID = row.PID
		problems = errors.Join(problems, lease.recordProcess(row))
	}
	parent := strconv.Itoa(lease.supervisorPID)
	for _, row := range table {
		args, private := strings.CutPrefix(row.Entry, program)
		if private && strings.HasPrefix(args, "serve ") {
			continue
		}
		entry, rest, _ := strings.Cut(args, " ")
		dependent := entry == "__managed-core" || entry == "__managed-watchdog"
		relay := entry == "__supervisor-log-relay"
		_, descendant := lease.processes[row.Parent]
		if !private && !descendant && row.Parent != lease.host.Process.Pid {
			continue
		}
		managedOwner := dependent && strings.HasSuffix(rest, " --parent-pid "+parent)
		relayOwner := relay && rest == parent
		if lease.supervisorPID <= 1 || !private || (row.Parent != lease.supervisorPID && row.Parent != 1) ||
			row.Group != row.PID || (!managedOwner && !relayOwner) {
			problems = errors.Join(problems, fmt.Errorf("unconfirmed dependent identity pid=%d group=%d", row.PID, row.Group))
			continue
		}
		problems = errors.Join(problems, lease.recordProcess(row))
	}
	return problems
}

func (lease *watchdogLease) recordProcess(row testenv.ObservedProcess) error {
	if previous, ok := lease.processes[row.PID]; ok && !sameWatchdogProcess(previous, row) {
		return fmt.Errorf("fixture PID %d changed identity", row.PID)
	}
	lease.processes[row.PID] = row
	return nil
}

func sameWatchdogProcess(previous, current testenv.ObservedProcess) bool {
	return previous.PID == current.PID && previous.Group == current.Group &&
		previous.Birth != "" && previous.Birth == current.Birth && previous.Entry == current.Entry &&
		(previous.Parent == current.Parent || current.Parent == 1)
}

func (lease *watchdogLease) release(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 78*time.Second)
	defer cancel()
	var uncertain error
	if lease.host != nil {
		uncertain = lease.capture(ctx)
		_ = lease.input.Close()
		waited := false
		select {
		case <-lease.done:
			waited = true
		case <-time.After(39 * time.Second):
			t.Error("fixture host required a forced stop")
			uncertain = errors.Join(uncertain, lease.capture(ctx))
			_ = lease.host.Process.Kill()
			select {
			case <-lease.done:
				waited = true
			case <-time.After(3 * time.Second):
				uncertain = errors.Join(uncertain, errors.New("fixture host Wait not confirmed"))
			}
		}
		if waited {
			waitErr := lease.waitErr
			t.Logf("Watchdog fixture host Wait: mode=%s exit=%v", mode, waitErr)
			var failure *exec.ExitError
			switch {
			case mode == "early-exit":
				if !errors.As(waitErr, &failure) || failure.ExitCode() != 23 {
					t.Errorf("expected injected host exit, got %v", waitErr)
				}
			case mode == "sigkill":
				if !errors.As(waitErr, &failure) || failure.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Errorf("expected injected host SIGKILL, got %v", waitErr)
				}
			case waitErr != nil:
				t.Errorf("fixture host clean Wait: %v", waitErr)
			}
			uncertain = errors.Join(uncertain, lease.releaseDependents(t, ctx))
		}
		log, err := os.ReadFile(filepath.Join(lease.root, "host.log"))
		if err != nil {
			t.Errorf("read fixture host log: %v", err)
		} else {
			if mode == "early-exit" && !strings.Contains(string(log), errWatchdogHostEarlyExit.Error()) {
				t.Error("missing injected early-exit receipt")
			}
			if strings.Contains(string(log), "DATA RACE") {
				t.Error("fixture host reported a data race")
			}
		}
	}
	if lease.mass != nil {
		result, err := lease.mass.Stop(ctx)
		report := confirmWatchdogWait("dedicated MASS", result)
		if report != nil {
			t.Error(report)
		}
		if !result.CanReplace() {
			uncertain = errors.Join(uncertain, report)
		}
		uncertain = errors.Join(uncertain, err)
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
	if lease.address != "" {
		listener, err := new(net.ListenConfig).Listen(ctx, "tcp", lease.address)
		if err == nil {
			err = listener.Close()
		}
		uncertain = errors.Join(uncertain, err)
	}
	if uncertain != nil {
		t.Errorf("preserving fixture root %s: release unconfirmed: %v", lease.root, uncertain)
		return
	}
	require.NoError(t, os.RemoveAll(lease.root))
	require.NoDirExists(t, lease.root)
	t.Logf("Watchdog fixture release confirmed mode=%s: host Wait, process groups, locks, management port, MASS socket and isolated root", mode)
}

func (lease *watchdogLease) releaseDependents(t *testing.T, ctx context.Context) error {
	t.Helper()
	released := func() (bool, error) {
		if err := lease.capture(ctx); err != nil {
			return false, err
		}
		if !errors.Is(syscall.Kill(-lease.host.Process.Pid, 0), syscall.ESRCH) {
			return false, nil
		}
		for _, observed := range lease.processes {
			if !errors.Is(syscall.Kill(observed.PID, 0), syscall.ESRCH) ||
				!errors.Is(syscall.Kill(-observed.Group, 0), syscall.ESRCH) {
				return false, nil
			}
		}
		return true, nil
	}
	await := func(budget time.Duration) (bool, error) {
		deadline := time.Now().Add(budget)
		for {
			if ok, err := released(); ok || err != nil || time.Now().After(deadline) {
				return ok, err
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if ok, err := await(12 * time.Second); ok || err != nil {
		return err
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
		matched := false
		for _, current := range table {
			if sameWatchdogProcess(observed, current) {
				matched = true
				t.Errorf("Watchdog fixture fallback required: pid=%d pgid=%d birth=%s", current.PID, current.Group, current.Birth)
				if err := syscall.Kill(current.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					uncertain = errors.Join(uncertain, err)
				}
				break
			}
		}
		if !matched && !errors.Is(syscall.Kill(observed.PID, 0), syscall.ESRCH) {
			uncertain = errors.Join(uncertain, fmt.Errorf("refusing fallback signal for unconfirmed PID %d", observed.PID))
		}
	}
	if ok, err := await(3 * time.Second); !ok {
		uncertain = errors.Join(uncertain, err, errors.New("fixture dependents or process groups still present after host Wait and fallback"))
	}
	return uncertain
}
