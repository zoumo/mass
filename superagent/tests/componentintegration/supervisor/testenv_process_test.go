package supervisor_test

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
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
	dir, err := testpeer.ShortFixtureRoot(os.TempDir(), "testenv-observer-")
	require.NoError(t, err)
	settled := false
	t.Cleanup(func() {
		if !settled || t.Failed() {
			t.Logf("preserving testenv observer root: %s", dir)
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove released testenv observer root %s: %v", dir, err)
		}
	})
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
	hostIdentity := readLifecycleProcess(cmd.Process.Pid)
	var processes []testenv.ObservedProcess
	var instances []observedTestenv
	t.Cleanup(func() {
		if settled {
			return
		}
		select {
		case <-host.done:
		default:
			descendants, err := testenvDescendants(hostIdentity)
			if err != nil {
				t.Errorf("snapshot testenv descendants before fallback: %v", err)
			}
			processes = append(processes, descendants...)
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("kill testenv host: %v", err)
			}
			select {
			case <-host.done:
			case <-time.After(3 * time.Second):
				t.Error("testenv observer could not reap its test host")
			}
		}
		seen := make(map[testenv.ObservedProcess]bool)
		for _, process := range processes {
			if seen[process] {
				continue
			}
			seen[process] = true
			intervened, err := signalTestenvFallback(process)
			if err != nil {
				t.Error(err)
			}
			if intervened {
				t.Errorf("testenv observer had to intervene after leak: pid=%d pgid=%d", process.PID, process.Group)
			}
		}
		cleanupContext := context.WithoutCancel(t.Context())
		var releaseErr error
		if !waitForFixtureCleanup(func() bool {
			releaseErr = testenvReleaseError(cleanupContext, host, processes, instances)
			return releaseErr == nil
		}, 3*time.Second) {
			t.Errorf("testenv observer cleanup unconfirmed: %v", releaseErr)
		}
	})
	go func() {
		defer close(host.done)
		host.err = cmd.Wait()
	}()
	require.Equal(t, os.Getpid(), hostIdentity.parent)
	require.Equal(t, cmd.Process.Pid, hostIdentity.group)
	require.NotEmpty(t, hostIdentity.birth)
	require.NotEmpty(t, hostIdentity.entry)

	names := []string{"host"}
	if mode == "concurrent" {
		names = []string{"left", "right"}
	}
	for _, name := range names {
		var record observedTestenv
		path := filepath.Join(dir, name+".json")
		require.Eventually(t, func() bool {
			data, err := os.ReadFile(path)
			return err == nil && json.Unmarshal(data, &record) == nil
		}, 18*time.Second, 30*time.Millisecond, "no resource record: %s", path)
		relative, err := filepath.Rel(temp, record.Root)
		require.NoError(t, err)
		require.True(t, filepath.IsLocal(relative) && relative != "." && filepath.Clean(record.Root) == record.Root)
		for _, lock := range record.Locks {
			relative, err := filepath.Rel(record.Root, lock)
			require.NoError(t, err)
			require.True(t, filepath.IsLocal(relative) && relative != "." && filepath.Clean(lock) == lock)
		}
		instances = append(instances, record)
	}

	processes, err = testenvDescendants(hostIdentity)
	require.NoError(t, err)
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
	var releaseErr error
	released := waitForFixtureCleanup(func() bool {
		releaseErr = testenvReleaseError(t.Context(), host, processes, instances)
		return releaseErr == nil
	}, 40*time.Second)
	require.True(t, released, "testenv teardown did not settle: %v", releaseErr)
	for _, instance := range instances {
		if mode == "kill" {
			require.NoError(t, os.RemoveAll(instance.Root))
		}
		require.NoDirExists(t, instance.Root)
	}
	settled = true
	t.Logf("observer mode=%s: process groups, locks, listeners and roots released after %s", mode, time.Since(releasedAt))
}

func requireTestenvOwnership(t *testing.T, host int, instance observedTestenv, processes []testenv.ObservedProcess) {
	t.Helper()
	byPID := make(map[int]testenv.ObservedProcess, len(processes))
	for _, process := range processes {
		byPID[process.PID] = process
	}
	for _, child := range []childproc.Identity{instance.Mass, instance.Supervisor} {
		require.Positive(t, child.PID)
		process := byPID[child.PID]
		require.Equal(t, host, process.Parent)
		require.Equal(t, child.PGID, process.Group)
		require.NotEmpty(t, child.ProcessStart)
		require.NotEmpty(t, process.Birth)
		require.NotEmpty(t, process.Entry)
	}
	if instance.CorePID != 0 {
		core := byPID[instance.CorePID]
		require.Equal(t, instance.Supervisor.PID, core.Parent)
		require.Equal(t, core.PID, core.Group)
		require.NotEmpty(t, core.Birth)
		require.NotEmpty(t, core.Entry)
	}
	require.Condition(t, func() bool {
		for _, process := range processes {
			if process.Parent == instance.Supervisor.PID && process.PID != instance.CorePID && process.Birth != "" && process.Entry != "" {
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

func testenvDescendants(host lifecycleProcess) ([]testenv.ObservedProcess, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	table, err := testenv.ObserveProcesses(ctx)
	if err != nil {
		return nil, err
	}
	children := make(map[int][]testenv.ObservedProcess)
	confirmed := false
	for _, process := range table {
		if process.PID == host.pid && process.Parent == host.parent && process.Group == host.group &&
			host.birth != "" && host.entry != "" && process.Birth == host.birth && process.Entry == host.entry {
			confirmed = true
		}
		children[process.Parent] = append(children[process.Parent], process)
	}
	if !confirmed {
		return nil, fmt.Errorf("cannot confirm testenv host identity for descendant snapshot: pid=%d", host.pid)
	}
	var out []testenv.ObservedProcess
	queue := []int{host.pid}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		for _, process := range children[current] {
			out = append(out, process)
			queue = append(queue, process.PID)
		}
	}
	return out, nil
}

func signalTestenvFallback(process testenv.ObservedProcess) (bool, error) {
	if process.PID <= 1 || process.Group <= 1 {
		return false, errors.New("refusing fallback without a valid testenv PID and PGID")
	}
	if errors.Is(syscall.Kill(process.PID, 0), syscall.ESRCH) {
		return false, nil
	}
	current := readLifecycleProcess(process.PID)
	if process.Birth == "" || process.Entry == "" || current.birth != process.Birth ||
		current.entry != process.Entry || current.group != process.Group {
		return false, fmt.Errorf("refusing fallback for unconfirmed testenv identity pid=%d pgid=%d", process.PID, process.Group)
	}
	err := syscall.Kill(process.PID, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("testenv fallback pid=%d: %w", process.PID, err)
	}
	return true, nil
}

func testenvReleaseError(ctx context.Context, host *fixtureProcess, processes []testenv.ObservedProcess, instances []observedTestenv) error {
	select {
	case <-host.done:
	default:
		return errors.New("testenv host Wait not confirmed")
	}
	if err := syscall.Kill(-host.cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("testenv host process group %d has not exited", host.cmd.Process.Pid)
	}
	for _, process := range processes {
		if !errors.Is(syscall.Kill(process.PID, 0), syscall.ESRCH) ||
			!errors.Is(syscall.Kill(-process.Group, 0), syscall.ESRCH) {
			return fmt.Errorf("testenv PID %d or group %d has not exited", process.PID, process.Group)
		}
	}
	for _, instance := range instances {
		for _, process := range [][2]int{
			{instance.Mass.PID, instance.Mass.PGID},
			{instance.Supervisor.PID, instance.Supervisor.PGID},
			{instance.CorePID, instance.CorePID},
		} {
			if process[0] > 1 && !errors.Is(syscall.Kill(process[0], 0), syscall.ESRCH) ||
				process[1] > 1 && !errors.Is(syscall.Kill(-process[1], 0), syscall.ESRCH) {
				return fmt.Errorf("reported testenv PID %d or group %d has not exited", process[0], process[1])
			}
		}
		for _, path := range instance.Locks {
			if err := probeTestenvLock(path); err != nil {
				return fmt.Errorf("testenv lock not released: %s: %w", path, err)
			}
		}
		for _, endpoint := range instance.Endpoints {
			address, err := url.Parse(endpoint)
			if err != nil {
				return fmt.Errorf("invalid testenv endpoint: %w", err)
			}
			ip := net.ParseIP(address.Hostname())
			if !ip.IsLoopback() || address.Port() == "" || address.Port() == "0" {
				return fmt.Errorf("refusing non-loopback or unbound testenv release probe: %s", address.Host)
			}
			listener, err := new(net.ListenConfig).Listen(ctx, "tcp", address.Host)
			if err != nil {
				return fmt.Errorf("testenv listener %s not released: %w", address.Host, err)
			}
			if err := listener.Close(); err != nil {
				return fmt.Errorf("close testenv release probe %s: %w", address.Host, err)
			}
		}
	}
	return nil
}

func probeTestenvLock(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("expected a regular lock file")
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) {
		return errors.New("lock file changed during release probe")
	}
	return nil
}

func TestTestenvObserverFallbackVerifiesExitAndResources(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, cmd.Start())
	host := &fixtureProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		defer close(host.done)
		host.err = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-host.done:
		case <-time.After(3 * time.Second):
			t.Error("fallback regression could not reap its child")
		}
	})
	process := observeLifecycleProcess(t, cmd.Process.Pid, os.Getpid(), cmd.Process.Pid, "/bin/sleep")
	confirmed := testenv.ObservedProcess{PID: process.pid, Parent: process.parent, Group: process.group, Birth: process.birth, Entry: process.entry}
	unknown := confirmed
	unknown.Birth = ""
	intervened, err := signalTestenvFallback(unknown)
	require.ErrorContains(t, err, "unconfirmed testenv identity")
	require.False(t, intervened)
	require.NoError(t, syscall.Kill(process.pid, 0))
	require.ErrorContains(t, testenvReleaseError(t.Context(), host, nil, nil), "Wait not confirmed")

	lockPath := filepath.Join(dir, "owner.lock")
	lock, err := childproc.LockFile(lockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	instances := []observedTestenv{{Root: dir, Locks: []string{lockPath}, Endpoints: []string{"http://" + listener.Addr().String()}}}
	intervened, err = signalTestenvFallback(confirmed)
	require.NoError(t, err)
	require.True(t, intervened)
	select {
	case <-host.done:
	case <-time.After(3 * time.Second):
		t.Fatal("testenv child Wait exceeded fallback deadline")
	}
	var exit *exec.ExitError
	require.ErrorAs(t, host.err, &exit)
	require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
	require.ErrorIs(t, syscall.Kill(process.pid, 0), syscall.ESRCH)
	require.ErrorIs(t, syscall.Kill(-process.group, 0), syscall.ESRCH)
	require.ErrorContains(t, testenvReleaseError(t.Context(), host, []testenv.ObservedProcess{confirmed}, instances), "lock not released")
	require.DirExists(t, dir)
	require.NoError(t, lock.Close())
	require.ErrorContains(t, testenvReleaseError(t.Context(), host, []testenv.ObservedProcess{confirmed}, instances), "listener")
	require.DirExists(t, dir)
	require.NoError(t, listener.Close())
	require.NoError(t, testenvReleaseError(t.Context(), host, []testenv.ObservedProcess{confirmed}, instances))
}
