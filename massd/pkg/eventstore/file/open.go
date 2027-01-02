package file

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zoumo/mass/massd/pkg/internal/cursorkeys"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
)

// Open never reads resource files or metadata SQL. The root may be shared with
// MetaStore, but locks, identities, WAL and SQL are owned separately.
func Open(dir string, readOnly bool) (*Store, error) {
	return openStore(dir, readOnly, defaultProjectionLimits(), (*sql.Tx).Commit)
}

func openStore(dir string, readOnly bool, limits projectionLimits, commit func(*sql.Tx) error) (*Store, error) {
	s, err := prepareStore(dir, readOnly, limits, commit)
	if err == nil && !readOnly {
		s.startWorker(s.ensureWAL)
	}
	return s, err
}

func prepareStore(dir string, readOnly bool, limits projectionLimits, commit func(*sql.Tx) error) (_ *Store, result error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("absolute data directory required")
	}
	if _, err := os.Lstat(filepath.Join(dir, ".events.json")); err == nil {
		return nil, errors.New("legacy EventStore format; use a new data directory")
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	s := &Store{
		dir: dir, readOnly: readOnly, sessions: make(map[string]*historySession),
		closeDone: make(chan struct{}), limits: limits, projectCommit: commit,
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, s.Close())
		}
	}()
	if readOnly {
		if err := fileio.CheckPath(dir, true); err != nil {
			return nil, err
		}
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := fileio.CheckPath(dir, true); err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "events.writer.lock")
		if err := fileio.CheckPath(path, false); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		s.lock = f
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return nil, fmt.Errorf("event writer already owns directory: %w", err)
		}
	}
	lock, err := s.layoutLock(!readOnly)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if !readOnly {
		if err := s.loadIdentities(); err != nil {
			return nil, err
		}
	}
	keys, err := cursorkeys.Load(dir, readOnly)
	if err != nil {
		return nil, err
	}
	s.cursorKey = keys.EventHistory
	if readOnly {
		if err := s.openReadOnly(); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err := s.startProjection(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) loadIdentities() error {
	root := filepath.Join(s.dir, "sessions")
	if err := fileio.CheckPath(root, true); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	namespaces, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		if !fileio.SafeComponent(ns.Name()) {
			return errors.New("invalid event namespace")
		}
		nsPath := filepath.Join(root, ns.Name())
		if err := fileio.CheckPath(nsPath, true); err != nil {
			return err
		}
		names, err := os.ReadDir(nsPath)
		if err != nil {
			return err
		}
		for _, name := range names {
			if !fileio.SafeComponent(name.Name()) {
				return errors.New("invalid event session name")
			}
			namePath := filepath.Join(nsPath, name.Name())
			if err := fileio.CheckPath(namePath, true); err != nil {
				return err
			}
			if _, err := os.Lstat(filepath.Join(namePath, "events.jsonl")); err == nil {
				return errors.New("legacy event log layout; use a new data directory")
			} else if !os.IsNotExist(err) {
				return err
			}
			logs := filepath.Join(namePath, "eventlogs")
			if err := fileio.CheckPath(logs, true); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			entries, err := os.ReadDir(logs)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				path := filepath.Join(logs, entry.Name())
				if err := fileio.CheckPath(path, true); err != nil {
					return err
				}
				if discardedImportBinding(entry.Name()) {
					continue
				}
				var r identity
				if err := fileio.ReadJSON(filepath.Join(path, walIdentityFile), &r); os.IsNotExist(err) {
					// No identity has been committed yet. Only an empty interrupted
					// creation is safe to leave available for the original append retry.
					if !s.readOnly {
						if _, err := unboundWALTemps(path); err != nil {
							return err
						}
					}
					continue
				} else if err != nil {
					return err
				}
				if resource.ValidateSessionID(r.SessionID) != nil || r.Namespace != ns.Name() || r.Name != name.Name() || entry.Name() != sessionWALDirName(r.SessionID) {
					return errors.New("event log identity mismatch")
				}
				if _, ok := s.sessions[r.SessionID]; ok {
					return errors.New("duplicate event session identity")
				}
				s.sessions[r.SessionID] = &historySession{identity: r, bound: true}
			}
		}
	}
	return nil
}
