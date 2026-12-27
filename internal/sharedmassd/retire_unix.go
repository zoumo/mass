//go:build darwin || linux

package sharedmassd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const (
	retirementDir        = ".q"
	publicRetirementSlot = "p"
)

type socketRetirement struct {
	run, stage *os.File
}

func (paths layout) openSocketRetirement(create bool) (_ *socketRetirement, err error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	run, err := os.OpenFile(paths.run, flags, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = run.Close()
		}
	}()
	info, err := run.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkPrivate(info, os.ModeDir|0o700); err != nil {
		return nil, err
	}
	runFD := int(run.Fd())
	if create {
		if err := unix.Mkdirat(runFD, retirementDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	fd, err := unix.Openat(runFD, retirementDir, flags, 0)
	if err != nil {
		return nil, err
	}
	stage := os.NewFile(uintptr(fd), filepath.Join(paths.run, retirementDir))
	info, err = stage.Stat()
	if err == nil {
		err = checkPrivate(info, os.ModeDir|0o700)
	}
	if err != nil {
		_ = stage.Close()
		return nil, err
	}
	return &socketRetirement{run: run, stage: stage}, nil
}

func (r *socketRetirement) close() {
	_ = r.stage.Close()
	_ = r.run.Close()
}

func (r *socketRetirement) inspect(slot string) (unix.Stat_t, error) {
	var info unix.Stat_t
	err := unix.Fstatat(int(r.stage.Fd()), slot, &info, unix.AT_SYMLINK_NOFOLLOW)
	return info, err
}

func (r *socketRetirement) restore(name, slot string, cause error) error {
	if err := renameSocketExclusive(int(r.stage.Fd()), slot, int(r.run.Fd()), name); err != nil {
		return errors.Join(cause, fmt.Errorf("shared massd could not restore %s; inspect %s: %w",
			name, filepath.Join(r.stage.Name(), slot), err))
	}
	return cause
}

func (paths layout) retireSocket(path, slot string, record receipt, expected os.FileInfo) error {
	retirement, err := paths.openSocketRetirement(true)
	if err != nil {
		return err
	}
	defer retirement.close()
	current, err := privateInfo(path, os.ModeSocket|0o600)
	if err != nil {
		return err
	}
	if !os.SameFile(expected, current) || changeTimeNS(stat(expected)) != changeTimeNS(stat(current)) {
		return errors.New("shared massd socket changed before retirement")
	}
	if paths.beforeSocketMove != nil {
		paths.beforeSocketMove(path)
	}
	name := filepath.Base(path)
	if err := renameSocketExclusive(int(retirement.run.Fd()), name, int(retirement.stage.Fd()), slot); err != nil {
		return fmt.Errorf("stage shared massd socket %s for retirement: %w", path, err)
	}
	if paths.afterSocketMove != nil {
		paths.afterSocketMove(path)
	}
	return paths.finishSocketRetirement(retirement, name, slot, record, nil)
}

func (paths layout) finishSocketRetirement(r *socketRetirement, name, slot string, record receipt, check func() error) error {
	info, err := r.inspect(slot)
	if err != nil {
		return fmt.Errorf("inspect retired shared massd socket: %w", err)
	}
	if info.Mode != unix.S_IFSOCK|0o600 || info.Uid != uint32(os.Geteuid()) ||
		record.Socket != (fileID{Device: uint64(info.Dev), Inode: info.Ino}) {
		return r.restore(name, slot, errors.New("shared massd socket replaced during retirement"))
	}
	if slot == publicRetirementSlot && record.Anchored {
		if err := paths.checkAnchor(record); err != nil {
			return r.restore(name, slot, err)
		}
	}
	if check != nil {
		if err := check(); err != nil {
			return r.restore(name, slot, err)
		}
	}
	return unix.Unlinkat(int(r.stage.Fd()), slot, 0)
}

func (paths layout) resumeSocketRetirement(ctx context.Context, version string) error {
	retirement, err := paths.openSocketRetirement(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer retirement.close()
	_, err = retirement.inspect(publicRetirementSlot)
	publicPending := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	record, err := paths.readRecord()
	if err != nil {
		if !publicPending && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	anchor := filepath.Base(paths.anchor(record.Instance))
	_, err = retirement.inspect(anchor)
	anchorPending := record.Anchored && err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !publicPending && !anchorPending {
		return nil
	}
	if err := paths.checkRecordData(record); err != nil {
		return err
	}
	if _, err := paths.readToken(); err != nil {
		return err
	}
	if publicPending {
		if record.Version != version {
			return errors.New("shared massd executable version conflict; retirement is still pending")
		}
		name := filepath.Base(paths.socket)
		if !record.Anchored {
			return retirement.restore(name, publicRetirementSlot, errors.New("cannot verify interrupted retirement of an unanchored shared massd socket"))
		}
		if err := paths.finishSocketRetirement(retirement, name, publicRetirementSlot, record, func() error {
			return verifyNotListening(ctx, filepath.Join(retirement.stage.Name(), publicRetirementSlot))
		}); err != nil {
			return err
		}
	}
	if anchorPending {
		return paths.finishSocketRetirement(retirement, anchor, anchor, record, nil)
	}
	return nil
}
