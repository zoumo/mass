package entrypoints_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

// entrypointDaemon records one process incarnation, including restarts on
// existing data and the intentionally killed process in the crash scenario.
type entrypointDaemon struct {
	cmd            *exec.Cmd
	stderr         lockedBuffer
	url            string
	releaseChecked bool
}

func (s *entrypointSuite) prepareDaemon(config string, timeout time.Duration) {
	t := s.T()
	t.Helper()
	work := t.TempDir()
	t.Cleanup(func() {
		assert.NoError(t, os.RemoveAll(work))
		if _, err := os.Stat(work); assert.ErrorIs(t, err, os.ErrNotExist) {
			t.Logf("daemon work and data directory removed: %s", work)
		}
	})
	s.data = filepath.Join(work, "data")
	s.config = filepath.Join(work, "daemon-config.yaml")
	s.Require().NoError(os.Mkdir(s.data, 0o700))
	s.Require().NoError(os.WriteFile(s.config, []byte(config), 0o600))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	s.daemonCtx = ctx
}

func (s *entrypointSuite) startDaemon(expectedShutdown string, envOverrides ...string) {
	t := s.T()
	t.Helper()
	s.url = ""
	d := &entrypointDaemon{cmd: exec.CommandContext(s.daemonCtx, app, "--config", s.config, "--data", s.data)}
	d.cmd.Dir = filepath.Dir(s.config)
	setIsolatedDaemonEnv(t, d.cmd, envOverrides...)
	d.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	d.cmd.Stderr = &d.stderr
	out, err := d.cmd.StdoutPipe()
	s.Require().NoError(err)
	s.Require().NoError(d.cmd.Start())
	t.Cleanup(func() {
		if d.cmd.ProcessState == nil {
			d.stop(t, expectedShutdown)
		}
		if !d.releaseChecked {
			d.checkReleased(t)
		}
	})
	s.daemon = d
	t.Logf("owned daemon started: pid=%d", d.cmd.Process.Pid)

	var ready struct {
		URL string `json:"url"`
	}
	s.Require().NoError(json.NewDecoder(out).Decode(&ready), d.stderr.String())
	d.url = ready.URL
	s.Require().NotEmpty(d.url, "daemon readiness must include a listener")
	s.url = d.url
	t.Logf("owned daemon ready: pid=%d url=%s", d.cmd.Process.Pid, d.url)
}

func setIsolatedDaemonEnv(t *testing.T, cmd *exec.Cmd, overrides ...string) {
	t.Helper()
	cmd.Env = append(cmd.Environ(), "HOME="+t.TempDir(), "PATH="+t.TempDir())
	cmd.Env = append(cmd.Env, overrides...)
}

func TestEntrypointDaemonIsolatesAmbientEnvironment(t *testing.T) {
	for _, backend := range []string{"sqlite", "file"} {
		t.Run(backend, func(t *testing.T) {
			home, executableDir := t.TempDir(), t.TempDir()
			codexLog := installVersionCLI(t, executableDir, "codex", "codex-cli 99.0.0", "")
			claudeLog := installVersionCLI(t, executableDir, "claude", "99.0.0 (Claude Code)", "")
			t.Setenv("HOME", home)
			t.Setenv("PATH", executableDir)
			t.Cleanup(func() {
				assert.NoFileExists(t, codexLog)
				assert.NoFileExists(t, claudeLog)
			})
			s := &entrypointSuite{backend: backend}
			s.SetT(t)
			s.SetupTest()
			assert.False(t, slices.Contains(s.daemon.cmd.Environ(), "HOME="+home), "daemon HOME must not come from its parent")
			client := fixture.NewRPCClient(t, s.url, "")
			var runtimes resource.RuntimePage
			s.Require().NoError(client.ListRuntimes(fixture.Context(t), resource.RuntimeQuery{}, &runtimes))
			assert.Empty(t, runtimes.Items)
		})
	}
}

func (d *entrypointDaemon) stop(t *testing.T, expectedShutdown string) bool {
	t.Helper()
	signalErr := d.cmd.Process.Signal(syscall.SIGTERM)
	if signalErr != nil {
		t.Errorf("signal owned daemon: %v", signalErr)
	}
	done := make(chan error, 1)
	go func() { done <- d.cmd.Wait() }()
	select {
	case err := <-done:
		if expectedShutdown == "" {
			if err != nil {
				t.Errorf("wait for owned daemon: %v\n%s", err, d.stderr.String())
			}
			return err == nil && signalErr == nil
		}
		if err == nil {
			t.Error("fault-injected native observation failure must remain visible on shutdown")
		}
		return assert.Contains(t, d.stderr.String(), expectedShutdown) && err != nil && signalErr == nil
	case <-time.After(15 * time.Second):
		_ = syscall.Kill(-d.cmd.Process.Pid, syscall.SIGKILL)
		<-done
		t.Error("daemon failed graceful release", d.stderr.String())
		return false
	}
}

func (d *entrypointDaemon) checkReleased(t *testing.T) bool {
	t.Helper()
	d.releaseChecked = true
	pid := d.cmd.Process.Pid
	processErr := syscall.Kill(pid, 0)
	processGone := errors.Is(processErr, syscall.ESRCH)
	if !processGone {
		t.Errorf("owned daemon %d still present or inaccessible: %v", pid, processErr)
	}
	groupExited := func() bool { return errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) }
	// After an intentional daemon crash, the peer can still be exiting when
	// Wait returns for the daemon. Allow it to finish after the pipe closes.
	groupGone := groupExited() || assert.Eventually(t, groupExited, time.Second, 10*time.Millisecond, "owned daemon process group has exited")
	if !groupGone {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		assert.Eventually(t, groupExited, time.Second, 10*time.Millisecond, "forced process group cleanup")
	}

	listenerClosed := true
	if d.url != "" {
		endpoint, err := url.Parse(d.url)
		if err != nil {
			t.Errorf("parse owned listener URL: %v", err)
			return false
		}
		dialer := net.Dialer{Timeout: time.Second}
		conn, err := dialer.DialContext(context.Background(), "tcp", endpoint.Host)
		if conn != nil {
			_ = conn.Close()
		}
		listenerClosed = errors.Is(err, syscall.ECONNREFUSED)
		if !listenerClosed {
			t.Errorf("owned listener %s must be released: %v", endpoint.Host, err)
		}
	}
	if processGone && groupGone && listenerClosed {
		t.Logf("owned daemon released: pid=%d url=%q", pid, d.url)
		return true
	}
	return false
}
