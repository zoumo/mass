// Package daemon starts a supplied massd binary for isolated acceptance runs.
package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/zoumo/mass/massd/pkg/jsonrpc"
)

const stopBudget = 10 * time.Second

// Daemon owns one candidate process, its process group, and its loopback listener.
type Daemon struct {
	URL string

	command  *exec.Cmd
	stdout   *os.File
	done     chan struct{}
	waitErr  error
	stopOnce sync.Once
	cleanup  Cleanup
	stopErr  error
}

// Cleanup records observations made after waiting for the candidate to exit.
type Cleanup struct {
	Graceful        bool `json:"graceful"`
	ProcessGone     bool `json:"processGone"`
	GroupGone       bool `json:"groupGone"`
	ListenerChecked bool `json:"listenerChecked"`
	ListenerClosed  bool `json:"listenerClosed"`
}

// Start writes a private configuration and starts executable in dir. The caller
// supplies a fresh directory. A started process is cleaned up on startup error.
func Start(ctx context.Context, executable, dir string, environment []string, config []byte, extraArgs ...string) (*Daemon, error) {
	if !filepath.IsAbs(executable) || !filepath.IsAbs(dir) {
		return nil, errors.New("absolute candidate executable and working directory required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if config == nil {
		config = []byte("{}\n")
	}
	configPath := filepath.Join(dir, "massd.yaml")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		return nil, fmt.Errorf("write private massd config: %w", err)
	}

	args := append(slices.Clone(extraArgs), "--config", configPath, "--data", filepath.Join(dir, "data"), "--listen", "127.0.0.1:0")
	// The readiness context can expire before the caller performs graceful Stop.
	command := exec.CommandContext(context.WithoutCancel(ctx), executable, args...)
	command.Dir, command.Env = dir, append([]string{}, environment...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, childStdout, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	command.Stdout = childStdout
	err = command.Start()
	_ = childStdout.Close()
	if err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("start candidate: %w", err)
	}

	d := &Daemon{command: command, stdout: stdout, done: make(chan struct{})}
	go func() {
		d.waitErr = command.Wait()
		close(d.done)
	}()
	type readyMessage struct {
		URL string `json:"url"`
		err error
	}
	ready := make(chan readyMessage, 1)
	go func() {
		defer stdout.Close()
		var message readyMessage
		message.err = json.NewDecoder(io.LimitReader(stdout, 4096)).Decode(&message)
		ready <- message
		_, _ = io.Copy(io.Discard, stdout)
	}()

	select {
	case message := <-ready:
		if message.err != nil || !validReadyURL(message.URL) {
			err = errors.New("candidate did not publish a valid loopback ready URL")
		} else {
			d.URL = message.URL
			return d, nil
		}
	case <-ctx.Done():
		err = ctx.Err()
	}
	_, stopErr := d.Stop()
	return d, errors.Join(err, stopErr)
}

func validReadyURL(raw string) bool {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "ws" || endpoint.Hostname() != "127.0.0.1" ||
		endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" ||
		endpoint.Fragment != "" || endpoint.EscapedPath() != jsonrpc.WebSocketPath {
		return false
	}
	port, err := strconv.ParseUint(endpoint.Port(), 10, 16)
	return err == nil && port > 0
}

// PID returns the identity of the process started by this acceptance run.
func (d *Daemon) PID() int { return d.command.Process.Pid }

// Stop requests graceful exit, waits, and checks the owned process group and listener.
// It also returns the cleanup evidence after a failed startup.
func (d *Daemon) Stop() (Cleanup, error) {
	d.stopOnce.Do(d.stop)
	return d.cleanup, d.stopErr
}

func (d *Daemon) stop() {
	defer d.stdout.Close()
	pid := d.PID()
	select {
	case <-d.done:
	default:
		if err := d.command.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			d.stopErr = fmt.Errorf("signal candidate: %w", err)
		}
		select {
		case <-d.done:
		case <-time.After(stopBudget):
			d.stopErr = errors.Join(d.stopErr, errors.New("candidate did not stop within the graceful budget"))
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-d.done
		}
	}
	if d.waitErr != nil {
		d.stopErr = errors.Join(d.stopErr, fmt.Errorf("wait for candidate: %w", d.waitErr))
	}
	if !processGone(-pid) {
		d.stopErr = errors.Join(d.stopErr, errors.New("candidate process group required forced cleanup"))
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	d.cleanup.ProcessGone = processGone(pid)
	d.cleanup.GroupGone = waitUntilGone(-pid)
	d.cleanup.Graceful = d.stopErr == nil
	if !d.cleanup.ProcessGone || !d.cleanup.GroupGone {
		d.stopErr = errors.Join(d.stopErr, errors.New("candidate process cleanup unconfirmed"))
	}
	if d.URL != "" {
		endpoint, _ := url.Parse(d.URL)
		dialer := net.Dialer{Timeout: time.Second}
		conn, err := dialer.DialContext(context.Background(), "tcp4", endpoint.Host)
		if conn != nil {
			_ = conn.Close()
		}
		d.cleanup.ListenerChecked = true
		d.cleanup.ListenerClosed = errors.Is(err, syscall.ECONNREFUSED)
		if !d.cleanup.ListenerClosed {
			d.stopErr = errors.Join(d.stopErr, errors.New("candidate listener cleanup unconfirmed"))
		}
	}
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func waitUntilGone(pid int) bool {
	deadline := time.Now().Add(time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// ExecutableSHA256 validates an explicit executable path and hashes its bytes.
func ExecutableSHA256(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("absolute candidate path required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", errors.New("candidate must be a regular executable file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
