package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const componentConfigFile = "core-config.json"

type coreConfigVersion struct {
	Revision uint64 `json:"revision"`
	YAML     string `json:"configYaml"`
}

type coreConfigRecord struct {
	Source    string                  `json:"source"`
	Saved     coreConfigVersion       `json:"saved"`
	Effective coreConfigVersion       `json:"effective"`
	Attempt   uint64                  `json:"attempt,omitempty"`
	Failure   *corehttp.ConfigFailure `json:"lastFailure,omitempty"`
}

type ComponentConfig struct {
	mu      sync.Mutex
	coreDir string
	origin  string
	record  coreConfigRecord
	applied uint64
	sealed  bool
}

func ComponentConfigInitialized(coreDir string) (bool, error) {
	_, err := os.Lstat(componentConfigPath(coreDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func componentConfigPath(coreDir string) string {
	return filepath.Join(filepath.Dir(coreDir), componentConfigFile)
}

func OpenComponentConfig(coreDir, source, seed, origin string, lock func(string) error) (*ComponentConfig, error) {
	resolved, err := resolveExistingPrefix(coreDir)
	if err != nil || resolved != coreDir || filepath.Base(coreDir) != "core" {
		return nil, model.Problem("invalid_argument", "Core slot must be inside the deployment without aliases")
	}
	dir, err := os.Lstat(filepath.Dir(coreDir))
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0o700 || dir.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, model.Problem("failed_precondition", "Core configuration requires a private deployment directory")
	}
	if info, err := os.Lstat(coreDir); err == nil {
		if !info.IsDir() || info.Mode().Perm() != 0o700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return nil, model.Problem("failed_precondition", "Core slot must be a private directory owned by the current user")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(coreDir, embeddedMassdDir)); !errors.Is(err, os.ErrNotExist) {
		return nil, model.Problem("failed_precondition", "Core slot cannot contain embedded MASS data")
	}
	if err := lock(filepath.Join(coreDir, ".core.lock")); err != nil {
		return nil, err
	}
	config := &ComponentConfig{coreDir: coreDir, origin: origin, record: coreConfigRecord{Source: source}}
	file, err := os.OpenFile(componentConfigPath(coreDir), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		if canonical, _, err := config.parse(seed); err == nil {
			next := config.record
			next.Saved = coreConfigVersion{Revision: 1, YAML: canonical}
			if err := config.commit(next); err != nil {
				return nil, err
			}
		}
		return config, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 ||
		info.Size() > 16*corehttp.MaxConfigBytes {
		return nil, model.Problem("failed_precondition", "Core configuration must be a private regular file owned by the current user")
	}
	input := json.NewDecoder(file)
	input.DisallowUnknownFields()
	if input.Decode(&config.record) != nil || input.Decode(new(any)) != io.EOF || !filepath.IsAbs(config.record.Source) ||
		config.record.Saved.Revision == 0 || config.record.Effective.Revision > config.record.Saved.Revision ||
		config.record.Attempt != 0 && config.record.Attempt != config.record.Saved.Revision ||
		config.record.Failure != nil && (config.record.Failure.Revision == 0 || config.record.Failure.Revision > config.record.Saved.Revision) {
		return nil, model.Problem("failed_precondition", "invalid Core configuration record")
	}
	return config, nil
}

func WithOfflineComponentConfig(coreDir, source, seed, origin string, edit func(*ComponentConfig) error) (result error) {
	var slot *os.File
	defer func() {
		if slot != nil {
			result = errors.Join(result, slot.Close())
		}
	}()
	config, err := OpenComponentConfig(coreDir, source, seed, origin, func(path string) error {
		var err error
		slot, err = childproc.LockFile(path)
		return err
	})
	if err != nil {
		return err
	}
	return edit(config)
}

func BootstrapComponentConfig(coreDir, source, seed, origin string) error {
	return WithOfflineComponentConfig(coreDir, source, seed, origin, func(config *ComponentConfig) error {
		if config.record.Saved.Revision == 0 {
			return model.Problem("failed_precondition", "Core bootstrap requires a valid --core-config or a saved configuration")
		}
		_, _, err := config.parse(config.record.Saved.YAML)
		return err
	})
}

func (config *ComponentConfig) parse(raw string) (string, Config, error) {
	invalid := model.Problem("invalid_argument", "Core configuration must be one YAML mapping within the size limit")
	if len(raw) > corehttp.MaxConfigBytes {
		return "", Config{}, invalid
	}
	decoder := yaml.NewDecoder(strings.NewReader(raw))
	var fields map[string]any
	if decoder.Decode(&fields) != nil || fields == nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return "", Config{}, invalid
	}
	canonical, err := yaml.Marshal(fields)
	if err != nil || len(canonical) > corehttp.MaxConfigBytes {
		return "", Config{}, invalid
	}
	loaded, err := LoadSupervisorConfig(config.record.Source, bytes.NewReader(canonical), config.origin, config.coreDir, "")
	if err != nil {
		return "", Config{}, err
	}
	return string(canonical), loaded, nil
}

func (config *ComponentConfig) Read() corehttp.ConfigView {
	config.mu.Lock()
	defer config.mu.Unlock()
	return config.view()
}

func (config *ComponentConfig) view() corehttp.ConfigView {
	return corehttp.ConfigView{
		ConfigYAML: config.record.Saved.YAML, SavedRevision: config.record.Saved.Revision,
		AppliedRevision: config.applied, LastEffectiveRevision: config.record.Effective.Revision,
		PendingRestart: config.record.Saved.Revision != config.record.Effective.Revision,
		LastFailure:    config.record.Failure,
	}
}

func (config *ComponentConfig) Save(input corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
	config.mu.Lock()
	defer config.mu.Unlock()
	if config.sealed {
		return corehttp.ConfigView{}, model.Problem("conflict", "Core configuration is applying; wait for the next generation")
	}
	if input.ExpectedRevision == nil || config.record.Saved.Revision == ^uint64(0) {
		return corehttp.ConfigView{}, model.Problem("invalid_argument", "expectedRevision is required and the revision must be incrementable")
	}
	if *input.ExpectedRevision != config.record.Saved.Revision {
		return corehttp.ConfigView{}, model.Problem("conflict", "Core configuration revision has changed")
	}
	canonical, loaded, err := config.parse(input.ConfigYAML)
	if err != nil {
		return corehttp.ConfigView{}, err
	}
	if err := loaded.CheckCoreInputs(); err != nil {
		return corehttp.ConfigView{}, err
	}
	next := config.record
	if next.Attempt != 0 {
		next.Failure = &corehttp.ConfigFailure{Revision: next.Attempt, Reason: "startup_interrupted"}
		next.Attempt = 0
	}
	next.Saved = coreConfigVersion{Revision: next.Saved.Revision + 1, YAML: canonical}
	if err := config.commit(next); err != nil {
		return corehttp.ConfigView{}, err
	}
	return config.view(), nil
}

func (config *ComponentConfig) SealForApply(expected uint64) (corehttp.ConfigView, error) {
	config.mu.Lock()
	defer config.mu.Unlock()
	view := config.view()
	if expected != view.SavedRevision {
		return corehttp.ConfigView{}, model.Problem("conflict", "Core configuration revision has changed")
	}
	if view.LastFailure != nil && view.LastFailure.Revision == expected && view.PendingRestart {
		return corehttp.ConfigView{}, model.Problem("conflict", "save a corrected revision before applying again")
	}
	config.sealed = view.AppliedRevision != expected
	return view, nil
}

func (config *ComponentConfig) Begin(generation string) (Config, error) {
	next := config.record
	if next.Saved.Revision == 0 {
		return Config{}, model.Problem("invalid_argument", "Core is not configured")
	}
	if next.Attempt != 0 {
		next.Failure = &corehttp.ConfigFailure{Revision: next.Attempt, Reason: "startup_interrupted"}
	}
	candidate := next.Saved
	if next.Effective.Revision != 0 && next.Failure != nil && next.Failure.Revision == candidate.Revision &&
		next.Failure.Reason != "massd_unavailable" && canRecoverCoreRevision(candidate, next.Effective) {
		candidate = next.Effective
	}
	next.Attempt = 0
	if candidate.Revision != next.Effective.Revision && next.Effective.Revision != 0 {
		next.Attempt = candidate.Revision
	}
	if err := config.commit(next); err != nil {
		return Config{}, err
	}
	_, loaded, err := config.parse(candidate.YAML)
	loaded.SupervisorGeneration = generation
	loaded.ComponentConfig = config
	loaded.ComponentConfigRevision = candidate.Revision
	if err == nil {
		err = loaded.CheckCoreInputs()
	}
	return loaded, err
}

func canRecoverCoreRevision(saved, effective coreConfigVersion) bool {
	var savedFields, effectiveFields map[string]any
	if yaml.Unmarshal([]byte(saved.YAML), &savedFields) != nil || yaml.Unmarshal([]byte(effective.YAML), &effectiveFields) != nil {
		return false
	}
	savedMASS, savedErr := takeMassdConfig(savedFields)
	effectiveMASS, effectiveErr := takeMassdConfig(effectiveFields)
	return savedErr == nil && effectiveErr == nil && (savedMASS == nil || effectiveMASS != nil)
}

func (config *ComponentConfig) Finish(revision uint64, failure string) error {
	config.mu.Lock()
	defer config.mu.Unlock()
	next := config.record
	next.Attempt = 0
	if failure != "" {
		if revision != 0 && (next.Failure == nil || next.Failure.Revision <= revision) {
			next.Failure = &corehttp.ConfigFailure{Revision: revision, Reason: failure}
		}
	} else {
		if revision == next.Saved.Revision {
			next.Effective = next.Saved
		}
		if next.Failure != nil && next.Failure.Revision == revision {
			next.Failure = nil
		}
	}
	if err := config.commit(next); err != nil {
		return err
	}
	if failure == "" {
		config.applied = revision
	}
	return nil
}

func (config *ComponentConfig) commit(next coreConfigRecord) error {
	if next == config.record {
		return nil
	}
	path := componentConfigPath(config.coreDir)
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := writeCoreConfig(path, next); err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		var restore error
		if config.record.Saved.Revision == 0 {
			restore = os.Remove(path)
		} else {
			restore = writeCoreConfig(path, config.record)
		}
		if restore != nil {
			return fmt.Errorf("core configuration persistence outcome unknown: %w", errors.Join(err, restore))
		}
		return errors.Join(err, dir.Sync())
	}
	config.record = next
	return nil
}

func writeCoreConfig(path string, value coreConfigRecord) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".core-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := errors.Join(json.NewEncoder(temp).Encode(value), temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
