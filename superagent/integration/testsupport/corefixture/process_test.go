package corefixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	fixtureParentMode = "MASS_COREFIXTURE_PARENT_MODE"
	fixtureRescueAddr = "MASS_COREFIXTURE_RESCUE_ADDR"
)

type fixtureIdentity struct {
	PID, ParentPID int
	Endpoint       string
}

func init() {
	addr := os.Getenv(fixtureRescueAddr)
	if addr == "" || len(os.Args) < 3 || os.Args[1] != "core" || os.Args[2] != "serve" {
		return
	}
	if err := serveFixturePeer(addr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func serveFixturePeer(rescueAddr string) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	ctx := context.Background()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	rescue, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp4", rescueAddr)
	if err != nil {
		return err
	}
	defer func() { _ = rescue.Close() }()
	identity := fixtureIdentity{PID: os.Getpid(), ParentPID: os.Getppid(), Endpoint: "http://" + listener.Addr().String()}
	if err := json.NewEncoder(rescue).Encode(identity); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(identity); err != nil {
		return err
	}
	disconnected := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, rescue)
		close(disconnected)
	}()
	select {
	case <-signals:
	case <-disconnected:
	}
	return nil
}

func runFixtureParentProbe(t *testing.T, mode string) {
	t.Helper()
	fixture := New(t)
	executable, err := os.Executable()
	require.NoError(t, err)
	fixture.Executable = executable
	process := fixture.startCore(fixtureRescueAddr + "=" + os.Getenv(fixtureRescueAddr))
	t.Logf("fixture ready pid=%d endpoint=%s", process.Cmd.Process.Pid, process.Endpoint)
	if mode == "timeout" {
		select {}
	}
	var proceed [1]byte
	_, err = io.ReadFull(os.Stdin, proceed[:])
	require.NoError(t, err)
	switch mode {
	case "return", "killed":
	case "fatal":
		t.Fatal("intentional fixture parent failure")
	case "stop":
		process.Stop(t, false)
		_, err := io.ReadFull(os.Stdin, proceed[:])
		require.NoError(t, err)
	default:
		t.Fatalf("unknown fixture parent mode %q", mode)
	}
}

type fixtureParent struct {
	cmd      *exec.Cmd
	control  io.WriteCloser
	logPath  string
	exited   chan struct{}
	waitErr  error
	identity fixtureIdentity
}

func startFixtureParent(t *testing.T, mode string) *fixtureParent {
	t.Helper()
	rescue, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = rescue.Close() }()
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	timeout := "8s"
	if mode == "timeout" {
		timeout = "2s"
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFixtureParentLifetime$", "-test.v", "-test.timeout="+timeout)
	dir := t.TempDir()
	cmd.Env = append(cmd.Environ(), RaceEnv(), fixtureParentMode+"="+mode, fixtureRescueAddr+"="+rescue.Addr().String(), "TMPDIR="+dir)
	logPath := filepath.Join(dir, "parent.log")
	logFile, err := os.Create(logPath)
	require.NoError(t, err)
	defer func() { _ = logFile.Close() }()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	control, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	parent := &fixtureParent{cmd: cmd, control: control, logPath: logPath, exited: make(chan struct{})}
	go func() {
		parent.waitErr = cmd.Wait()
		close(parent.exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-parent.exited
		t.Logf("parent mode=%s pid=%d result=%v:\n%s", mode, cmd.Process.Pid, parent.waitErr, parent.output())
	})
	require.NoError(t, rescue.SetDeadline(time.Now().Add(5*time.Second)))
	conn, err := rescue.AcceptTCP()
	require.NoError(t, err, parent.output())
	t.Cleanup(func() {
		_ = conn.Close()
		if parent.identity.PID > 0 {
			require.Eventually(t, parent.released, 3*time.Second, 25*time.Millisecond, "rescue did not release owned fixture %+v", parent.identity)
		}
	})
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	require.NoError(t, json.NewDecoder(conn).Decode(&parent.identity))
	require.Equal(t, cmd.Process.Pid, parent.identity.ParentPID)
	require.Eventually(t, func() bool {
		return strings.Contains(parent.output(), fmt.Sprintf("fixture ready pid=%d endpoint=%s", parent.identity.PID, parent.identity.Endpoint))
	}, time.Second, 10*time.Millisecond, parent.output())
	require.NoError(t, parent.listenProbe())
	t.Logf("ready: mode=%s fixture=%+v", mode, parent.identity)
	return parent
}

func (parent *fixtureParent) output() string {
	data, _ := os.ReadFile(parent.logPath)
	return string(data)
}

func (parent *fixtureParent) listenProbe() error {
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	conn, err := dialer.DialContext(context.Background(), "tcp4", strings.TrimPrefix(parent.identity.Endpoint, "http://"))
	if err == nil {
		_ = conn.Close()
	}
	return err
}

func (parent *fixtureParent) released() bool {
	return errors.Is(syscall.Kill(parent.identity.PID, 0), syscall.ESRCH) &&
		errors.Is(parent.listenProbe(), syscall.ECONNREFUSED)
}

func (parent *fixtureParent) proceed(t *testing.T) {
	t.Helper()
	_, err := io.WriteString(parent.control, "x")
	require.NoError(t, err)
}

func (parent *fixtureParent) wait(t *testing.T) {
	t.Helper()
	select {
	case <-parent.exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("fixture parent did not exit: %s", parent.output())
	}
}

func TestFixtureParentLifetime(t *testing.T) {
	if mode := os.Getenv(fixtureParentMode); mode != "" {
		runFixtureParentProbe(t, mode)
		return
	}
	for _, mode := range []string{"timeout", "killed", "return", "fatal", "stop", "parallel"} {
		t.Run(mode, func(t *testing.T) {
			parentMode := mode
			var other *fixtureParent
			if mode == "parallel" {
				parentMode = "killed"
				other = startFixtureParent(t, "return")
			}
			parent := startFixtureParent(t, parentMode)
			switch parentMode {
			case "timeout":
				parent.wait(t)
				require.Equal(t, 2, parent.cmd.ProcessState.ExitCode())
				require.Contains(t, parent.output(), "panic: test timed out after 2s")
			case "killed":
				require.NoError(t, parent.cmd.Process.Kill())
				parent.wait(t)
				status := parent.cmd.ProcessState.Sys().(syscall.WaitStatus)
				require.Equal(t, syscall.SIGKILL, status.Signal())
			case "return", "fatal":
				parent.proceed(t)
				parent.wait(t)
				if mode == "fatal" {
					require.Equal(t, 1, parent.cmd.ProcessState.ExitCode())
					require.Contains(t, parent.output(), "intentional fixture parent failure")
				} else {
					require.NoError(t, parent.waitErr)
				}
			case "stop":
				parent.proceed(t)
			}
			if parentMode == "timeout" || parentMode == "killed" {
				require.NotContains(t, parent.output(), "process released pid=")
			}
			if !waitForFixtureRelease(parent) {
				t.Errorf("fixture %+v still exists or listens after %s; pid probe=%v, port probe=%v",
					parent.identity, mode, syscall.Kill(parent.identity.PID, 0), parent.listenProbe())
			} else {
				t.Logf("released: pid=%d endpoint=%s", parent.identity.PID, parent.identity.Endpoint)
			}
			if mode == "stop" {
				parent.proceed(t)
				parent.wait(t)
				require.NoError(t, parent.waitErr)
			}
			if other != nil {
				require.NoError(t, syscall.Kill(other.identity.PID, 0))
				require.NoError(t, other.listenProbe())
				other.proceed(t)
				other.wait(t)
				require.NoError(t, other.waitErr)
				require.Eventually(t, other.released, 3*time.Second, 25*time.Millisecond)
				t.Logf("companion survived peer exit and then released: pid=%d endpoint=%s", other.identity.PID, other.identity.Endpoint)
			}
		})
	}
}

func waitForFixtureRelease(parent *fixtureParent) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if parent.released() {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return parent.released()
}
