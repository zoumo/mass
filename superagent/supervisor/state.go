package supervisor

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/zoumo/mass/internal/childproc"
)

const (
	stateFile      = "deployment.json"
	lockFile       = ".supervisor.lock"
	settlementFile = "core-settled.json"
)

var generationPattern = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)

type intent struct {
	DeploymentID   string            `json:"deploymentId"`
	Running        bool              `json:"running"`
	Revision       uint64            `json:"revision"`
	Restarts       map[string]uint64 `json:"restarts"`
	Unsettled      string            `json:"unsettledGeneration,omitempty"`
	CleanupBlocked bool              `json:"cleanupBlocked,omitempty"`
}

type settlement struct {
	Generation string `json:"generation"`
	PID        int    `json:"pid"`
}

func RecordCoreSettlement(dir, generation string) error {
	if !filepath.IsAbs(dir) || !generationPattern.MatchString(generation) {
		return errors.New("invalid Core settlement identity")
	}
	return saveJSON(dir, settlementFile, settlement{Generation: generation, PID: os.Getpid()})
}

func settledGeneration(dir, generation string) bool {
	path := filepath.Join(dir, settlementFile)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1024 || info.Mode().Perm() != 0o600 {
		return false
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return false
	}
	data, err := os.ReadFile(path)
	var record settlement
	return err == nil && json.Unmarshal(data, &record) == nil && record.Generation == generation &&
		record.PID > 1 && errors.Is(syscall.Kill(record.PID, 0), syscall.ESRCH)
}

func openState(dir string, create bool) (_ intent, _ *os.File, result error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return intent{}, nil, errors.New("state-dir must be a clean absolute path")
	}
	parent := filepath.Dir(dir)
	if resolved, err := filepath.EvalSymlinks(parent); err != nil || resolved != parent {
		return intent{}, nil, errors.New("state-dir must have an existing parent without symlink aliases")
	}
	if create {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return intent{}, nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return intent{}, nil, errors.New("state-dir must be a private directory owned by the current user")
	}
	path := filepath.Join(dir, stateFile)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return intent{}, nil, err
	}
	known := false
	for _, entry := range entries {
		if entry.Name() == stateFile {
			known = true
		}
	}
	if !known {
		if !create {
			return intent{}, nil, errors.New("an existing Supervisor deployment is required")
		}
		for _, entry := range entries {
			if entry.Name() != lockFile {
				return intent{}, nil, fmt.Errorf("refusing nonempty unowned deployment directory %q", dir)
			}
		}
	}
	lock, err := childproc.LockFile(filepath.Join(dir, lockFile))
	if err != nil {
		return intent{}, nil, err
	}
	defer func() {
		if result != nil {
			_ = lock.Close()
		}
	}()
	info, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !known && create {
		state := intent{DeploymentID: rand.Text(), Running: true, Revision: 1, Restarts: make(map[string]uint64)}
		return state, lock, saveState(dir, state)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return intent{}, nil, errors.New("invalid deployment intent file")
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return intent{}, nil, errors.New("deployment intent must be owned by the current user without links")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return intent{}, nil, err
	}
	var state intent
	if err := json.Unmarshal(data, &state); err != nil || state.DeploymentID == "" || state.Revision == 0 || state.Restarts == nil ||
		(state.Unsettled != "" && !generationPattern.MatchString(state.Unsettled)) || (state.CleanupBlocked && state.Unsettled == "") {
		return intent{}, nil, errors.New("invalid deployment intent")
	}
	return state, lock, nil
}

func saveState(dir string, state intent) error {
	return saveJSON(dir, stateFile, state)
}

func saveJSON(dir, name string, value any) error {
	temp, err := os.CreateTemp(dir, ".deployment-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	writeErr := json.NewEncoder(temp).Encode(value)
	if err := errors.Join(writeErr, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
