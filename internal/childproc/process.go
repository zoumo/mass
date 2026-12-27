package childproc

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const observationInterval = 20 * time.Millisecond

var ErrCleanupUnknown = errors.New("cleanup_unknown")

type Spec struct {
	Program      string
	Args         []string
	Dir          string
	Env          []string
	Input        []byte
	StartupFrame bool
	LogSink      *os.File
	LiveLogs     *LogPipe
	TermGrace    time.Duration
	KillGrace    time.Duration
	LogGrace     time.Duration
}

type StartError struct {
	Stage string
	Err   error
}

func (err *StartError) Error() string { return fmt.Sprintf("child start (%s): %v", err.Stage, err.Err) }
func (err *StartError) Unwrap() error { return err.Err }

type Identity struct {
	Generation   string
	PID          int
	PGID         int
	ProcessStart string
	StartedAt    time.Time
}

type Result struct {
	Identity
	ExitedAt           time.Time
	FinishedAt         time.Time
	Reaped             bool
	ExitCode           int
	Signal             syscall.Signal
	ExpectedStop       bool
	Escalated          bool
	WaitErr            error
	CleanupErr         error
	LogErr             error
	LogWriteFailed     bool
	DroppedLogBytes    uint64
	TruncatedTailBytes uint64
	StdoutTail         string
	StderrTail         string
}

func (result Result) CanReplace() bool {
	return result.Reaped && result.CleanupErr == nil
}

type Handle struct {
	identity Identity
	stop     chan struct{}
	inactive chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	frame    <-chan startupFrame
	result   Result
}

func Start(ctx context.Context, spec Spec) (*Handle, error) {
	if err := ctx.Err(); err != nil {
		if spec.LogSink != nil {
			_ = spec.LogSink.Close()
		}
		return nil, &StartError{Stage: "context", Err: err}
	}
	if spec.TermGrace <= 0 {
		spec.TermGrace = time.Second
	}
	if spec.KillGrace <= 0 {
		spec.KillGrace = 2 * time.Second
	}
	if spec.LogGrace <= 0 {
		spec.LogGrace = 250 * time.Millisecond
	}
	if err := checkObservation(); err != nil {
		if spec.LogSink != nil {
			_ = spec.LogSink.Close()
		}
		return nil, &StartError{Stage: "process observation", Err: err}
	}
	logs, err := openLogs(spec.StartupFrame, spec.LogSink, spec.LiveLogs)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), spec.Program, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = append(make([]string, 0, len(spec.Env)), spec.Env...)
	if len(spec.Input) != 0 {
		cmd.Stdin = bytes.NewReader(slices.Clone(spec.Input))
	}
	cmd.Stdout, cmd.Stderr = logs.writers[0], logs.writers[1]
	cmd.WaitDelay = spec.LogGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	startedAt := time.Now()
	err = cmd.Start()
	logs.closeWriters()
	if err != nil {
		logs.close()
		return nil, &StartError{Stage: "exec", Err: err}
	}
	pid := cmd.Process.Pid
	owner, ownerErr := readProcess(pid)
	handle := &Handle{
		identity: Identity{Generation: rand.Text(), PID: pid, PGID: pid, ProcessStart: owner.start, StartedAt: startedAt},
		stop:     make(chan struct{}), inactive: make(chan struct{}), done: make(chan struct{}), frame: logs.frame,
	}
	logs.start()
	go handle.run(cmd, ownerErr, logs, spec.TermGrace, spec.KillGrace, spec.LogGrace)
	return handle, nil
}

func (handle *Handle) Identity() Identity        { return handle.identity }
func (handle *Handle) Inactive() <-chan struct{} { return handle.inactive }
func (handle *Handle) Done() <-chan struct{}     { return handle.done }

func (handle *Handle) Startup(ctx context.Context) (string, error) {
	if handle.frame == nil {
		return "", errors.New("no startup frame requested")
	}
	select {
	case frame, ok := <-handle.frame:
		if !ok {
			return "", errors.New("startup frame already read")
		}
		return frame.line, frame.err
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
}

func (handle *Handle) Wait(ctx context.Context) (Result, error) {
	select {
	case <-handle.done:
		return handle.result, nil
	default:
	}
	select {
	case <-handle.done:
		return handle.result, nil
	case <-ctx.Done():
		return Result{}, context.Cause(ctx)
	}
}

func (handle *Handle) Stop(ctx context.Context) (Result, error) {
	handle.stopOnce.Do(func() { close(handle.stop) })
	return handle.Wait(ctx)
}

func (handle *Handle) owner() (processInfo, error) {
	owner, err := readProcess(handle.identity.PID)
	if err != nil {
		return processInfo{}, err
	}
	if owner.parent != os.Getpid() || owner.group != handle.identity.PGID || owner.start != handle.identity.ProcessStart {
		return processInfo{}, errors.New("session leader identity changed")
	}
	return owner, nil
}

func (handle *Handle) run(cmd *exec.Cmd, ownerErr error, logs *processLogs, termGrace, killGrace, logGrace time.Duration) {
	result := Result{Identity: handle.identity, ExitCode: -1}
	if ownerErr == nil {
		result.ExpectedStop, result.ExitedAt, ownerErr = handle.observe()
	}
	close(handle.inactive)
	if ownerErr == nil {
		result.Escalated, ownerErr = handle.cleanGroup(termGrace, killGrace)
	}
	if ownerErr != nil {
		result.CleanupErr = unknownCleanup(ownerErr)
	}

	waited := make(chan waitStatus, 1)
	go func() {
		err := cmd.Wait()
		waited <- waitStatus{err: err, state: cmd.ProcessState, at: time.Now()}
	}()
	timer := time.NewTimer(killGrace + logGrace)
	defer timer.Stop()
	select {
	case wait := <-waited:
		result.WaitErr = wait.err
		if result.ExitedAt.IsZero() && wait.state != nil {
			result.ExitedAt = wait.at
		}
		if wait.state != nil {
			result.Reaped = true
			result.ExitCode = wait.state.ExitCode()
			status := wait.state.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				result.Signal = status.Signal()
			}
		} else {
			result.CleanupErr = errors.Join(result.CleanupErr, unknownCleanup(errors.New("leader was not reaped")))
		}
	case <-timer.C:
		result.WaitErr = errors.New("timed out waiting for leader reap")
		result.CleanupErr = errors.Join(result.CleanupErr, unknownCleanup(result.WaitErr))
	}

	if result.CanReplace() {
		if err := handle.verifyGroupGone(killGrace); err != nil {
			result.CleanupErr = unknownCleanup(err)
		}
	}
	logs.finish(logGrace, &result)
	result.FinishedAt = time.Now()
	handle.result = result
	close(handle.done)
}

type waitStatus struct {
	err   error
	state *os.ProcessState
	at    time.Time
}

func (handle *Handle) observe() (bool, time.Time, error) {
	ticker := time.NewTicker(observationInterval)
	defer ticker.Stop()
	for {
		owner, err := handle.owner()
		if err != nil {
			return false, time.Time{}, err
		}
		if owner.exited {
			return false, time.Now(), nil
		}
		select {
		case <-handle.stop:
			owner, err := handle.owner()
			if err == nil && owner.exited {
				return false, time.Now(), nil
			}
			return err == nil, time.Time{}, err
		case <-ticker.C:
		}
	}
}

func (handle *Handle) cleanGroup(termGrace, killGrace time.Duration) (bool, error) {
	idle, err := handle.groupIdle()
	if idle || err != nil {
		return false, err
	}
	if err := handle.signalOwnedGroup(unix.SIGCONT); err != nil {
		return false, fmt.Errorf("SIGCONT: %w", err)
	}
	if err := handle.signalOwnedGroup(unix.SIGTERM); err != nil {
		return false, fmt.Errorf("SIGTERM: %w", err)
	}
	idle, err = waitFor(termGrace, handle.groupIdle)
	if idle || err != nil {
		return false, err
	}
	if err := handle.signalOwnedGroup(unix.SIGKILL); err != nil {
		return true, fmt.Errorf("SIGKILL: %w", err)
	}
	idle, err = waitFor(killGrace, handle.groupIdle)
	if err == nil && !idle {
		err = errors.New("owned group did not become idle after SIGKILL")
	}
	return true, err
}

func (handle *Handle) signalOwnedGroup(signal unix.Signal) error {
	if _, err := handle.owner(); err != nil {
		return err
	}
	err := unix.Kill(-handle.identity.PGID, signal)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if errors.Is(err, unix.EPERM) {
		if idle, observeErr := handle.groupIdle(); observeErr == nil && idle {
			return nil
		}
	}
	return err
}

func (handle *Handle) groupIdle() (bool, error) {
	owner, err := handle.owner()
	if err != nil || !owner.exited {
		return false, err
	}
	return groupIdle(handle.identity.PGID, 0)
}

func (handle *Handle) verifyGroupGone(grace time.Duration) error {
	gone, err := waitFor(grace, func() (bool, error) {
		err := unix.Kill(-handle.identity.PGID, 0)
		if errors.Is(err, unix.ESRCH) {
			return true, nil
		}
		return false, err
	})
	if err == nil && !gone {
		err = errors.New("process group still present after leader reap")
	}
	return err
}

func waitFor(grace time.Duration, check func() (bool, error)) (bool, error) {
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	ticker := time.NewTicker(observationInterval)
	defer ticker.Stop()
	for {
		ok, err := check()
		if ok || err != nil {
			return ok, err
		}
		select {
		case <-deadline.C:
			return check()
		case <-ticker.C:
		}
	}
}

func unknownCleanup(err error) error {
	return fmt.Errorf("%w: %w", ErrCleanupUnknown, err)
}

type processInfo struct {
	parent, group int
	start         string
	exited        bool
}
