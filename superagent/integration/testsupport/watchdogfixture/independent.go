package watchdogfixture

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/transport"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testenv"
	"github.com/zoumo/mass/superagent/watchdog"
)

type EvidenceCore struct {
	Endpoint      string
	EvidenceToken string
	EvidenceFile  string
	OperatorFile  string
	DB            *sql.DB
	Stop          func()
}

func PrivateToken(t *testing.T, dir, name string) (path, token string) {
	t.Helper()
	path = filepath.Join(dir, name)
	token = rand.Text() + rand.Text()
	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
	return path, token
}

func StartEvidenceCore(t *testing.T, massEndpoint, massTokenFile string) EvidenceCore {
	t.Helper()
	root := t.TempDir()
	evidenceFile, evidenceToken := PrivateToken(t, root, "evidence.token")
	source := filepath.Join(root, "core.yaml")
	corefixture.WriteFile(t, source, "dataDir: core\nlisten: 127.0.0.1:0\nexternalURL: http://127.0.0.1:24370\n")
	config, err := coreserver.LoadConfig(source)
	require.NoError(t, err)
	config.WatchdogEvidenceTokenFile = evidenceFile
	config.Massd = &coreserver.MassdConfig{Endpoint: massEndpoint, TokenFile: massTokenFile}
	core, err := coreserver.StartWithContext(t.Context(), config, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- core.Serve() }()
	stop := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, stopCore(ctx, core, done))
	})
	t.Cleanup(stop)
	db, err := sql.Open("sqlite", filepath.Join(config.DataDir, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return EvidenceCore{
		Endpoint: core.Endpoint(), EvidenceToken: evidenceToken, EvidenceFile: evidenceFile,
		OperatorFile: config.AdminTokenPath(), DB: db, Stop: stop,
	}
}

type DedicatedMASS struct {
	Endpoint    string
	TokenFile   string
	Token       string
	Unavailable atomic.Bool
}

func StartDedicatedMASS(t *testing.T, declaration massd.RuntimeDeclaration) *DedicatedMASS {
	t.Helper()
	root := t.TempDir()
	tokenFile, token := PrivateToken(t, root, "mass.token")
	instance, err := massd.Start(t.Context(), massd.Options{
		DataDir: filepath.Join(root, "mass"), Runtimes: []massd.RuntimeDeclaration{declaration},
		Transport: transport.Options{Token: token, WriteTimeout: time.Second},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		require.NoError(t, instance.Shutdown(ctx))
	})
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	fixture := &DedicatedMASS{Endpoint: "ws://" + listener.Addr().String() + rpcwire.WebSocketPath, TokenFile: tokenFile, Token: token}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if fixture.Unavailable.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		instance.Handler().ServeHTTP(w, request)
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		select {
		case err := <-done:
			require.True(t, errors.Is(err, http.ErrServerClosed), "%v", err)
		case <-time.After(2 * time.Second):
			t.Error("MASS fixture HTTP server did not stop")
		}
	})
	return fixture
}

type Component struct {
	Handle       *childproc.Handle
	Endpoint     string
	ControlToken string
	controlFile  string
	binary       string
	root         string
}

func StartIndependent(t *testing.T, dir string, core EvidenceCore, massEndpoint, massTokenFile string, interval time.Duration, runtimeRef ...string) Component {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	controlFile, token := PrivateToken(t, root, "control.token")
	binary := corefixture.PrebuiltCore(t)
	args := []string{
		"watchdog", "serve", "--state-dir", dir, "--core-endpoint", core.Endpoint, "--evidence-token-file", core.EvidenceFile,
		"--massd-endpoint", massEndpoint, "--token-file", controlFile, "--interval", interval.String(),
	}
	if massTokenFile != "" {
		args = append(args, "--massd-token-file", massTokenFile)
	}
	if len(runtimeRef) != 0 {
		args = append(args, "--runtime", runtimeRef[0])
	}
	handle, err := childproc.Start(t.Context(), childproc.Spec{
		Program: binary, Args: args, Dir: root, Env: testenv.ProcessEnv(root, root), StartupFrame: true,
		TermGrace: watchdog.ShutdownTimeout + time.Second, KillGrace: 2 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), watchdog.ShutdownTimeout+5*time.Second)
		defer cancel()
		result, err := handle.Stop(ctx)
		require.NoError(t, err)
		require.True(t, result.CanReplace(), "%+v", result)
		require.False(t, result.Escalated, "%+v", result)
		if result.ExpectedStop {
			require.Zero(t, result.ExitCode, "%+v", result)
		}
	})
	probe, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	frame, err := handle.Startup(probe)
	require.NoError(t, err, "independent Watchdog startup frame")
	var ready watchdog.Ready
	require.NoError(t, json.Unmarshal([]byte(frame), &ready))
	require.Equal(t, "ready", ready.Status)
	require.NotEmpty(t, ready.Endpoint)
	return Component{Handle: handle, Endpoint: ready.Endpoint, ControlToken: token, controlFile: controlFile, binary: binary, root: root}
}

func (component Component) RunOnce(t *testing.T, limits ...time.Duration) watchdog.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	timeout := 5 * time.Second
	if len(limits) != 0 {
		timeout = limits[0]
	}
	command := exec.CommandContext(ctx, component.binary, "watchdog", "run", "--endpoint", component.Endpoint,
		"--token-file", component.controlFile, "--timeout", timeout.String())
	command.Dir, command.Env = component.root, testenv.ProcessEnv(component.root, component.root)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var result watchdog.Result
	require.NoError(t, json.Unmarshal(output, &result), "%s", output)
	return result
}
