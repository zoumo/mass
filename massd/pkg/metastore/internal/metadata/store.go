// Package metadata implements shared resource rules for the selected authority.
// One writer owns the root; a durable redo record coordinates multi-file changes.
package metadata

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/cursorkeys"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type snapshot struct {
	Format   int                         `json:"format"`
	Runtimes map[string]resource.Runtime `json:"runtimes"`
	Sessions map[string]resource.Session `json:"sessions"`
}
type Store struct {
	mu        sync.Mutex
	dir       string
	lock      *os.File
	readOnly  bool
	closed    bool
	uncertain bool
	cursorKey string
	data      snapshot
	sql       *database
}

func key(ns, name string) string { return ns + "/" + name }
func OpenFile(dir string, readOnly bool) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("absolute data directory required")
	}

	s := &Store{dir: dir, readOnly: readOnly}
	if !readOnly {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := fileio.CheckPath(dir, true); err != nil {
			return nil, err
		}
		var err error
		s.lock, err = acquireWriter(dir)
		if err != nil {
			return nil, err
		}
	}
	// Check authority selection under writer ownership before creating file resources.
	for _, name := range []string{authorityMarker, authorityFile} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return nil, errors.Join(s.Close(), errors.New("SQLite authority exists: explicit migration is required before selecting file"))
		}
	}
	var identity storeFile
	if err := fileio.ReadJSON(filepath.Join(dir, ".store.json"), &identity); err == nil {
		if identity.Format != fileStoreFormat {
			return nil, errors.Join(errors.New("unsupported file metadata identity format; use a new data directory"), s.Close())
		}
	} else if !os.IsNotExist(err) {
		return nil, errors.Join(err, s.Close())
	}
	keys, err := cursorkeys.Load(dir, readOnly)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	s.cursorKey = keys.SessionList
	err = s.load(!readOnly)
	if err == nil && !readOnly {
		err = s.finishMetadata()
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Both authorities use the same nonblocking ownership boundary.
func acquireWriter(dir string) (*os.File, error) {
	path := filepath.Join(dir, "writer.lock")
	if err := fileio.CheckPath(path, false); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("writer already owns directory: %w", err), f.Close())
	}
	return f, nil
}

func (d snapshot) validate() error {
	if d.Format != fileStoreFormat || d.Runtimes == nil || d.Sessions == nil {
		return errors.New("invalid snapshot format")
	}
	ids := map[string]struct{}{}
	nativeIDs := map[string]struct{}{}
	for k, r := range d.Runtimes {
		if err := validateRuntimeRecord(k, r); err != nil {
			return err
		}
	}
	for k, r := range d.Sessions {
		if err := validateSessionRecord(k, r); err != nil {
			return err
		}
		if _, ok := ids[r.Status.SessionID]; ok {
			return errors.New("duplicate MASS session identity")
		}
		ids[r.Status.SessionID] = struct{}{}
		if _, ok := nativeIDs[r.Status.NativeID]; ok {
			return errors.New("duplicate native session identity")
		}
		nativeIDs[r.Status.NativeID] = struct{}{}
	}
	return nil
}

func validateRuntimeRecord(name string, r resource.Runtime) error {
	m := r.Metadata
	if name != m.Name || m.Namespace != "" || m.UID == "" || m.ResourceVersion == "" || m.Generation == 0 || m.CreatedAt.IsZero() {
		return errors.New("invalid runtime record")
	}
	return nil
}

func validateSessionRecord(k string, r resource.Session) error {
	m := r.Metadata
	if k != key(m.Namespace, m.Name) || !validSessionIdentity(r) || m.UID != r.Status.SessionID || m.ResourceVersion == "" || m.Generation == 0 || m.CreatedAt.IsZero() {
		return errors.New("invalid session record")
	}
	// Service.Prepare fences unfamiliar states before opening admission.
	if r.Status.State == "archived" {
		return errors.New("invalid stored Session state: archived is unsupported")
	}
	if err := resource.ValidateLastWorkState(r.Status.LastWorkState); err != nil {
		return fmt.Errorf("invalid stored Session lastWorkState: %w", err)
	}
	return nil
}

func validSessionIdentity(r resource.Session) bool {
	return fileio.SafeComponent(r.Metadata.Namespace) && fileio.SafeComponent(r.Metadata.Name) &&
		uuid.Validate(r.Status.SessionID) == nil && resource.ValidateSessionID(r.Status.NativeID) == nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	sqlErr := s.sql.close()
	if s.lock != nil {
		err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
		return errors.Join(sqlErr, err, s.lock.Close())
	}
	return sqlErr
}

func (s *Store) usable(write bool) error {
	if s.closed {
		return errors.New("store closed")
	}
	if write && s.readOnly {
		return store.ErrReadOnly
	}
	if s.uncertain {
		return errors.New("outcome_unknown: reopen Store to reconcile metadata commit")
	}
	return nil
}

func (s *Store) next() (snapshot, error) {
	if err := s.usable(true); err != nil {
		return snapshot{}, err
	}
	// File mutations replace resources. commit detaches their dynamic values.
	next := s.data
	next.Runtimes = maps.Clone(s.data.Runtimes)
	next.Sessions = maps.Clone(s.data.Sessions)
	return next, nil
}

func initial(m resource.Metadata) (resource.Metadata, error) {
	if m.UID != "" || !m.CreatedAt.IsZero() || m.Generation != 0 || m.ResourceVersion != "" {
		return m, runtime.InvalidArgument("system metadata is read-only")
	}
	m.UID = uuid.NewString()
	m.CreatedAt = time.Now().UTC()
	m.Generation = 1
	m.ResourceVersion = uuid.NewString()
	return m, nil
}

func updated(old, m resource.Metadata, specChanged, changed bool) (resource.Metadata, error) {
	if old.ResourceVersion != m.ResourceVersion {
		return m, store.ErrConflict
	}
	if old.Namespace != m.Namespace || old.Name != m.Name || old.UID != m.UID || !old.CreatedAt.Equal(m.CreatedAt) || old.Generation != m.Generation {
		return m, errors.New("immutable metadata changed")
	}
	if specChanged {
		m.Generation++
	}
	if changed {
		m.ResourceVersion = uuid.NewString()
	}
	return m, nil
}

func (s *Store) CreateRuntime(r resource.Runtime) (resource.Runtime, error) {
	for _, value := range r.Spec.Config {
		if err := events.CheckDynamicJSON(value); err != nil {
			return resource.Runtime{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.createRuntimeSQL(r)
	}
	n, err := s.next()
	if err != nil {
		return r, err
	}
	if _, ok := n.Runtimes[r.Metadata.Name]; ok {
		return r, store.ErrConflict
	}
	r.Metadata, err = initialRuntime(r.Metadata)
	if err != nil {
		return r, err
	}
	n.Runtimes[r.Metadata.Name] = r
	err = s.commit(n)
	if err != nil {
		return resource.Runtime{}, err
	}
	return fileio.CopyValue(r)
}

func initialRuntime(m resource.Metadata) (resource.Metadata, error) {
	if m.Namespace != "" || m.Name == "" {
		return m, runtime.InvalidArgument("invalid runtime key")
	}
	return initial(m)
}

func (s *Store) GetRuntime(name string) (resource.Runtime, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(false); err != nil {
		return resource.Runtime{}, err
	}
	if s.sql != nil {
		return querySQLResource[resource.Runtime](s.sql.conn, "SELECT payload FROM runtime WHERE name = ?", name)
	}
	r, ok := s.data.Runtimes[name]
	if !ok {
		return resource.Runtime{}, store.ErrNotFound
	}
	return fileio.CopyValue(r)
}

func (s *Store) UpdateRuntime(r resource.Runtime) (resource.Runtime, error) {
	for _, value := range r.Spec.Config {
		if err := events.CheckDynamicJSON(value); err != nil {
			return resource.Runtime{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.updateRuntimeSQL(r)
	}
	n, err := s.next()
	if err != nil {
		return r, err
	}
	old, ok := n.Runtimes[r.Metadata.Name]
	if !ok {
		return r, store.ErrNotFound
	}
	r.Metadata, err = updated(old.Metadata, r.Metadata, !fileio.Equal(old.Spec, r.Spec), !fileio.Equal(old, r))
	if err != nil {
		return r, err
	}
	n.Runtimes[r.Metadata.Name] = r
	if err := s.commit(n); err != nil {
		return resource.Runtime{}, err
	}
	return fileio.CopyValue(r)
}

func (s *Store) CreateSession(r resource.Session) (resource.Session, error) {
	if err := resource.ValidateSessionState(r.Status.State); err != nil {
		return r, err
	}
	if err := resource.ValidateLastWorkState(r.Status.LastWorkState); err != nil {
		return r, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.createSessionSQL(r)
	}
	n, err := s.next()
	if err != nil {
		return r, err
	}
	k := key(r.Metadata.Namespace, r.Metadata.Name)
	if _, ok := n.Sessions[k]; ok {
		return r, store.ErrConflict
	}
	for _, old := range n.Sessions {
		if old.Status.SessionID == r.Status.SessionID || old.Status.NativeID == r.Status.NativeID {
			return r, store.ErrConflict
		}
	}
	r.Metadata, err = initialSession(r)
	if err != nil {
		return r, err
	}
	n.Sessions[k] = r
	if err := s.commit(n); err != nil {
		return resource.Session{}, err
	}
	return copySession(r)
}

func initialSession(r resource.Session) (resource.Metadata, error) {
	if !validSessionIdentity(r) {
		return r.Metadata, runtime.InvalidArgument("invalid session identity")
	}
	metadata, err := initial(r.Metadata)
	if err == nil {
		metadata.UID = r.Status.SessionID
	}
	return metadata, err
}

func validateSessionRef(ref resource.SessionRef) error {
	if ref.SessionID != "" {
		if ref.Namespace != "" || ref.Name != "" {
			return runtime.InvalidArgument("session reference forms are mutually exclusive")
		}
	} else if ref.Namespace == "" || ref.Name == "" {
		return runtime.InvalidArgument("invalid session reference")
	}
	return nil
}

func resolve(d snapshot, ref resource.SessionRef) (resource.Session, error) {
	if err := validateSessionRef(ref); err != nil {
		return resource.Session{}, err
	}
	if ref.SessionID != "" {
		for _, r := range d.Sessions {
			if r.Status.SessionID == ref.SessionID {
				return r, nil
			}
		}
	} else {
		if r, ok := d.Sessions[key(ref.Namespace, ref.Name)]; ok {
			return r, nil
		}
	}
	return resource.Session{}, store.ErrNotFound
}

func (s *Store) GetSession(ref resource.SessionRef) (resource.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(false); err != nil {
		return resource.Session{}, err
	}
	if s.sql != nil {
		if err := validateSessionRef(ref); err != nil {
			return resource.Session{}, err
		}
		if ref.SessionID != "" {
			return querySQLResource[resource.Session](s.sql.conn, "SELECT payload FROM session WHERE session_id = ?", ref.SessionID)
		}
		return querySQLResource[resource.Session](s.sql.conn, "SELECT payload FROM session WHERE namespace = ? AND name = ?", ref.Namespace, ref.Name)
	}
	r, err := resolve(s.data, ref)
	if err != nil {
		return r, err
	}
	return copySession(r)
}

func (s *Store) UpdateSession(r resource.Session) (resource.Session, error) {
	if err := resource.ValidateSessionState(r.Status.State); err != nil {
		return r, err
	}
	if err := resource.ValidateLastWorkState(r.Status.LastWorkState); err != nil {
		return r, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.updateSessionSQL(r)
	}
	n, err := s.next()
	if err != nil {
		return r, err
	}
	k := key(r.Metadata.Namespace, r.Metadata.Name)
	old, ok := n.Sessions[k]
	if !ok {
		return r, store.ErrNotFound
	}
	r.Metadata, _, err = updatedSession(old, r)
	if err != nil {
		return r, err
	}
	n.Sessions[k] = r
	if err := s.commit(n); err != nil {
		return resource.Session{}, err
	}
	return copySession(r)
}

func updatedSession(old, r resource.Session) (resource.Metadata, bool, error) {
	if old.Status.SessionID != r.Status.SessionID || old.Status.NativeID != r.Status.NativeID {
		return r.Metadata, false, errors.New("session identities are immutable")
	}
	changed := !fileio.Equal(storedSession(old), storedSession(r))
	// Visibility changes the resource version but not the execution configuration.
	old.Spec.Archived = r.Spec.Archived
	metadata, err := updated(old.Metadata, r.Metadata, !fileio.Equal(old.Spec, r.Spec), changed)
	return metadata, changed, err
}

// Reconcile reloads only this module's metadata under its original writer lock.
func (s *Store) Reconcile() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.readOnly {
		return errors.New("active writer required")
	}
	s.uncertain = true
	if s.sql != nil {
		return errors.New("SQLite authority requires reopen after uncertain commit")
	}
	if err := s.load(true); err != nil {
		return err
	}
	if err := s.finishMetadata(); err != nil {
		return err
	}
	s.uncertain = false
	return nil
}
