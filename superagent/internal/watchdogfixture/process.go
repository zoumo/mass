package watchdogfixture

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type Process struct {
	StdoutPath string
	StderrPath string
	cmd        *exec.Cmd
	done       chan struct{}
	waitErr    error // Published by closing done.
}

func StartProcess(t *testing.T, cmd *exec.Cmd) *Process {
	t.Helper()
	dir := t.TempDir()
	stdout, err := os.Create(filepath.Join(dir, "stdout"))
	require.NoError(t, err)
	defer stdout.Close()
	stderr, err := os.Create(filepath.Join(dir, "stderr"))
	require.NoError(t, err)
	defer stderr.Close()
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	process := &Process{StdoutPath: stdout.Name(), StderrPath: stderr.Name(), cmd: cmd, done: make(chan struct{})}
	go func() {
		process.waitErr = cmd.Wait()
		close(process.done)
	}()
	t.Cleanup(func() {
		select {
		case <-process.done:
		default:
			if err := process.Stop(t); err != nil {
				t.Error(err)
			}
		}
	})
	return process
}

var errFixtureWait = errors.New("fixture process wait timed out")

func (p *Process) WaitReady(timeout, interval time.Duration, ready func() bool) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return p.startupError(timeout)
		case <-deadline.C:
			return p.startupError(timeout)
		case <-ticker.C:
			if ready() {
				return nil
			}
		}
	}
}

func (p *Process) startupError(timeout time.Duration) error {
	select {
	case <-p.done:
		if p.waitErr != nil {
			return fmt.Errorf("fixture process exited before readiness: %w%s", p.waitErr, p.diagnostics())
		}
		return fmt.Errorf("fixture process exited before readiness: %s%s", p.cmd.ProcessState, p.diagnostics())
	default:
		return fmt.Errorf("fixture startup timed out after %s waiting for readiness%s", timeout, p.diagnostics())
	}
}

func (p *Process) Wait(timeout time.Duration) error {
	select {
	case <-p.done:
		return p.waitErr
	case <-time.After(timeout):
		return errFixtureWait
	}
}

func (p *Process) Stop(t *testing.T) error {
	t.Helper()
	return p.stop(t, 20*time.Second, 5*time.Second)
}

func (p *Process) stop(t *testing.T, termTimeout, killTimeout time.Duration) error {
	t.Helper()
	select {
	case <-p.done:
		if p.waitErr != nil {
			return fmt.Errorf("fixture process already exited before SIGTERM: %w%s", p.waitErr, p.diagnostics())
		}
		return nil
	default:
	}
	pids, err := fixtureProcessTree(p.cmd.Process.Pid)
	if err != nil {
		t.Errorf("cannot identify fixture descendants before SIGTERM: %v%s", err, p.diagnostics())
	}
	defer p.releasePIDs(t, pids)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("cannot send SIGTERM to fixture process: %v%s", err, p.diagnostics())
	}
	err = p.Wait(termTimeout)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errFixtureWait) {
		return fmt.Errorf("fixture process exited after SIGTERM: %w%s", err, p.diagnostics())
	}
	killErr := p.cmd.Process.Kill()
	if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		killErr = fmt.Errorf("send SIGKILL: %w", killErr)
	} else {
		killErr = nil
	}
	waitErr := p.Wait(killTimeout)
	if waitErr != nil {
		waitErr = fmt.Errorf("wait after SIGKILL: %w", waitErr)
	}
	return fmt.Errorf("fixture shutdown timed out after %s waiting for SIGTERM: %w%s",
		termTimeout, errors.Join(err, killErr, waitErr), p.diagnostics())
}

func (p *Process) diagnostics() string {
	return "\nstdout (last 8 KiB):\n" + diagnosticTail(p.StdoutPath) +
		"\nstderr (last 8 KiB):\n" + diagnosticTail(p.StderrPath)
}

func diagnosticTail(path string) string {
	const limit = 8 << 10
	file, err := os.Open(path)
	if err != nil {
		return err.Error()
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err.Error()
	}
	output, err := io.ReadAll(io.NewSectionReader(file, max(0, info.Size()-limit), limit))
	if err != nil {
		return err.Error()
	}
	if len(output) == 0 {
		return "(empty)"
	}
	return string(output)
}

func ParentPID(t *testing.T, pid int) int {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "/bin/ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	require.NoError(t, err)
	parent, err := strconv.Atoi(strings.TrimSpace(string(output)))
	require.NoError(t, err)
	require.Positive(t, parent)
	return parent
}

func fixtureProcessTree(root int) ([]int, error) {
	// Cleanup can inspect descendants after the test context is canceled.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/bin/ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil, err
	}
	children := make(map[int][]int)
	for line := range strings.SplitSeq(string(output), "\n") {
		var pid, parent int
		if _, err := fmt.Sscan(line, &pid, &parent); err == nil && pid > 0 && pid != parent {
			children[parent] = append(children[parent], pid)
		}
	}
	pids := []int{root}
	for i := 0; i < len(pids); i++ {
		pids = append(pids, children[pids[i]]...)
	}
	return pids, nil
}

func (p *Process) releasePIDs(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		if !fixturePIDReleased(pid) {
			t.Errorf("fixture process %d remained during descendant cleanup%s", pid, p.diagnostics())
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	for _, pid := range pids {
		if !fixturePIDReleased(pid) {
			t.Errorf("could not confirm fixture process %d release after SIGKILL%s", pid, p.diagnostics())
		}
	}
}

func AssertReleased(t *testing.T, pids []int, count int) {
	t.Helper()
	require.Len(t, pids, count)
	for _, pid := range pids {
		require.True(t, fixturePIDReleased(pid), "fixture process %d remained", pid)
	}
}

func fixturePIDReleased(pid int) bool {
	deadline := time.Now().Add(2 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}
