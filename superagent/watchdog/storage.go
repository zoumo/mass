package watchdog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	InstanceLock   = ".watchdog.lock"
	configFile     = "watchdog-config.json"
	roundFile      = "watchdog-round.json"
	DefaultTimeout = 2 * time.Minute
)

var runtimeName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)

type Settings struct {
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
	Runtime  string        `yaml:"runtime"`
}

func DefaultSettings() Settings {
	return Settings{Timeout: DefaultTimeout, Runtime: "claude"}
}

func (settings Settings) validate() error {
	if settings.Interval < 0 || settings.Timeout <= 0 || settings.Timeout > DefaultTimeout ||
		!runtimeName.MatchString(settings.Runtime) {
		return model.Problem("invalid_argument", "Watchdog requires a nonnegative interval, a timeout between 0 and 2m, and a valid Runtime name")
	}
	return nil
}

type configRecord struct {
	Revision      uint64   `json:"revision"`
	LastEffective uint64   `json:"lastEffectiveRevision"`
	Settings      Settings `json:"settings"`
}

type storage struct {
	dir     string
	release func() error
	mu      sync.Mutex
	sealed  bool
}

func openStorage(dir string, acquire func(string) error, create bool) (_ *storage, result error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil, errors.New("watchdog state directory must be a clean absolute path")
	}
	if parent := filepath.Dir(dir); !canonicalParent(parent) {
		return nil, errors.New("watchdog state directory needs an existing parent without symlink aliases")
	}
	if create {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 ||
		info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("watchdog state directory must be private and owned by the current user")
	}
	store := &storage{dir: dir, release: func() error { return nil }}
	if err := store.checkOwnership(create); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, InstanceLock)
	if acquire == nil {
		lock, err := childproc.LockFile(path)
		if err != nil {
			return nil, err
		}
		store.release = lock.Close
	} else if err := acquire(path); err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, store.release())
		}
	}()
	err = store.checkOwnership(create)
	return store, err
}

func (store *storage) checkOwnership(create bool) error {
	if _, err := store.config(); errors.Is(err, os.ErrNotExist) && create {
		entries, err := os.ReadDir(store.dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != InstanceLock {
				return errors.New("refusing nonempty unowned Watchdog state directory")
			}
		}
	} else if err != nil {
		return err
	}
	return nil
}

func canonicalParent(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == path
}

func (store *storage) config() (configRecord, error) {
	var record configRecord
	if err := store.read(configFile, &record); err != nil {
		return record, err
	}
	if record.Revision == 0 || record.LastEffective > record.Revision || record.Settings.validate() != nil {
		return record, errors.New("invalid saved Watchdog configuration")
	}
	return record, nil
}

func (store *storage) configuration(applied uint64, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.configure(applied, update)
}

func (store *storage) seal(applied, expected uint64) (corehttp.ConfigView, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	view, err := store.configure(applied, nil)
	if err != nil {
		return view, err
	}
	if view.SavedRevision != expected {
		return view, model.Problem("conflict", "Watchdog configuration revision changed")
	}
	store.sealed = view.PendingRestart
	return view, nil
}

func (store *storage) configure(applied uint64, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
	record, err := store.config()
	if err != nil {
		return corehttp.ConfigView{}, err
	}
	if update != nil {
		if store.sealed {
			return corehttp.ConfigView{}, model.Problem("conflict", "Watchdog configuration is awaiting restart")
		}
		if update.ExpectedRevision == nil {
			return corehttp.ConfigView{}, model.Problem("invalid_argument", "Watchdog configuration requires expectedRevision")
		}
		if record.Revision != *update.ExpectedRevision {
			return corehttp.ConfigView{}, model.Problem("conflict", "Watchdog configuration revision changed")
		}
		settings := DefaultSettings()
		source := yaml.NewDecoder(strings.NewReader(update.ConfigYAML))
		source.KnownFields(true)
		if len(update.ConfigYAML) > corehttp.MaxConfigBytes || source.Decode(&settings) != nil || !errors.Is(source.Decode(new(any)), io.EOF) {
			return corehttp.ConfigView{}, model.Problem("invalid_argument", "invalid Watchdog configuration document")
		}
		if err := settings.validate(); err != nil {
			return corehttp.ConfigView{}, err
		}
		if record.Settings != settings {
			if record.Revision == ^uint64(0) {
				return corehttp.ConfigView{}, errors.New("watchdog configuration revision exhausted")
			}
			record.Revision++
			record.Settings = settings
			if err := store.save(configFile, record); err != nil {
				return corehttp.ConfigView{}, err
			}
		}
	}
	data, err := yaml.Marshal(record.Settings)
	return corehttp.ConfigView{
		ConfigYAML: string(data), SavedRevision: record.Revision, AppliedRevision: applied,
		LastEffectiveRevision: record.LastEffective, PendingRestart: applied != record.Revision,
	}, err
}

func OfflineConfig(dir string, update *corehttp.ConfigUpdate) (_ corehttp.ConfigView, result error) {
	return offlineConfig(dir, update, false)
}

func ManagedOfflineConfig(dir string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
	return offlineConfig(dir, update, true)
}

func offlineConfig(dir string, update *corehttp.ConfigUpdate, initialize bool) (_ corehttp.ConfigView, result error) {
	store, err := openStorage(dir, nil, initialize)
	if err != nil {
		return corehttp.ConfigView{}, err
	}
	defer func() { result = errors.Join(result, store.release()) }()
	if initialize {
		if _, err := store.config(); errors.Is(err, os.ErrNotExist) {
			if err := store.save(configFile, configRecord{Revision: 1, Settings: DefaultSettings()}); err != nil {
				return corehttp.ConfigView{}, err
			}
		} else if err != nil {
			return corehttp.ConfigView{}, err
		}
	}
	return store.configuration(0, update)
}

func (store *storage) read(name string, target any) error {
	const maxBytes = 64 << 10
	path := filepath.Join(store.dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > maxBytes ||
		stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return fmt.Errorf("invalid Watchdog state file %s", name)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		return fmt.Errorf("watchdog state file %s changed during read", name)
	}
	decoder := json.NewDecoder(io.LimitReader(file, maxBytes+1))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("invalid Watchdog state file %s", name)
	}
	return nil
}

func (store *storage) save(name string, value any) error {
	temp, err := os.CreateTemp(store.dir, ".watchdog-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := errors.Join(json.NewEncoder(temp).Encode(value), temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), filepath.Join(store.dir, name)); err != nil {
		return err
	}
	directory, err := os.Open(store.dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
