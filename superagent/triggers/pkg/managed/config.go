package managed

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type version struct {
	Revision uint64 `json:"revision"`
	YAML     string `json:"configYaml"`
}

type record struct {
	Saved     version                 `json:"saved"`
	Effective version                 `json:"effective"`
	Attempt   uint64                  `json:"attempt,omitempty"`
	Failure   *corehttp.ConfigFailure `json:"lastFailure,omitempty"`
}

type Configuration struct {
	mu       sync.Mutex
	dir      string
	validate func(string) error
	record   record
	applied  uint64
	sealed   bool
}

func DatabasePath(dir string) string { return filepath.Join(dir, "trigger.sqlite") }

func Open(dir string, seed func() (string, error), validate func(string) error, lock func(string) error) (*Configuration, error) {
	root := filepath.Dir(filepath.Dir(dir))
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Base(filepath.Dir(dir)) != "triggers" {
		return nil, model.Problem("invalid_argument", "invalid Trigger slot directory")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return nil, model.Problem("failed_precondition", "Trigger deployment directory must not use aliases")
	}
	if err := privateDirectory(root, false); err != nil {
		return nil, err
	}
	for _, path := range []string{filepath.Dir(dir), dir} {
		if err := privateDirectory(path, true); err != nil {
			return nil, err
		}
	}
	if err := lock(filepath.Join(dir, ".trigger.lock")); err != nil {
		return nil, err
	}
	if err := checkStateFiles(dir); err != nil {
		return nil, err
	}
	config := &Configuration{dir: dir, validate: validate}
	input, err := os.OpenFile(filepath.Join(dir, "config.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		if raw, err := seed(); err == nil && config.check(raw) == nil {
			return config, config.commit(record{Saved: version{Revision: 1, YAML: raw}})
		}
		return config, nil
	}
	if err != nil {
		return nil, err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil || !validStateFile(info) || info.Mode().Perm() != 0o600 || info.Size() > 16*corehttp.MaxConfigBytes {
		return nil, model.Problem("failed_precondition", "invalid Trigger configuration file")
	}
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&config.record) != nil || decoder.Decode(new(any)) != io.EOF ||
		config.record.Saved.Revision == 0 || config.record.Effective.Revision > config.record.Saved.Revision ||
		(config.record.Attempt != 0 && config.record.Attempt != config.record.Saved.Revision) ||
		(config.record.Failure != nil && (config.record.Failure.Revision == 0 || config.record.Failure.Revision > config.record.Saved.Revision)) {
		return nil, model.Problem("failed_precondition", "invalid Trigger configuration record")
	}
	return config, nil
}

func WithOffline(dir string, seed func() (string, error), validate func(string) error, edit func(*Configuration) error) (result error) {
	var slot *os.File
	defer func() {
		if slot != nil {
			result = errors.Join(result, slot.Close())
		}
	}()
	config, err := Open(dir, seed, validate, func(path string) error {
		var err error
		slot, err = childproc.LockFile(path)
		return err
	})
	if err != nil {
		return err
	}
	return edit(config)
}

func privateDirectory(path string, create bool) error {
	if create {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return model.Problem("failed_precondition", "Trigger state requires private directories without aliases")
	}
	return nil
}

func validStateFile(info os.FileInfo) bool {
	stat := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0 && stat.Nlink == 1 && stat.Uid == uint32(os.Geteuid())
}

func checkStateFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && entry.Name() == "trigger.sqlite.dws-sends" && info.IsDir() {
			evidence := filepath.Join(dir, entry.Name())
			if err := privateDirectory(evidence, false); err != nil {
				return err
			}
			if err := checkRegularFiles(evidence); err != nil {
				return err
			}
		} else if err != nil || !validStateFile(info) {
			return model.Problem("failed_precondition", "Trigger slot contains state without private file ownership")
		}
	}
	return nil
}

func checkRegularFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !validStateFile(info) {
			return model.Problem("failed_precondition", "Trigger evidence requires private files without aliases")
		}
	}
	return nil
}

func (config *Configuration) check(raw string) error {
	if len(raw) == 0 || len(raw) > corehttp.MaxConfigBytes {
		return model.Problem("invalid_argument", "Trigger configuration must be one YAML mapping within the size limit")
	}
	if err := config.validate(raw); err != nil {
		return model.Problem("invalid_argument", err.Error())
	}
	return nil
}

func (config *Configuration) view() corehttp.ConfigView {
	current := config.record
	return corehttp.ConfigView{
		ConfigYAML: current.Saved.YAML, SavedRevision: current.Saved.Revision,
		AppliedRevision: config.applied, LastEffectiveRevision: current.Effective.Revision,
		PendingRestart: current.Saved.Revision != current.Effective.Revision, LastFailure: current.Failure,
	}
}

func (config *Configuration) Read() corehttp.ConfigView {
	config.mu.Lock()
	defer config.mu.Unlock()
	return config.view()
}

func (config *Configuration) Save(update corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
	config.mu.Lock()
	defer config.mu.Unlock()
	next := config.record
	if config.sealed {
		return corehttp.ConfigView{}, model.Problem("conflict", "Trigger configuration is applying; wait for the next generation")
	}
	if update.ExpectedRevision == nil || next.Saved.Revision == ^uint64(0) {
		return corehttp.ConfigView{}, model.Problem("invalid_argument", "expectedRevision is required and the revision must be incrementable")
	}
	if *update.ExpectedRevision != next.Saved.Revision {
		return corehttp.ConfigView{}, model.Problem("conflict", "Trigger configuration revision has changed")
	}
	if err := config.check(update.ConfigYAML); err != nil {
		return corehttp.ConfigView{}, err
	}
	if next.Attempt != 0 {
		next.Failure = &corehttp.ConfigFailure{Revision: next.Attempt, Reason: "startup_interrupted"}
		next.Attempt = 0
	}
	next.Saved = version{Revision: next.Saved.Revision + 1, YAML: update.ConfigYAML}
	if err := config.commit(next); err != nil {
		return corehttp.ConfigView{}, err
	}
	return config.view(), nil
}

func (config *Configuration) seal(expected uint64) (corehttp.ConfigView, error) {
	config.mu.Lock()
	defer config.mu.Unlock()
	view := config.view()
	if expected != view.SavedRevision {
		return corehttp.ConfigView{}, model.Problem("conflict", "Trigger configuration revision has changed")
	}
	if view.LastFailure != nil && view.LastFailure.Revision == expected && view.PendingRestart {
		return corehttp.ConfigView{}, model.Problem("conflict", "save a corrected revision before applying again")
	}
	config.sealed = view.AppliedRevision != expected
	return view, nil
}

func (config *Configuration) Begin() (string, uint64, error) {
	next := config.record
	if next.Saved.Revision == 0 {
		return "", 0, model.Problem("invalid_argument", "Trigger is not configured")
	}
	if next.Attempt != 0 {
		next.Failure = &corehttp.ConfigFailure{Revision: next.Attempt, Reason: "startup_interrupted"}
	}
	candidate := next.Saved
	if next.Effective.Revision != 0 && next.Failure != nil && next.Failure.Revision == candidate.Revision {
		candidate = next.Effective
	}
	next.Attempt = 0
	if next.Effective.Revision != 0 && candidate.Revision != next.Effective.Revision {
		next.Attempt = candidate.Revision
	}
	if err := config.commit(next); err != nil {
		return "", 0, err
	}
	return candidate.YAML, candidate.Revision, config.check(candidate.YAML)
}

func (config *Configuration) Finish(revision uint64, failure string) error {
	config.mu.Lock()
	defer config.mu.Unlock()
	if config.applied == revision || revision == 0 {
		return nil
	}
	next := config.record
	next.Attempt = 0
	if failure == "" {
		if next.Saved.Revision == revision {
			next.Effective = next.Saved
		}
		if next.Failure != nil && next.Failure.Revision == revision {
			next.Failure = nil
		}
	} else if next.Failure == nil || next.Failure.Revision <= revision {
		next.Failure = &corehttp.ConfigFailure{Revision: revision, Reason: failure}
	}
	if err := config.commit(next); err != nil {
		return err
	}
	if failure == "" {
		config.applied = revision
	}
	return nil
}

func (config *Configuration) commit(next record) error {
	if config.record == next {
		return nil
	}
	dir, err := os.Open(config.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := writeRecord(config.dir, next); err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		var restore error
		if config.record.Saved.Revision == 0 {
			restore = os.Remove(filepath.Join(config.dir, "config.json"))
		} else {
			restore = writeRecord(config.dir, config.record)
		}
		if restore != nil {
			config.sealed = true
			return errors.Join(err, restore)
		}
		return errors.Join(err, dir.Sync())
	}
	config.record = next
	return nil
}

func writeRecord(dir string, value record) error {
	temp, err := os.CreateTemp(dir, ".trigger-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := errors.Join(json.NewEncoder(temp).Encode(value), temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(dir, "config.json"))
}
