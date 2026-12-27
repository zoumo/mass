package childproc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const parentPollInterval = 100 * time.Millisecond

var ErrLockHeld = errors.New("managed instance lock is already owned by another generation")

type Parent struct {
	expected  int
	group     int
	cancel    context.CancelCauseFunc
	lost      chan struct{}
	lostOnce  sync.Once
	lock      *os.File
	onSettled func() error
}

func RunWithParent(ctx context.Context, expected int, grace time.Duration, run func(context.Context, *Parent) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	parent := &Parent{expected: expected, group: os.Getpid(), cancel: cancel, lost: make(chan struct{})}
	if expected < 2 {
		return errors.New("managed entry requires a parent PID greater than one")
	}
	if err := parent.Check(); err != nil {
		return err
	}
	if !parent.ownsGroup() {
		return errors.New("managed entry requires its own process session")
	}
	finished := make(chan struct{})
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		ticker := time.NewTicker(parentPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-finished:
				parent.settleGroup(finished, grace)
				return
			case <-parent.lost:
				parent.settleGroup(finished, grace)
				return
			case <-ticker.C:
				_ = parent.Check()
			}
		}
	}()
	result := run(ctx, parent)
	close(finished)
	<-settled
	if parent.onSettled != nil {
		result = errors.Join(result, parent.onSettled())
	}
	if parent.lock != nil {
		result = errors.Join(result, parent.lock.Close())
	}
	return errors.Join(result, parent.Check())
}

func (parent *Parent) OnSettled(record func() error) {
	parent.onSettled = record
}

func (parent *Parent) Check() error {
	actual := os.Getppid()
	if actual != parent.expected {
		err := fmt.Errorf("managed parent lost: expected PID %d, got %d", parent.expected, actual)
		parent.lostOnce.Do(func() {
			parent.cancel(err)
			close(parent.lost)
		})
		return err
	}
	select {
	case <-parent.lost:
		return errors.New("managed parent was lost")
	default:
		return nil
	}
}

func (parent *Parent) Lock(path string) error {
	if parent.lock != nil || !filepath.IsAbs(path) {
		return errors.New("managed instance needs one absolute lock path")
	}
	if err := parent.Check(); err != nil {
		return err
	}
	lock, err := LockFile(path)
	if err != nil {
		return err
	}
	parent.lock = lock
	return parent.Check()
}

func LockFile(path string) (_ *os.File, result error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open managed instance lock %q: %w", path, err)
	}
	lock := os.NewFile(uintptr(fd), path)
	defer func() {
		if result != nil {
			_ = lock.Close()
		}
	}()
	info, err := lock.Stat()
	if err != nil {
		return nil, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		return nil, fmt.Errorf("managed instance lock %q must be a private regular file owned by the current user without links", path)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %q", ErrLockHeld, path)
		}
		return nil, fmt.Errorf("cannot acquire managed instance lock %q: %w", path, err)
	}
	if current, err := os.Lstat(path); err != nil || !os.SameFile(info, current) {
		return nil, fmt.Errorf("managed instance lock %q changed during acquisition", path)
	}
	return lock, nil
}

func (parent *Parent) Output(writer io.Writer) io.Writer {
	return checkedParentOutput{parent: parent, writer: writer}
}

type checkedParentOutput struct {
	parent *Parent
	writer io.Writer
}

func (output checkedParentOutput) Write(data []byte) (int, error) {
	if err := output.parent.Check(); err != nil {
		return 0, err
	}
	return output.writer.Write(data)
}

func (parent *Parent) ownsGroup() bool {
	session, err := unix.Getsid(0)
	return err == nil && session == parent.group && unix.Getpgrp() == parent.group
}

func (parent *Parent) settleGroup(finished <-chan struct{}, grace time.Duration) {
	ticker := time.NewTicker(observationInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	termSent := false
	for {
		_ = parent.Check()
		select {
		case <-finished:
			finished = nil
		default:
		}
		if finished == nil {
			idle, err := groupIdle(parent.group, parent.group)
			if err == nil && idle {
				return
			}
			if !termSent && parent.ownsGroup() {
				_ = unix.Kill(-parent.group, unix.SIGTERM)
				termSent = true
			}
		}
		select {
		case <-finished:
			finished = nil
		case <-ticker.C:
		case <-deadline.C:
			if parent.ownsGroup() {
				_ = unix.Kill(-parent.group, unix.SIGKILL)
			}
			os.Exit(1)
		}
	}
}
