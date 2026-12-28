package supervisor

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"github.com/zoumo/mass/internal/childproc"
)

const (
	stateFile              = "deployment.json"
	lockFile               = ".supervisor.lock"
	initialStateTempPrefix = ".supervisor-init-"
	settlementFile         = "core-settled.json"
	watchdogSettlementFile = "watchdog-settled.json"
	ManagementTokenFile    = "management.token"
)

var generationPattern = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)

type intent struct {
	DeploymentID         string                   `json:"deploymentId"`
	Running              bool                     `json:"running"`
	CoreBootstrapPending bool                     `json:"coreBootstrapPending,omitempty"`
	Revision             uint64                   `json:"revision"`
	Restarts             map[string]uint64        `json:"restarts"`
	Unsettled            string                   `json:"unsettledGeneration,omitempty"`
	CleanupBlocked       bool                     `json:"cleanupBlocked,omitempty"`
	Triggers             map[string]triggerIntent `json:"triggers,omitempty"`
	Watchdog             *componentIntent         `json:"watchdog,omitempty"`
	LogDiagnostics       *logDiagnostics          `json:"logDiagnostics,omitempty"`
}

type TriggerSpec struct {
	Kind string `json:"kind"`
	Seed string `json:"seed"`
}

type triggerIntent struct {
	TriggerSpec
	componentIntent
}

type componentIntent struct {
	Enabled        bool              `json:"enabled"`
	Restarts       map[string]uint64 `json:"restarts,omitempty"`
	Unsettled      string            `json:"unsettledGeneration,omitempty"`
	CleanupBlocked bool              `json:"cleanupBlocked,omitempty"`
}

var triggerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

func ValidTriggerID(id string) bool { return triggerIDPattern.MatchString(id) }

func validTriggerSpec(id string, spec TriggerSpec) bool {
	return ValidTriggerID(id) && (spec.Kind == "dws" || spec.Kind == "github") &&
		filepath.IsAbs(spec.Seed) && filepath.Clean(spec.Seed) == spec.Seed
}

func triggerSettlementFile(id string) string { return "trigger-" + id + "-settled.json" }

func openState(dir string, create bool, inventory map[string]TriggerSpec, watchdog, reserveCoreBootstrap bool) (_ intent, _ *os.File, result error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return intent{}, nil, errors.New("state-dir must be a clean absolute path")
	}
	parent := filepath.Dir(dir)
	if resolved, err := filepath.EvalSymlinks(parent); err != nil || resolved != parent {
		return intent{}, nil, errors.New("state-dir must have an existing parent without symlink aliases")
	}
	if err := CheckStateRoot(dir); err != nil {
		return intent{}, nil, err
	}
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return intent{}, nil, fmt.Errorf("refusing non-directory or aliased deployment path %q", dir)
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
	_, stateErr := readDeploymentIntent(path, create)
	known := stateErr == nil
	if !known && !errors.Is(stateErr, os.ErrNotExist) {
		return intent{}, nil, stateErr
	}
	hasLock := false
	for _, entry := range entries {
		if entry.Name() == lockFile {
			hasLock = true
		}
	}
	if !known {
		if !create {
			return intent{}, nil, errors.New("an existing Supervisor deployment is required")
		}
		for _, entry := range entries {
			if entry.Name() != lockFile && (!hasLock || !validInitialStateTemp(entry.Name())) {
				return intent{}, nil, unownedStateDirectory(dir)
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
	state, err := readDeploymentIntent(path, create)
	if errors.Is(err, os.ErrNotExist) && !known && create {
		state = intent{
			DeploymentID: rand.Text(), Running: !reserveCoreBootstrap, CoreBootstrapPending: reserveCoreBootstrap,
			Revision: 1, Restarts: make(map[string]uint64),
		}
		state, err = withTriggerInventory(dir, state, inventory)
		if err != nil {
			return intent{}, nil, err
		}
		if watchdog {
			state.Watchdog = &componentIntent{Enabled: true}
		}
		temp, err := reserveInitialStateTemp(dir, lock)
		if err != nil {
			return intent{}, nil, err
		}
		return state, lock, publishJSON(dir, stateFile, temp, state)
	}
	if err != nil {
		return intent{}, nil, err
	}
	updated := false
	if watchdog && state.Watchdog == nil {
		if _, err := os.Lstat(filepath.Join(dir, "watchdog")); !errors.Is(err, os.ErrNotExist) {
			return intent{}, nil, errors.New("refusing an existing unowned Watchdog directory")
		}
		state.Watchdog = &componentIntent{Enabled: true}
		updated = true
	}
	if len(inventory) != 0 {
		next, err := withTriggerInventory(dir, state, inventory)
		if err != nil {
			return intent{}, nil, err
		}
		updated = updated || len(state.Triggers) == 0
		state = next
	}
	if updated {
		state.Revision++
		if err := saveState(dir, state); err != nil {
			return intent{}, nil, err
		}
	}
	return state, lock, nil
}

func readDeploymentIntent(path string, create bool) (intent, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return intent{}, fmt.Errorf("open deployment intent: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return intent{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return intent{}, errors.New("invalid deployment intent file")
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return intent{}, errors.New("deployment intent must be owned by the current user without links")
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return intent{}, err
	}
	var state intent
	if err := json.Unmarshal(data, &state); err != nil || state.DeploymentID == "" || state.Revision == 0 || state.Restarts == nil ||
		(state.Unsettled != "" && !generationPattern.MatchString(state.Unsettled)) || (state.CleanupBlocked && state.Unsettled == "") {
		return intent{}, errors.New("invalid deployment intent")
	}
	if state.CoreBootstrapPending {
		if state.Running || state.Unsettled != "" || len(state.Restarts) != 0 {
			return intent{}, errors.New("invalid deployment intent during Core bootstrap")
		}
		if !create {
			return intent{}, errors.New("resume incomplete Core bootstrap before offline configuration")
		}
	}
	if len(state.Triggers) > 16 {
		return intent{}, errors.New("invalid Trigger inventory size")
	}
	for id, trigger := range state.Triggers {
		if !validTriggerSpec(id, trigger.TriggerSpec) || !trigger.componentIntent.valid() ||
			state.CoreBootstrapPending && trigger.Unsettled != "" {
			return intent{}, errors.New("invalid Trigger intent")
		}
	}
	if state.Watchdog != nil && (!state.Watchdog.valid() || state.CoreBootstrapPending && state.Watchdog.Unsettled != "") {
		return intent{}, errors.New("invalid Watchdog intent")
	}
	return state, nil
}

func CheckStateRoot(dir string) error {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("supervisor requires an absolute home directory")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	for _, name := range []string{".mass", ".massd"} {
		path := filepath.Join(home, name)
		if statePathsOverlap(dir, path) {
			return fmt.Errorf("deployment path %q overlaps reserved path %q", dir, path)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil && statePathsOverlap(dir, resolved) {
			return fmt.Errorf("deployment path %q overlaps an alias of reserved path %q", dir, path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot inspect reserved path %q: %w", path, err)
		}
	}
	return nil
}

func statePathsOverlap(first, second string) bool {
	if runtime.GOOS == "darwin" {
		first, second = strings.ToLower(first), strings.ToLower(second)
	}
	inside := func(parent, path string) bool {
		relative, err := filepath.Rel(parent, path)
		return err == nil && filepath.IsLocal(relative)
	}
	return inside(first, second) || inside(second, first)
}

func (record componentIntent) valid() bool {
	return (record.Unsettled == "" || generationPattern.MatchString(record.Unsettled)) &&
		(!record.CleanupBlocked || record.Unsettled != "")
}

func withTriggerInventory(dir string, state intent, inventory map[string]TriggerSpec) (intent, error) {
	if len(inventory) == 0 {
		return state, nil
	}
	if len(state.Triggers) != 0 {
		if len(inventory) != len(state.Triggers) {
			return intent{}, errors.New("trigger declarations must match the saved inventory")
		}
		for id, spec := range inventory {
			if state.Triggers[id].TriggerSpec != spec {
				return intent{}, errors.New("trigger declarations must match the saved inventory")
			}
		}
		return state, nil
	}
	if len(inventory) > 16 {
		return intent{}, errors.New("a deployment supports at most 16 Triggers")
	}
	if _, err := os.Lstat(filepath.Join(dir, "triggers")); !errors.Is(err, os.ErrNotExist) {
		return intent{}, errors.New("refusing an existing unowned Trigger directory")
	}
	state.Triggers = make(map[string]triggerIntent, len(inventory))
	var seeds []os.FileInfo
	for id, spec := range inventory {
		relative, err := filepath.Rel(dir, spec.Seed)
		resolved, resolveErr := filepath.EvalSymlinks(spec.Seed)
		info, statErr := os.Lstat(spec.Seed)
		if !validTriggerSpec(id, spec) || err != nil || filepath.IsLocal(relative) ||
			resolveErr != nil || resolved != spec.Seed || statErr != nil || !info.Mode().IsRegular() ||
			info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return intent{}, fmt.Errorf("trigger %q needs a distinct regular bootstrap file outside the deployment without aliases", id)
		}
		for _, other := range seeds {
			if os.SameFile(info, other) {
				return intent{}, fmt.Errorf("trigger %q bootstrap file aliases another Trigger", id)
			}
		}
		seeds = append(seeds, info)
		enabled := componentIntent{Enabled: true}
		state.Triggers[id] = triggerIntent{TriggerSpec: spec, componentIntent: enabled}
	}
	return state, nil
}

func saveState(dir string, state intent) error {
	return saveJSON(dir, stateFile, state)
}

func validInitialStateTemp(name string) bool {
	nonce, ok := strings.CutPrefix(name, initialStateTempPrefix)
	return ok && generationPattern.MatchString(nonce)
}

func unownedStateDirectory(dir string) error {
	return fmt.Errorf("refusing nonempty unowned deployment directory %q", dir)
}

func reserveInitialStateTemp(dir string, lock *os.File) (*os.File, error) {
	data, err := io.ReadAll(io.NewSectionReader(lock, 0, int64(len(initialStateTempPrefix)+65)))
	if err != nil {
		return nil, err
	}
	name := string(data)
	reserved := validInitialStateTemp(name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	stale := false
	for _, entry := range entries {
		if entry.Name() == lockFile {
			continue
		}
		if !reserved || entry.Name() != name {
			return nil, unownedStateDirectory(dir)
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		stat := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
			return nil, unownedStateDirectory(dir)
		}
		stale = true
	}
	if !reserved {
		suffix, hasPrefix := strings.CutPrefix(name, initialStateTempPrefix)
		if !strings.HasPrefix(initialStateTempPrefix, name) &&
			(!hasPrefix || len(suffix) >= 26 || strings.Trim(suffix, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "") {
			return nil, unownedStateDirectory(dir)
		}
		name = initialStateTempPrefix + rand.Text()
		if _, err := lock.WriteAt([]byte(name), 0); err != nil {
			return nil, err
		}
	}
	if err := lock.Sync(); err != nil {
		return nil, err
	}
	if err := syncStateDirectory(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	if stale {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func saveJSON(dir, name string, value any) error {
	temp, err := os.CreateTemp(dir, ".deployment-*")
	if err != nil {
		return err
	}
	return publishJSON(dir, name, temp, value)
}

func publishJSON(dir, name string, temp *os.File, value any) error {
	defer os.Remove(temp.Name())
	writeErr := json.NewEncoder(temp).Encode(value)
	if err := errors.Join(writeErr, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncStateDirectory(dir)
}

func syncStateDirectory(dir string) error {
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
