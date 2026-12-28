package subcommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/internal/childproc"
)

const (
	supervisorLogRelayArg = "__supervisor-log-relay"
	supervisorLogGrace    = 250 * time.Millisecond
	relaySinkWriteFailed  = 2
	relaySourceReadFailed = 3
)

type supervisorLogRelay struct {
	*childproc.LogPipe
	cmd       *exec.Cmd
	done      chan struct{}
	waitErr   error
	closeOnce sync.Once
	outcome   string
}

func startSupervisorLogRelay(ctx context.Context, program string, output io.Writer) (*supervisorLogRelay, error) {
	stderr, ok := output.(*os.File)
	if !ok {
		return nil, errors.New("supervisor log forwarding requires file-backed stderr")
	}
	target, err := duplicateLogTarget(stderr)
	if err != nil {
		return nil, fmt.Errorf("cannot duplicate Supervisor stderr: %w", err)
	}
	defer target.Close()
	reader, pipe, err := childproc.OpenLogPipe()
	if err != nil {
		return nil, fmt.Errorf("cannot create Supervisor log pipe: %w", err)
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), program, supervisorLogRelayArg, strconv.Itoa(os.Getpid()))
	cmd.Stdin, cmd.Stdout = reader, target
	cmd.Env = []string{"GORACE=" + os.Getenv("GORACE")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	_ = reader.Close()
	if err != nil {
		_ = pipe.Close()
		return nil, fmt.Errorf("cannot start Supervisor log relay: %w", err)
	}
	relay := &supervisorLogRelay{LogPipe: pipe, cmd: cmd, done: make(chan struct{})}
	go func() {
		relay.waitErr = cmd.Wait()
		close(relay.done)
	}()
	return relay, nil
}

func duplicateLogTarget(stderr *os.File) (*os.File, error) {
	raw, err := stderr.SyscallConn()
	if err != nil {
		return nil, err
	}
	var duplicate int
	var dupErr error
	if err := raw.Control(func(fd uintptr) { duplicate, dupErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 3) }); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, dupErr
	}
	return os.NewFile(uintptr(duplicate), stderr.Name()), nil
}

func (relay *supervisorLogRelay) Done() <-chan struct{} { return relay.done }

func (relay *supervisorLogRelay) Close() string {
	relay.closeOnce.Do(func() {
		_ = relay.LogPipe.Close()
		timer := time.NewTimer(supervisorLogGrace)
		defer timer.Stop()
		killed := false
		select {
		case <-relay.done:
		case <-timer.C:
			killed = relay.cmd.Process.Kill() == nil
			<-relay.done
		}
		var exit *exec.ExitError
		switch {
		case relay.waitErr == nil:
			relay.outcome = "drained"
		case !errors.As(relay.waitErr, &exit):
			relay.outcome = "unexpected_exit"
		case killed && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL:
			relay.outcome = "drain_cutoff"
		case exit.ExitCode() == relaySinkWriteFailed:
			relay.outcome = "sink_write_failed"
		case exit.ExitCode() == relaySourceReadFailed:
			relay.outcome = "source_read_failed"
		default:
			relay.outcome = "unexpected_exit"
		}
	})
	return relay.outcome
}

func runSupervisorLogRelay(parentArg string) int {
	parent, err := strconv.Atoi(parentArg)
	if err != nil || parent < 2 || os.Getppid() != parent {
		return 1
	}
	pipeSignals := make(chan os.Signal, 1)
	signal.Notify(pipeSignals, syscall.SIGPIPE)
	defer signal.Stop(pipeSignals)
	go func() {
		ticker := time.NewTicker(supervisorLogGrace)
		defer ticker.Stop()
		for range ticker.C {
			if os.Getppid() != parent {
				os.Exit(1)
			}
		}
	}()
	output := &relayWriter{target: os.Stdout}
	if _, err := io.Copy(output, os.Stdin); err != nil {
		if output.failed {
			return relaySinkWriteFailed
		}
		return relaySourceReadFailed
	}
	return 0
}

type relayWriter struct {
	target io.Writer
	failed bool
}

func (writer *relayWriter) Write(data []byte) (int, error) {
	count, err := writer.target.Write(data)
	writer.failed = err != nil || count != len(data)
	return count, err
}
