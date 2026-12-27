package subcommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/internal/childproc"
)

const (
	composeLogRelayArg = "__compose-log-relay"
	composeLogGrace    = 250 * time.Millisecond
)

type composeLogRelay struct {
	*childproc.LogPipe
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func startComposeLogRelay(program string, output io.Writer) (*composeLogRelay, error) {
	stderr, ok := output.(*os.File)
	if !ok {
		return nil, errors.New("Compose log forwarding requires file-backed stderr")
	}
	target, err := duplicateLogTarget(stderr)
	if err != nil {
		return nil, fmt.Errorf("cannot duplicate Compose stderr: %w", err)
	}
	defer target.Close()
	reader, pipe, err := childproc.OpenLogPipe()
	if err != nil {
		return nil, fmt.Errorf("cannot create Compose log pipe: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, program, composeLogRelayArg, strconv.Itoa(os.Getpid()))
	cmd.Stdin, cmd.Stdout = reader, target
	cmd.Env = []string{"GORACE=" + os.Getenv("GORACE")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	_ = reader.Close()
	if err != nil {
		cancel()
		_ = pipe.Close()
		return nil, fmt.Errorf("cannot start Compose log relay: %w", err)
	}
	return &composeLogRelay{LogPipe: pipe, cmd: cmd, cancel: cancel}, nil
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

func (relay *composeLogRelay) close() {
	_ = relay.LogPipe.Close()
	timer := time.AfterFunc(composeLogGrace, relay.cancel)
	_ = relay.cmd.Wait()
	timer.Stop()
	relay.cancel()
}

func runComposeLogRelay(parentArg string) int {
	parent, err := strconv.Atoi(parentArg)
	if err != nil || parent < 2 || os.Getppid() != parent {
		return 1
	}
	go func() {
		ticker := time.NewTicker(composeLogGrace)
		defer ticker.Stop()
		for range ticker.C {
			if os.Getppid() != parent {
				os.Exit(1)
			}
		}
	}()
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		return 1
	}
	return 0
}

type reportedComposeError struct{ error }

func (err reportedComposeError) Unwrap() error { return err.error }
