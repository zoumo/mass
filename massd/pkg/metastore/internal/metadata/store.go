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
		for native := range sessionNativeIDs(r) {
			if _, ok := nativeIDs[native]; ok {
				return fmt.Errorf("duplicate native session identity: %w", store.ErrConflict)
			}
			nativeIDs[native] = struct{}{}
		}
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
	if r.Recovery.ImportPending && (r.Status.State != "opening" || r.Status.NativeID == "" || r.Spec.Archived || r.Recovery.Route != 0 || r.Recovery.ImportedThrough != 0) {
		return errors.New("invalid pending session import")
	}
	if err := validateTargets(r); err != nil {
		return err
	}
	return nil
}

func sessionNativeIDs(session resource.Session) map[string]struct{} {
	ids := make(map[string]struct{})
	if session.Status.NativeID != "" {
		ids[session.Status.NativeID] = struct{}{}
	}
	for _, target := range session.Recovery.Previous {
		if !target.ReleaseConfirmed {
			ids[target.NativeID] = struct{}{}
		}
	}
	for _, target := range session.Recovery.Retired {
		if !target.ReleaseConfirmed {
			ids[target.NativeID] = struct{}{}
		}
	}
	return ids
}

func validateTargets(session resource.Session) error {
	reservations := 0
	if session.Status.NativeID != "" {
		reservations++
	}
	for name, target := range session.Recovery.Previous {
		if name == "" || name == session.Spec.RuntimeRef && len(session.Recovery.Retired) == 0 || target.RuntimeUID == "" ||
			target.Spec.Cwd != session.Spec.Cwd || resource.ValidateSessionID(target.NativeID) != nil {
			return errors.New("invalid retained session target")
		}
		if !target.ReleaseConfirmed {
			reservations++
		}
	}
	for route, target := range session.Recovery.Retired {
		if route >= session.Recovery.Route || target.RuntimeRef == "" || target.RuntimeUID == "" ||
			resource.ValidateSessionID(target.NativeID) != nil {
			return errors.New("invalid retired session target")
		}
		if !target.ReleaseConfirmed {
			reservations++
		}
	}
	if len(sessionNativeIDs(session)) != reservations {
		return errors.New("duplicate native session identity")
	}
	return nil
}

func nativeReservationConflict(candidate, other resource.Session) bool {
	if candidate.Status.SessionID == other.Status.SessionID {
		return false
	}
	ids := sessionNativeIDs(other)
	for native := range sessionNativeIDs(candidate) {
		if _, exists := ids[native]; exists {
			return true
		}
	}
	return false
}

func validSessionIdentity(r resource.Session) bool {
	return fileio.SafeComponent(r.Metadata.Namespace) && fileio.SafeComponent(r.Metadata.Name) &&
		uuid.Validate(r.Status.SessionID) == nil && (r.Status.NativeID == "" || resource.ValidateSessionID(r.Status.NativeID) == nil)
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
		if old.Status.SessionID == r.Status.SessionID || nativeReservationConflict(r, old) {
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
	if !validSessionIdentity(r) || r.Recovery.Route != 0 || len(r.Recovery.Previous) != 0 || len(r.Recovery.Retired) != 0 {
		return r.Metadata, runtime.InvalidArgument("invalid session identity")
	}
	metadata, err := initial(r.Metadata)
	if err != nil {
		return metadata, err
	}
	metadata.UID = r.Status.SessionID
	r.Metadata = metadata
	if err := validateSessionRecord(key(metadata.Namespace, metadata.Name), r); err != nil {
		return metadata, runtime.InvalidArgument(err.Error())
	}
	return metadata, nil
}

func validateSessionRef(ref resource.SessionRef) error {
	if ref.SessionID != "" || ref.NativeID != "" {
		if ref.Namespace != "" || ref.Name != "" || ref.SessionID != "" && ref.NativeID != "" {
			return runtime.InvalidArgument("session reference forms are mutually exclusive")
		}
		if ref.NativeID != "" {
			return resource.ValidateSessionID(ref.NativeID)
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
	if ref.SessionID != "" || ref.NativeID != "" {
		for _, r := range d.Sessions {
			if ref.SessionID != "" && r.Status.SessionID == ref.SessionID ||
				ref.NativeID != "" && r.Status.NativeID == ref.NativeID {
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

const sessionByNativeSQL = "SELECT payload FROM session WHERE session_id = ?"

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
			return querySQLResource[resource.Session](s.sql.conn, "SELECT payload FROM session WHERE uid = ?", ref.SessionID)
		}
		if ref.NativeID != "" {
			return querySQLResource[resource.Session](s.sql.conn, sessionByNativeSQL, ref.NativeID)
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
	if old.Recovery.Route != r.Recovery.Route {
		for _, other := range n.Sessions {
			if nativeReservationConflict(r, other) {
				return r, store.ErrConflict
			}
		}
	}
	n.Sessions[k] = r
	if err := s.commit(n); err != nil {
		return resource.Session{}, err
	}
	return copySession(r)
}

func updatedSession(old, r resource.Session) (resource.Metadata, bool, error) {
	if old.Status.SessionID != r.Status.SessionID {
		return r.Metadata, false, errors.New("session identities are immutable")
	}
	if old.Metadata.ResourceVersion != r.Metadata.ResourceVersion {
		return r.Metadata, false, store.ErrConflict
	}
	if old.Recovery.ImportPending != r.Recovery.ImportPending &&
		(!old.Recovery.ImportPending || r.Status.State != "offline") {
		return r.Metadata, false, runtime.FailedPrecondition("invalid session import transition")
	}
	if !old.Recovery.ImportPending && old.Recovery.ImportedThrough != r.Recovery.ImportedThrough {
		return r.Metadata, false, runtime.FailedPrecondition("committed import prefix is immutable")
	}
	if len(r.Recovery.Retired) > len(old.Recovery.Retired) {
		retired := r.Recovery.Retired[old.Recovery.Route]
		if old.Recovery.ImportPending || r.Recovery.Route != old.Recovery.Route+1 || old.Spec.Cwd != r.Spec.Cwd ||
			retired.RuntimeRef != old.Spec.RuntimeRef || retired.RuntimeUID != old.Recovery.RuntimeUID ||
			retired.NativeID != old.Status.NativeID || retired.ReleaseConfirmed && old.Status.State != "offline" ||
			r.Status.NativeID == "" || r.Status.NativeID == old.Status.NativeID || r.Recovery.RuntimeUID == "" ||
			!fileio.Equal(old.Recovery.Previous, r.Recovery.Previous) {
			return r.Metadata, false, errors.New("invalid fresh session target change")
		}
		for _, prior := range old.Recovery.Retired {
			if prior.NativeID == r.Status.NativeID {
				return r.Metadata, false, store.ErrConflict
			}
		}
		for _, prior := range old.Recovery.Previous {
			if prior.NativeID == r.Status.NativeID {
				return r.Metadata, false, store.ErrConflict
			}
		}
	} else if old.Spec.RuntimeRef != r.Spec.RuntimeRef {
		previous := r.Recovery.Previous[old.Spec.RuntimeRef]
		target, returning := old.Recovery.Previous[r.Spec.RuntimeRef]
		if r.Recovery.Route != old.Recovery.Route+1 || old.Spec.Cwd != r.Spec.Cwd ||
			previous.NativeID != old.Status.NativeID || previous.RuntimeUID != old.Recovery.RuntimeUID ||
			r.Recovery.RuntimeUID == "" || !validSessionIdentity(r) ||
			returning && (target.NativeID != r.Status.NativeID || target.RuntimeUID != r.Recovery.RuntimeUID) {
			return r.Metadata, false, errors.New("invalid session target change")
		}
		for name, saved := range old.Recovery.Previous {
			if name != r.Spec.RuntimeRef && !fileio.Equal(saved, r.Recovery.Previous[name]) {
				return r.Metadata, false, errors.New("unrelated session target changed")
			}
		}
	} else if old.Status.NativeID != r.Status.NativeID || old.Recovery.Route != r.Recovery.Route ||
		!validReleaseUpdates(old.Recovery.Previous, r.Recovery.Previous) {
		return r.Metadata, false, errors.New("session target is immutable outside handoff")
	}
	retiredCount := len(old.Recovery.Retired)
	if _, added := r.Recovery.Retired[old.Recovery.Route]; added {
		retiredCount++
	}
	if len(r.Recovery.Retired) != retiredCount {
		return r.Metadata, false, errors.New("unrelated retired session target changed")
	}
	for route, target := range old.Recovery.Retired {
		saved, ok := r.Recovery.Retired[route]
		if !ok || target.ReleaseConfirmed && !saved.ReleaseConfirmed {
			return r.Metadata, false, errors.New("retired session target changed")
		}
		target.ReleaseConfirmed = saved.ReleaseConfirmed
		if saved != target {
			return r.Metadata, false, errors.New("retired session target changed")
		}
	}
	changed := !fileio.Equal(storedSession(old), storedSession(r))
	// Visibility changes the resource version but not the execution configuration.
	old.Spec.Archived = r.Spec.Archived
	metadata, err := updated(old.Metadata, r.Metadata, old.Recovery.Route != r.Recovery.Route || !fileio.Equal(old.Spec, r.Spec), changed)
	if err != nil {
		return metadata, false, err
	}
	r.Metadata = metadata
	return metadata, changed, validateSessionRecord(key(metadata.Namespace, metadata.Name), r)
}

func validReleaseUpdates(old, next map[string]resource.SessionTarget) bool {
	if len(old) != len(next) {
		return false
	}
	for name, target := range old {
		saved, ok := next[name]
		if !ok || target.ReleaseConfirmed && !saved.ReleaseConfirmed {
			return false
		}
		target.ReleaseConfirmed = saved.ReleaseConfirmed
		if !fileio.Equal(target, saved) {
			return false
		}
	}
	return true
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
