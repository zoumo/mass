package componentintegration_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
)

func TestOpeningCleanupClaudeInitializeEOF(t *testing.T) {
	dir := t.TempDir()
	peer := filepath.Join(dir, "peer")
	pidFile := filepath.Join(dir, "pid")
	require.NoError(t, os.WriteFile(peer, []byte("#!/bin/sh\n"+syntheticClaudeVersionShell()+"echo $$ > '"+pidFile+"'\nread -r request\nexit 1\n"), 0o700))
	st, err := massdtest.OpenFileStores(filepath.Join(dir, "store"), false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewRegistry(map[string]runtime.Factory{"claude": claude.Factory{RecoveryDir: filepath.Join(dir, "recovery")}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	cleanupOpeningService(t, svc, pidFile)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": peer}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	created, err := svc.CreateSessionWithInput(ctx, resource.SessionCreateInput{
		Metadata:     resource.Metadata{Namespace: "default", Name: "first"},
		Spec:         resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: dir}},
		InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("hello")}},
	})
	require.Error(t, err)
	var nativeFailure *nativeclaude.Error
	require.ErrorAs(t, err, &nativeFailure, "release classification must retain the native failure")
	require.Equal(t, "initialize", nativeFailure.Op)
	require.Empty(t, created.Status.SessionID)
	require.Nil(t, created.InitialInputReceipt)
	t.Logf("opening failure preserved: %v", err)
	pidText, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH }, time.Second, time.Millisecond, "SDK must reap its owned child before reporting release")
	page, err := svc.ListSessions(resource.SessionQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Items)
	_, err = svc.StopRuntime(ctx, "agent")
	require.NoError(t, err, "failed opening must not retain a reservation after SDK startup cleanup")
	require.NoError(t, svc.Shutdown(ctx))
	require.NoError(t, svc.Shutdown(ctx))
}

// Both adapters use the real SDK and a local process boundary, never a model.
func TestOpeningCleanupRuntimeFailures(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		for _, mode := range []string{"eof", "start-failure", "timeout"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				peer, pidFile, ready := filepath.Join(dir, "peer"), filepath.Join(dir, "pid"), filepath.Join(dir, "ready")
				if mode != "start-failure" {
					ending := "exit 1\n"
					if mode == "timeout" {
						ending = "echo ready > '" + ready + "'\nwhile read -r request; do :; done\n"
					}
					require.NoError(t, os.WriteFile(peer, []byte("#!/bin/sh\n"+syntheticClaudeVersionShell()+"echo $$ > '"+pidFile+"'\nread -r request || exit 1\n"+ending), 0o700))
				}
				var factory runtime.Factory = claude.Factory{RecoveryDir: filepath.Join(dir, "recovery")}
				if kind == "codex" {
					factory = codex.Factory{RecoveryDir: filepath.Join(dir, "recovery")}
				}
				driver, err := factory.New("agent", runtime.Config{"launch": map[string]any{"executable": peer}})
				require.NoError(t, err)
				t.Cleanup(func() { checkOpeningPeerReleased(t, pidFile) })
				t.Cleanup(func() {
					cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					require.NoError(t, driver.Stop(cleanup))
				})
				stream, err := driver.Events()
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if mode == "timeout" {
					ctx = deadlineAfterOpeningReady(ctx, ready)
				}
				_, failure := driver.Start(ctx)
				if failure == nil {
					_, failure = driver.OpenSession(ctx, runtime.Address{Namespace: "default", SessionName: "first"}, runtime.SessionSpec{Cwd: dir})
				}
				require.Error(t, failure)
				if kind == "claude" {
					require.ErrorIs(t, failure, runtime.ErrResourcesReleased)
				}
				if mode == "timeout" {
					require.ErrorIs(t, failure, context.DeadlineExceeded)
					_, err = os.Stat(ready)
					require.NoError(t, err, "peer reached initialization before timeout")
				}
				ctx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanupCancel()
				require.NoError(t, driver.Stop(ctx))
				require.NoError(t, driver.Stop(ctx))
				_, err = stream.Next(ctx)
				require.ErrorIs(t, err, io.EOF)
				if mode != "start-failure" {
					text, err := os.ReadFile(pidFile)
					require.NoError(t, err)
					pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
					require.NoError(t, err)
					require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH }, time.Second, time.Millisecond)
				}
			})
		}
	}
}

// openingDeadline gives the SDK one context across process launch and
// initialization. Its own Done channel propagates the readiness-triggered
// deadline to contexts derived by the SDK.
type openingDeadline struct {
	context.Context
	done chan struct{}
	err  error
}

func (c *openingDeadline) Done() <-chan struct{} { return c.done }

func (c *openingDeadline) Value(key any) any {
	// Preserve values while deriving the cancellation cause from this context.
	return context.WithoutCancel(c.Context).Value(key)
}

func (c *openingDeadline) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

func deadlineAfterOpeningReady(ctx context.Context, ready string) context.Context {
	deadline := &openingDeadline{Context: ctx, done: make(chan struct{})}
	go func() {
		defer close(deadline.done)
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				deadline.err = ctx.Err()
				return
			case <-poll.C:
				if _, err := os.Stat(ready); err == nil {
					deadline.err = context.DeadlineExceeded
					return
				}
			}
		}
	}()
	return deadline
}

func TestOpeningCleanupConcurrentStopShutdown(t *testing.T) {
	dir := t.TempDir()
	peer, ready, pidFile := filepath.Join(dir, "peer"), filepath.Join(dir, "ready"), filepath.Join(dir, "pid")
	require.NoError(t, os.WriteFile(peer, []byte("#!/bin/sh\n"+syntheticClaudeVersionShell()+"echo $$ > '"+pidFile+"'\nread -r request\necho ready > '"+ready+"'\nwhile read -r request; do :; done\n"), 0o700))
	st, err := massdtest.OpenFileStores(filepath.Join(dir, "store"), false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewRegistry(map[string]runtime.Factory{"claude": claude.Factory{RecoveryDir: filepath.Join(dir, "recovery")}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	cleanupOpeningService(t, svc, pidFile)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": peer}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	opening := make(chan error, 1)
	go func() {
		_, e := svc.CreateSession(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: dir}}})
		opening <- e
	}()
	require.Eventually(t, func() bool { _, e := os.Stat(ready); return e == nil }, 5*time.Second, time.Millisecond)
	stopped, shutdown := make(chan error, 1), make(chan error, 1)
	go func() { _, e := svc.StopRuntime(ctx, "agent"); stopped <- e }()
	go func() { shutdown <- svc.Shutdown(ctx) }()
	require.Error(t, <-opening)
	require.NoError(t, <-stopped)
	require.NoError(t, <-shutdown)
	require.NoError(t, svc.Shutdown(ctx))
	r, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", r.Status.State)
	page, err := svc.ListSessions(resource.SessionQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Items)
	text, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH }, time.Second, time.Millisecond)
}

func cleanupOpeningService(t *testing.T, svc *service.Service, pidFile string) {
	t.Helper()
	// Cleanup runs in reverse order: shutdown, PID readback, then store closure.
	t.Cleanup(func() { checkOpeningPeerReleased(t, pidFile) })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})
}

func checkOpeningPeerReleased(t *testing.T, pidFile string) {
	t.Helper()
	text, err := os.ReadFile(pidFile)
	if os.IsNotExist(err) {
		return // An assertion may fail before a peer is launched.
	}
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH }, time.Second, time.Millisecond, "owned opening peer must be reaped even after an assertion failure")
}
