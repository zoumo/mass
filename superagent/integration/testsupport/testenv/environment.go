package testenv

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/supervisor"
)

type Environment struct {
	test      *testing.T
	Root      string
	Home      string
	Namespace string
	MassData  string
	StateDir  string

	Mass         *childproc.Handle
	Supervisor   *childproc.Handle
	MassEndpoint string
	Endpoint     string

	massToken       string
	managementToken string
	http            *http.Client
}

func New(test *testing.T) *Environment {
	test.Helper()
	root, err := filepath.EvalSymlinks(test.TempDir())
	require.NoError(test, err)
	env := &Environment{
		test: test, Root: root, Home: filepath.Join(root, "home"),
		Namespace: "test-" + strings.ToLower(rand.Text()),
		MassData:  filepath.Join(root, "mass"), StateDir: filepath.Join(root, "deployment"),
		massToken: rand.Text() + rand.Text(), managementToken: rand.Text() + rand.Text(),
		http: &http.Client{Timeout: time.Second, Transport: &http.Transport{}},
	}
	require.NoError(test, os.Mkdir(env.Home, 0o700))
	test.Cleanup(env.http.CloseIdleConnections)
	test.Cleanup(env.checkReleased)
	return env
}

func ProcessEnv(home, temp string) []string {
	env := []string{
		"HOME=" + home, "PATH=" + home, "TMPDIR=" + temp,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "CODEX_HOME=" + filepath.Join(home, ".codex"),
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"), corefixture.RaceEnv(),
		"OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none",
	}
	if limit := os.Getenv("GOMAXPROCS"); limit != "" {
		env = append(env, "GOMAXPROCS="+limit)
	}
	return env
}

func (env *Environment) StartMASS(ctx context.Context) error {
	if env.Mass != nil {
		return errors.New("testenv MASS already started")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	tokenPath := filepath.Join(env.Root, "mass.token")
	if err := os.WriteFile(tokenPath, []byte(env.massToken), 0o600); err != nil {
		return err
	}
	env.Mass, err = env.start(ctx, "mass", self, MassChildArg, strconv.Itoa(os.Getpid()), env.MassData, tokenPath)
	if err != nil {
		return err
	}
	var frame struct {
		URL string `json:"url"`
	}
	if err := readStartup(ctx, env.Mass, &frame); err != nil {
		return err
	}
	if frame.URL == "" {
		return errors.New("testenv MASS did not publish its endpoint")
	}
	env.MassEndpoint = frame.URL
	rpc, err := env.NewRPC()
	if err != nil {
		return err
	}
	defer rpc.Close()
	return rpc.Initialize(ctx, nil, nil)
}

func (env *Environment) NewRPC() (*client.Client, error) {
	return client.New(env.MassEndpoint, env.massToken, client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 8,
	})
}

func (env *Environment) StartSupervisor(ctx context.Context, coreConfig string) error {
	if env.MassEndpoint == "" || env.Supervisor != nil {
		return errors.New("testenv requires one running MASS and one new Supervisor")
	}
	binary := corefixture.PrebuiltCore(env.test)
	configPath, tokenPath := filepath.Join(env.Root, "core.yaml"), filepath.Join(env.Root, "management.token")
	config := fmt.Sprintf("dataDir: ./deployment/core\nmassd:\n  endpoint: %q\n  tokenFile: ./mass.token\n", env.MassEndpoint)
	if err := os.WriteFile(configPath, []byte(config+coreConfig), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(tokenPath, []byte(env.managementToken), 0o600); err != nil {
		return err
	}
	var err error
	env.Supervisor, err = env.start(ctx, "supervisor", binary,
		"serve", "--core-config", configPath, "--state-dir", env.StateDir, "--token-file", tokenPath,
		"--listen", "127.0.0.1:0", "--parent-pid", strconv.Itoa(os.Getpid()), "--startup-timeout", "8s")
	if err != nil {
		return err
	}
	var frame struct {
		Status   string `json:"status"`
		Endpoint string `json:"endpoint"`
	}
	if err := readStartup(ctx, env.Supervisor, &frame); err != nil {
		return err
	}
	if frame.Status != "listening" || frame.Endpoint == "" {
		return errors.New("testenv Supervisor did not publish its management endpoint")
	}
	env.Endpoint = frame.Endpoint
	return nil
}

func (env *Environment) Status(ctx context.Context) (supervisor.Status, error) {
	var status supervisor.Status
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, env.Endpoint+supervisor.APIPrefix+"/status", http.NoBody)
	if err != nil {
		return status, err
	}
	request.Header.Set("Authorization", "Bearer "+env.managementToken)
	response, err := env.http.Do(request)
	if err != nil {
		return status, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return status, fmt.Errorf("testenv Supervisor status: HTTP %d", response.StatusCode)
	}
	err = json.NewDecoder(response.Body).Decode(&status)
	return status, err
}

func (env *Environment) AwaitCore(ctx context.Context, state string) (supervisor.Status, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var last supervisor.Status
	for {
		status, err := env.Status(ctx)
		if err == nil {
			last = status
			if status.Core.State == state {
				return status, nil
			}
			if status.Core.State == "blocked" && state == "ready" {
				return status, fmt.Errorf("testenv Core blocked: %s", status.Core.Reason)
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("testenv Core did not reach %s (last state %q): %w", state, last.Core.State, context.Cause(ctx))
		case <-env.Supervisor.Done():
			return last, errors.New("testenv Supervisor exited before Core reached " + state)
		case <-ticker.C:
		}
	}
}

func (env *Environment) start(ctx context.Context, name, program string, args ...string) (*childproc.Handle, error) {
	handle, err := childproc.Start(ctx, childproc.Spec{
		Program: program, Args: args, Dir: env.Root, Env: ProcessEnv(env.Home, env.Root),
		StartupFrame: true, TermGrace: 37 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	env.test.Cleanup(func() { env.stop(context.WithoutCancel(ctx), name, handle) })
	return handle, nil
}

func (env *Environment) StopSupervisor() {
	env.test.Helper()
	require.NotNil(env.test, env.Supervisor)
	env.stop(context.WithoutCancel(env.test.Context()), "supervisor", env.Supervisor)
}

func (env *Environment) stop(ctx context.Context, name string, handle *childproc.Handle) {
	env.test.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	result, err := handle.Stop(ctx)
	if err != nil {
		env.test.Errorf("testenv cleanup: %s PID %d: %v", name, handle.Identity().PID, err)
		return
	}
	if !result.CanReplace() || result.LogErr != nil || result.WaitErr != nil ||
		strings.Contains(result.StderrTail, "DATA RACE") || strings.Contains(result.StdoutTail, "DATA RACE") ||
		strings.Contains(result.StderrTail, env.massToken) || strings.Contains(result.StderrTail, env.managementToken) ||
		strings.Contains(result.StdoutTail, env.massToken) || strings.Contains(result.StdoutTail, env.managementToken) {
		env.test.Errorf("testenv cleanup: %s PID %d: reaped=%t escalated=%t wait=%v cleanup=%v log=%v",
			name, result.PID, result.Reaped, result.Escalated, result.WaitErr, result.CleanupErr, result.LogErr)
	}
}

func (env *Environment) checkReleased() {
	env.test.Helper()
	for _, path := range []string{env.MassLock(), filepath.Join(env.StateDir, ".supervisor.lock"), filepath.Join(env.StateDir, "core", ".core.lock")} {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		lock, err := childproc.LockFile(path)
		if err != nil {
			env.test.Errorf("testenv cleanup: cannot reacquire %s: %v", path, err)
		} else if err := lock.Close(); err != nil {
			env.test.Errorf("testenv cleanup: close %s: %v", path, err)
		}
	}
	for _, endpoint := range []string{env.MassEndpoint, env.Endpoint} {
		if endpoint == "" {
			continue
		}
		address, err := url.Parse(endpoint)
		if err != nil {
			env.test.Errorf("testenv cleanup: parse endpoint: %v", err)
			continue
		}
		listener, err := new(net.ListenConfig).Listen(context.WithoutCancel(env.test.Context()), "tcp", address.Host)
		if err != nil {
			env.test.Errorf("testenv cleanup: cannot rebind %s: %v", address.Host, err)
		} else if err := listener.Close(); err != nil {
			env.test.Errorf("testenv cleanup: close %s: %v", address.Host, err)
		}
	}
}

func readStartup(ctx context.Context, handle *childproc.Handle, frame any) error {
	line, err := handle.Startup(ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(line), frame)
}
