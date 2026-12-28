package supervisor_test

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/url"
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
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
)

const (
	testenvMode        = "TESTENV_HOST_MODE"
	testenvEvidenceDir = "TESTENV_EVIDENCE_DIR"
)

type observedTestenv struct {
	Root, Home, Namespace string
	Mass, Supervisor      childproc.Identity
	CorePID               int
	Locks, Endpoints      []string
}

type observedTestenvProcess struct {
	PID, Parent, Group int
	Started            string
}

func TestTestenvCleanup(t *testing.T) {
	if mode := os.Getenv(testenvMode); mode != "" {
		if mode == "concurrent" {
			for _, name := range []string{"left", "right"} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					testenvHost(t, mode, name)
				})
			}
		} else {
			testenvHost(t, mode, "host")
		}
		return
	}

	sentinel := testenv.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	require.NoError(t, sentinel.StartMASS(ctx))
	cancel()
	binary := corefixture.PrebuiltCore(t)
	for _, mode := range []string{"normal", "partial", "fatal", "panic", "cancel", "kill", "concurrent"} {
		t.Run(mode, func(t *testing.T) {
			observeTestenvHost(t, mode, binary)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			rpc, err := sentinel.NewRPC()
			require.NoError(t, err)
			defer rpc.Close()
			require.NoError(t, rpc.Initialize(ctx, nil, nil), "sibling daemon did not survive fixture cleanup")
		})
	}
}

func testenvHost(t *testing.T, mode, name string) {
	t.Helper()
	dir := os.Getenv(testenvEvidenceDir)
	require.NotEmpty(t, dir)
	env := testenv.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 16*time.Second)
	defer cancel()
	require.NoError(t, env.StartMASS(ctx))
	wantCore := "ready"
	if mode == "partial" {
		require.NoError(t, os.WriteFile(filepath.Join(env.Root, "mass.token"), []byte("unaccepted-fixture-credential"), 0o600))
		wantCore = "backoff"
	}
	require.NoError(t, env.StartSupervisor(ctx, ""))
	status, err := env.AwaitCore(ctx, wantCore)
	require.NoError(t, err)
	if mode == "partial" {
		require.Equal(t, "massd_unavailable", status.Core.Reason)
		require.Zero(t, status.Core.PID)
		rpc, err := env.NewRPC()
		require.NoError(t, err)
		defer rpc.Close()
		require.NoError(t, rpc.Initialize(ctx, nil, nil), "MASS must remain reachable with its own credential")
	} else {
		require.Greater(t, status.Core.PID, 1)
	}
	var waiting chan error
	var cancelWait context.CancelFunc
	if mode == "cancel" {
		var waitContext context.Context
		waitContext, cancelWait = context.WithCancel(t.Context())
		defer cancelWait()
		waiting = make(chan error, 1)
		go func() {
			_, err := env.AwaitCore(waitContext, "stopped")
			waiting <- err
		}()
	}
	locks := []string{env.MassLock(), filepath.Join(env.StateDir, ".supervisor.lock")}
	if status.Core.PID != 0 {
		locks = append(locks, filepath.Join(env.StateDir, "core", ".core.lock"))
	}
	record := observedTestenv{
		Root: env.Root, Home: env.Home, Namespace: env.Namespace,
		Mass: env.Mass.Identity(), Supervisor: env.Supervisor.Identity(), CorePID: status.Core.PID,
		Locks: locks, Endpoints: []string{env.MassEndpoint, env.Endpoint},
	}
	data, err := json.Marshal(record)
	require.NoError(t, err)
	pending, published := filepath.Join(dir, name+".tmp"), filepath.Join(dir, name+".json")
	require.NoError(t, os.WriteFile(pending, data, 0o600))
	require.NoError(t, os.Rename(pending, published))
	release, releaseCancel := context.WithTimeout(t.Context(), 18*time.Second)
	defer releaseCancel()
	require.True(t, awaitFixtureFile(release, filepath.Join(dir, "release")), "independent observer did not release the host")
	switch mode {
	case "fatal":
		t.Fatal("injected testenv Fatal")
	case "panic":
		panic("injected testenv panic")
	case "cancel":
		cancelWait()
		select {
		case err := <-waiting:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("canceled startup observation did not return")
		}
	}
}

func observeTestenvHost(t *testing.T, mode, binary string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	temp := filepath.Join(dir, "temp")
	require.NoError(t, os.Mkdir(temp, 0o700))
	home := filepath.Join(dir, "home")
	require.NoError(t, os.Mkdir(home, 0o700))
	log, err := os.Create(filepath.Join(dir, "host.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), self, "-test.run=^TestTestenvCleanup$", "-test.v", "-test.parallel=2", "-test.timeout=65s")
	cmd.Env = append(testenv.ProcessEnv(home, temp),
		"SUPERAGENT_CORE="+binary, testenvMode+"="+mode, testenvEvidenceDir+"="+dir,
	)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, cmd.Start())
	host := &fixtureProcess{cmd: cmd, logs: log.Name(), done: make(chan struct{})}
	var processes []observedTestenvProcess
	t.Cleanup(func() {
		select {
		case <-host.done:
		default:
			processes = append(processes, testenvDescendants(cmd.Process.Pid)...)
			_ = cmd.Process.Kill()
			select {
			case <-host.done:
			case <-time.After(3 * time.Second):
				t.Error("testenv observer could not reap its test host")
			}
		}
		for _, process := range processes {
			if process.Started == "" || managedFixtureIdentity(process.PID) != process.Started {
				continue
			}
			if group, err := syscall.Getpgid(process.PID); err != nil || group != process.Group {
				continue
			}
			t.Errorf("testenv observer had to intervene after leak: %+v", process)
			_ = syscall.Kill(process.PID, syscall.SIGKILL)
		}
	})
	go func() {
		defer close(host.done)
		host.err = cmd.Wait()
	}()

	names := []string{"host"}
	if mode == "concurrent" {
		names = []string{"left", "right"}
	}
	var instances []observedTestenv
	for _, name := range names {
		var record observedTestenv
		path := filepath.Join(dir, name+".json")
		require.Eventually(t, func() bool {
			data, err := os.ReadFile(path)
			return err == nil && json.Unmarshal(data, &record) == nil
		}, 18*time.Second, 30*time.Millisecond, "no resource record: %s", path)
		require.True(t, strings.HasPrefix(record.Root, temp+string(os.PathSeparator)))
		instances = append(instances, record)
	}

	processes = testenvDescendants(cmd.Process.Pid)
	require.NotEmpty(t, processes)
	for _, instance := range instances {
		requireTestenvOwnership(t, cmd.Process.Pid, instance, processes)
	}
	if mode == "concurrent" {
		requireDistinctTestenvs(t, instances[0], instances[1])
	}
	t.Logf("observer host=%d resources=%+v processes=%+v", cmd.Process.Pid, instances, processes)
	releasedAt := time.Now()
	if mode == "kill" {
		require.NoError(t, cmd.Process.Kill())
	} else {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "release"), nil, 0o600))
	}

	exit := host.wait(t)
	output := readFixtureFile(t, log.Name())
	require.NotContains(t, output, "testenv cleanup:")
	require.NotContains(t, output, "DATA RACE")
	switch mode {
	case "kill":
		var failure *exec.ExitError
		require.ErrorAs(t, exit, &failure)
		require.Equal(t, syscall.SIGKILL, failure.Sys().(syscall.WaitStatus).Signal())
	case "fatal", "panic":
		require.Error(t, exit)
		require.Contains(t, output, "injected testenv "+map[string]string{"fatal": "Fatal", "panic": "panic"}[mode])
		require.NotContains(t, output, "test timed out")
	default:
		require.NoError(t, exit, "%s", output)
	}
	awaitTestenvRelease(t, processes)
	require.ErrorIs(t, syscall.Kill(-cmd.Process.Pid, 0), syscall.ESRCH)
	for _, instance := range instances {
		if mode == "kill" {
			for _, path := range instance.Locks {
				require.True(t, managedLockAvailable(path), "lock still held: %s", path)
			}
			require.NoError(t, os.RemoveAll(instance.Root))
		}
		require.NoDirExists(t, instance.Root)
		for _, endpoint := range instance.Endpoints {
			address, err := url.Parse(endpoint)
			require.NoError(t, err)
			listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", address.Host)
			require.NoError(t, err, "listener still held: %s", address.Host)
			require.NoError(t, listener.Close())
		}
	}
	t.Logf("observer mode=%s: process groups, locks, listeners and roots released after %s", mode, time.Since(releasedAt))
}

func requireTestenvOwnership(t *testing.T, host int, instance observedTestenv, processes []observedTestenvProcess) {
	t.Helper()
	byPID := make(map[int]observedTestenvProcess, len(processes))
	for _, process := range processes {
		byPID[process.PID] = process
	}
	for _, child := range []childproc.Identity{instance.Mass, instance.Supervisor} {
		require.Positive(t, child.PID)
		process := byPID[child.PID]
		require.Equal(t, host, process.Parent)
		require.Equal(t, child.PGID, process.Group)
		require.NotEmpty(t, child.ProcessStart)
		require.NotEmpty(t, process.Started)
	}
	if instance.CorePID != 0 {
		core := byPID[instance.CorePID]
		require.Equal(t, instance.Supervisor.PID, core.Parent)
		require.Equal(t, core.PID, core.Group)
		require.NotEmpty(t, core.Started)
	}
	require.Condition(t, func() bool {
		for _, process := range processes {
			if process.Parent == instance.Supervisor.PID && process.PID != instance.CorePID && process.Started != "" {
				return true
			}
		}
		return false
	}, "Supervisor auxiliary process was not observed")
	for _, path := range instance.Locks {
		require.FileExists(t, path)
		require.False(t, managedLockAvailable(path), "lock was not held: %s", path)
	}
}

func requireDistinctTestenvs(t *testing.T, left, right observedTestenv) {
	t.Helper()
	require.NotEqual(t, left.Root, right.Root)
	require.NotEqual(t, left.Home, right.Home)
	require.NotEqual(t, left.Namespace, right.Namespace)
	for _, endpoint := range left.Endpoints {
		require.NotContains(t, right.Endpoints, endpoint)
	}
	token := func(instance observedTestenv) string {
		t.Helper()
		return readFixtureFile(t, filepath.Join(instance.Root, "mass.token"))
	}
	leftToken, rightToken := token(left), token(right)
	require.Zero(t, subtle.ConstantTimeCompare([]byte(leftToken), []byte(rightToken)), "MASS credentials must be distinct")
	for _, probe := range []struct{ endpoint, correct, other string }{
		{left.Endpoints[0], leftToken, rightToken},
		{right.Endpoints[0], rightToken, leftToken},
	} {
		for _, credential := range []string{probe.correct, probe.other} {
			rpc, err := client.New(probe.endpoint, credential, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 1})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			err = rpc.Initialize(ctx, nil, nil)
			cancel()
			require.NoError(t, rpc.Close())
			if credential == probe.correct {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "cross-environment credential accepted")
			}
		}
	}
}

func testenvDescendants(parent int) []observedTestenvProcess {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/bin/ps", "-A", "-o", "pid=", "-o", "ppid=", "-o", "pgid=").Output()
	if err != nil {
		return nil
	}
	children := make(map[int][]observedTestenvProcess)
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		pid, errPID := strconv.Atoi(fields[0])
		ppid, errParent := strconv.Atoi(fields[1])
		pgid, errGroup := strconv.Atoi(fields[2])
		if errPID == nil && errParent == nil && errGroup == nil && pid > 1 && pgid > 1 {
			children[ppid] = append(children[ppid], observedTestenvProcess{PID: pid, Parent: ppid, Group: pgid})
		}
	}
	var out []observedTestenvProcess
	queue := []int{parent}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		for _, process := range children[current] {
			process.Started = managedFixtureIdentity(process.PID)
			if process.Started != "" {
				out = append(out, process)
				queue = append(queue, process.PID)
			}
		}
	}
	return out
}

func awaitTestenvRelease(t *testing.T, processes []observedTestenvProcess) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, process := range processes {
			if !errors.Is(syscall.Kill(process.PID, 0), syscall.ESRCH) ||
				!errors.Is(syscall.Kill(-process.Group, 0), syscall.ESRCH) {
				return false
			}
		}
		return true
	}, 40*time.Second, 50*time.Millisecond, "testenv children or groups remained after test host exit")
}
