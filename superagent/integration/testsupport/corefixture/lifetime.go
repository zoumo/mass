package corefixture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

const (
	coreFixtureExec = "--mass-corefixture-exec"
	coreFixtureReap = "--mass-corefixture-reap"
)

func init() {
	if len(os.Args) < 3 {
		return
	}
	var err error
	switch os.Args[1] {
	case coreFixtureExec:
		err = execOwnedCore()
	case coreFixtureReap:
		err = reapOwnedCore()
	default:
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Core enters a private group, then waits until its reaper has joined before
// serving. The reaper owns a read end whose writer lives only in the test parent.
func startOwnedCore(cmd *exec.Cmd) (func() error, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = readyRead.Close() }()
	defer func() { _ = readyWrite.Close() }()
	parentRead, parentWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = parentRead.Close() }()

	corePath, coreArgs := cmd.Path, cmd.Args
	cmd.Path, cmd.Args = self, append([]string{self, coreFixtureExec, corePath}, coreArgs...)
	cmd.ExtraFiles = []*os.File{readyRead}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	cmd.Path, cmd.Args = corePath, coreArgs
	if err != nil {
		_ = parentWrite.Close()
		return nil, err
	}

	group := cmd.Process.Pid
	reaper := exec.CommandContext(context.Background(), self, coreFixtureReap, strconv.Itoa(group))
	reaper.Env = cmd.Env
	reaper.Stdin, reaper.Stderr = parentRead, os.Stderr
	reaper.ExtraFiles = []*os.File{readyWrite}
	reaper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group}
	if err := reaper.Start(); err != nil {
		_ = readyWrite.Close()
		_ = parentWrite.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("start Core fixture reaper: %w", err)
	}
	return func() error {
		_, _ = parentWrite.Write([]byte{1})
		_ = parentWrite.Close()
		if err := reaper.Wait(); err != nil {
			return fmt.Errorf("wait for Core fixture reaper: %w", err)
		}
		return nil
	}, nil
}

func execOwnedCore() error {
	ready := os.NewFile(3, "core-fixture-ready")
	var started [1]byte
	_, err := ready.Read(started[:])
	_ = ready.Close()
	if err != nil {
		return fmt.Errorf("wait for Core fixture reaper readiness: %w", err)
	}
	return syscall.Exec(os.Args[2], os.Args[3:], os.Environ())
}

func reapOwnedCore() error {
	group, err := strconv.Atoi(os.Args[2])
	if err != nil || group <= 0 || group != syscall.Getpgrp() || group == os.Getpid() {
		return errors.New("fixture reaper is not in the Core process group")
	}
	ready := os.NewFile(3, "core-fixture-ready")
	_, err = ready.Write([]byte{1})
	_ = ready.Close()
	if err != nil {
		return fmt.Errorf("signal Core fixture reaper readiness: %w", err)
	}
	var stopped [1]byte
	if _, err := os.Stdin.Read(stopped[:]); err != nil {
		return syscall.Kill(0, syscall.SIGKILL)
	}
	return nil
}
