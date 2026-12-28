package supervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/zoumo/mass/cmd/superagent/subcommand"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case testenv.MassChildArg:
			if err := testenv.RunMASSChild(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		case "watchdog", "__supervisor-log-relay":
			os.Exit(subcommand.Execute())
		}
	}
	os.Exit(m.Run())
}

type processStartup struct {
	Endpoint string `json:"endpoint"`
	Status   string `json:"status"`
}

type fixtureProcess struct {
	cmd          *exec.Cmd
	stdout, logs string
	done         chan struct{}
	err          error
	supervised   bool
	mass         *supervisorFixture
	dependents   []lifecycleProcess
	ownedProgram string
}

func startFixtureProcess(t *testing.T, command *exec.Cmd, dir string) *fixtureProcess {
	t.Helper()
	output, err := os.CreateTemp(dir, "stdout-")
	require.NoError(t, err)
	defer output.Close()
	logs, err := os.CreateTemp(dir, "stderr-")
	require.NoError(t, err)
	defer logs.Close()
	command.Stdout, command.Stderr = output, logs
	require.NoError(t, command.Start())
	process := &fixtureProcess{cmd: command, stdout: output.Name(), logs: logs.Name(), done: make(chan struct{})}
	go func() {
		defer close(process.done)
		process.err = command.Wait()
	}()
	t.Cleanup(func() {
		select {
		case <-process.done:
		default:
			_ = command.Process.Signal(syscall.SIGTERM)
			select {
			case <-process.done:
			case <-time.After(35 * time.Second):
				_ = command.Process.Kill()
				t.Error("fixture required forced cleanup")
				select {
				case <-process.done:
				case <-time.After(2 * time.Second):
					t.Error("fixture was not reaped")
				}
			}
		}
		process.cleanupObservedDependents(t)
		require.NotContains(t, readFixtureFile(t, process.logs), "DATA RACE")
	})
	return process
}

func startCoreEntrypoint(t *testing.T, binary, mode, dir, config string, environment ...string) *fixtureProcess {
	t.Helper()
	dir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	mass := newSupervisorFixture(t)
	massToken := filepath.Join(mass.dir, "mass.token")
	data := filepath.Join(dir, "core")
	source := filepath.Join(dir, "core.yaml")
	raw := fmt.Sprintf("dataDir: %q\nlisten: 127.0.0.1:0\nexternalURL: http://127.0.0.1:24370\nmassd:\n  endpoint: %q\n  tokenFile: %q\n", data, mass.massEndpoint, massToken)
	args := []string{"core", "serve", "--config", source}
	if mode == "supervised" {
		state := filepath.Join(dir, "deployment")
		raw = strings.Replace(raw, data, filepath.Join(state, "core"), 1)
		args = []string{
			"serve", "--core-config", source, "--state-dir", state, "--listen", "127.0.0.1:0",
			"--token-file", filepath.Join(mass.dir, "management.token"), "--parent-pid", strconv.Itoa(os.Getpid()),
		}
	}
	corefixture.WriteFile(t, source, raw+config)
	command := exec.CommandContext(context.WithoutCancel(t.Context()), binary, args...)
	command.Dir, command.Env = dir, append(testenv.ProcessEnv(dir, dir), environment...)
	if mode == "supervised" {
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	process := startFixtureProcess(t, command, dir)
	process.supervised = mode == "supervised"
	process.mass = mass
	return process
}

func (process *fixtureProcess) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-process.done:
		return process.err
	case <-time.After(30 * time.Second):
		t.Fatalf("Superagent did not exit: %s", readFixtureFile(t, process.logs))
		return nil
	}
}

func (process *fixtureProcess) startup(t *testing.T) processStartup {
	t.Helper()
	return process.awaitStartup(t, 12*time.Second)
}

func (process *fixtureProcess) awaitStartup(t *testing.T, timeout time.Duration) processStartup {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var startup processStartup
		data, _ := os.ReadFile(process.stdout)
		if json.Unmarshal(data, &startup) == nil && (startup.Status == "ready" || (process.supervised && startup.Status == "listening")) {
			if process.supervised {
				process.mass.await(t, startup.Endpoint, "ready", "")
			}
			return startup
		}
		var reason string
		select {
		case <-process.done:
			reason = fmt.Sprintf("Superagent exited before publishing its startup record: %v", process.err)
		case <-deadline.C:
			reason = fmt.Sprintf("Superagent did not publish its startup record within %s", timeout)
		case <-ticker.C:
			continue
		}
		t.Fatalf("%s\nstdout:\n%s\nstderr:\n%s", reason, readFixtureFile(t, process.stdout), readFixtureFile(t, process.logs))
	}
}

func readFixtureFile(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	return string(data)
}

func fixtureHTTPBody(t *testing.T, endpoint string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, http.NoBody)
	require.NoError(t, err)
	httpClient := &http.Client{Timeout: time.Second}
	response, err := httpClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return string(data)
}

func protectManagedFixture(t *testing.T, parent *fixtureProcess, pid, group int) {
	t.Helper()
	actual, err := syscall.Getpgid(pid)
	require.NoError(t, err)
	require.Equal(t, group, actual)
	identity := managedFixtureIdentity(pid)
	require.NotEmpty(t, identity)
	t.Cleanup(func() {
		if !managedSupervisorKilled(parent) || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || identity != managedFixtureIdentity(pid) {
			return
		}
		if actual, err := syscall.Getpgid(pid); err != nil || actual != group {
			return
		}
		if pid == group {
			_ = syscall.Kill(-group, syscall.SIGKILL)
		} else {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		t.Errorf("fixture PID %d still live; sent cleanup SIGKILL", pid)
		require.Eventually(t, func() bool {
			return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		}, 3*time.Second, 20*time.Millisecond, "fixture PID %d did not settle after fallback", pid)
	})
}

func managedFixtureIdentity(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "lstart=", "-o", "command=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func killManagedSupervisor(t *testing.T, process *fixtureProcess) {
	t.Helper()
	require.NoError(t, process.cmd.Process.Kill())
	require.Error(t, process.wait(t))
	require.True(t, managedSupervisorKilled(process))
}

func managedSupervisorKilled(process *fixtureProcess) bool {
	select {
	case <-process.done:
		var exit *exec.ExitError
		return errors.As(process.err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
	default:
		return false
	}
}

func awaitManagedExit(t *testing.T, pids ...int) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, pid := range pids {
			if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				return false
			}
		}
		return true
	}, 8*time.Second, 20*time.Millisecond, "orphaned fixture processes did not exit")
}

func managedLockAvailable(path string) bool {
	lock, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer lock.Close()
	return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

func awaitFixtureFile(ctx context.Context, path string) bool {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}
