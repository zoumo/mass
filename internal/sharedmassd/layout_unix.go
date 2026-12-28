//go:build darwin || linux

package sharedmassd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/massd/pkg/transport/unixsocket"
)

const (
	dataMarker = ".shared-massd"
	dataFormat = "massd/shared-data/1\n"
)

type layout struct {
	home, root, run, data, socket, lock, token, receipt, log string
	beforeSocketMove, afterSocketMove                        func(string)
}

func userLayout() (layout, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return layout{}, err
	}
	root := filepath.Join(home, ".massd")
	run := filepath.Join(root, "run")
	paths := layout{
		home: home, root: root, run: run, data: filepath.Join(root, "data"),
		socket: filepath.Join(run, "massd.sock"), lock: filepath.Join(run, "owner.lock"),
		token: filepath.Join(run, "token"), receipt: filepath.Join(run, "instance.json"),
		log: filepath.Join(run, "massd.log"),
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) != home || home == "/" {
		return layout{}, errors.New("shared massd requires a clean absolute HOME directory")
	}
	if err := unixsocket.ValidatePath(paths.socket); err != nil {
		return layout{}, err
	}
	for dir := home; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return layout{}, err
		}
		uid := stat(info).Uid
		if !info.IsDir() || (uid != 0 && uid != uint32(os.Geteuid())) ||
			(dir == home && uid != uint32(os.Geteuid())) ||
			(info.Mode().Perm()&0o022 != 0 && (dir == home || info.Mode()&os.ModeSticky == 0)) {
			return layout{}, fmt.Errorf("untrusted shared massd directory: %s", dir)
		}
		if dir == "/" {
			break
		}
	}
	return paths, nil
}

func (paths layout) check() error {
	for _, dir := range [...]string{paths.root, paths.run} {
		if _, err := privateInfo(dir, os.ModeDir|0o700); err != nil {
			return err
		}
	}
	_, err := paths.dataIdentity()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (paths layout) prepare() error {
	for _, dir := range [...]string{paths.root, paths.run} {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if _, err := privateInfo(dir, os.ModeDir|0o700); err != nil {
			return err
		}
		if dir == paths.root {
			if _, err := paths.dataIdentity(); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	for _, file := range [...]string{paths.lock, paths.token, paths.receipt, paths.log} {
		if _, err := privateInfo(file, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (paths layout) dataIdentity() (fileID, error) {
	info, err := privateInfo(paths.data, os.ModeDir|0o700)
	if err != nil {
		return fileID{}, err
	}
	marker, err := readPrivate(filepath.Join(paths.data, dataMarker), 128)
	if err != nil || string(marker) != dataFormat {
		return fileID{}, fmt.Errorf("unrecognized shared massd data directory %s; leave existing data untouched", paths.data)
	}
	return identity(info), nil
}

func (paths layout) prepareData() error {
	if _, err := paths.dataIdentity(); errors.Is(err, os.ErrNotExist) {
		stage, err := os.MkdirTemp(paths.root, ".data-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		if err := os.WriteFile(filepath.Join(stage, dataMarker), []byte(dataFormat), 0o600); err != nil {
			return err
		}
		if _, err := os.Lstat(paths.data); !errors.Is(err, os.ErrNotExist) {
			return errors.New("shared massd data path appeared during initialization")
		}
		return os.Rename(stage, paths.data)
	} else if err != nil {
		return err
	}
	return filepath.WalkDir(paths.data, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if stat(info).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o022 != 0 ||
			(!info.IsDir() && (!info.Mode().IsRegular() || stat(info).Nlink != 1)) {
			return fmt.Errorf("untrusted shared massd data entry: %s", path)
		}
		return nil
	})
}

type fileID struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func stat(info os.FileInfo) *syscall.Stat_t { return info.Sys().(*syscall.Stat_t) }

func identity(info os.FileInfo) fileID {
	sys := stat(info)
	return newFileID(sys.Dev, sys.Ino)
}

func newFileID[Device ~int32 | ~uint32 | ~uint64](device Device, inode uint64) fileID {
	return fileID{Device: uint64(device), Inode: inode}
}

func privateInfo(path string, mode fs.FileMode) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := checkPrivate(info, mode); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return info, nil
}

func checkPrivate(info os.FileInfo, mode fs.FileMode) error {
	if info.Mode() != mode || stat(info).Uid != uint32(os.Geteuid()) ||
		(mode.IsRegular() && stat(info).Nlink != 1) {
		return fmt.Errorf("expected a user-owned %s file type and permissions", mode)
	}
	return nil
}

func openPrivate(path string, flags int) (*os.File, error) {
	if _, err := privateInfo(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	opened, err := file.Stat()
	if err == nil {
		var current os.FileInfo
		current, err = privateInfo(path, 0o600)
		if err == nil && !os.SameFile(opened, current) {
			err = fmt.Errorf("shared massd file was replaced: %s", path)
		}
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func readPrivate(path string, limit int64) ([]byte, error) {
	file, err := openPrivate(path, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("oversized shared massd file: %s", path)
	}
	return data, err
}

func (paths layout) readToken() (string, error) {
	raw, err := readPrivate(paths.token, 256)
	if err != nil {
		return "", err
	}
	token := strings.TrimSuffix(string(raw), "\n")
	if !validHex(token, 64) {
		return "", fmt.Errorf("invalid shared massd token file: %s", paths.token)
	}
	return token, nil
}

func (paths layout) prepareToken() error {
	if _, err := paths.readToken(); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writePrivate(paths.token, []byte(randomHex()+"\n"))
}

func writePrivate(path string, contents []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".massd-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(contents)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func tryLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}
