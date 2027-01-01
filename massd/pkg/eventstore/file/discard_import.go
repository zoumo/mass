package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
)

const discardSuffix = ".discarded-import"

func discardUID(name string) bool {
	parsed, err := uuid.Parse(name)
	return err == nil && parsed.String() == name
}

func (s *Store) DiscardImportHistory(namespace, name, uid string) error {
	if !discardUID(uid) || !fileio.SafeComponent(namespace) || !fileio.SafeComponent(name) {
		return errors.New("invalid imported history identity")
	}
	s.gate.Lock()
	defer s.gate.Unlock()
	if err := s.usable(true); err != nil {
		return err
	}
	layout, err := s.layoutLock(true)
	if err != nil {
		return err
	}
	defer layout.Close()
	id := identity{Namespace: namespace, Name: name, SessionID: uid}
	session := s.session(uid)
	if session != nil {
		if session.identity != id {
			return errors.New("import history identity mismatch")
		}
		session.mu.Lock()
		defer session.mu.Unlock()
		session.projectionMu.Lock()
		session.discarding = true
		session.projectionMu.Unlock()
		if session.log != nil {
			if err := session.closeWAL(); err != nil {
				return err
			}
		}
	}
	if err := s.removeImportProjection(uid); err != nil {
		return err
	}
	if err := s.removeImportBinding(id); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.sessions, uid)
	s.mu.Unlock()
	s.notifyProjection()
	return nil
}

func (s *Store) removeImportProjection(uid string) error {
	ctx := context.Background()
	tx, err := s.sql.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM event WHERE session_id=?", uid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sync_progress WHERE session_id=?", uid); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) removeImportBinding(id identity) error {
	binding, err := walBinding(s.dir, id, false)
	staged := filepath.Join(s.dir, "sessions", id.Namespace, id.Name, "eventlogs", id.SessionID+discardSuffix)
	if err == nil {
		if err := os.Rename(binding, staged); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := fileio.CheckPath(staged, true); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	parent := filepath.Dir(staged)
	if err := fileio.SyncDirectory(parent); err != nil {
		return err
	}
	if err := os.RemoveAll(staged); err != nil {
		return err
	}
	return fileio.SyncDirectory(parent)
}

func discardedImportBinding(name string) bool {
	uid, marked := strings.CutSuffix(name, discardSuffix)
	return marked && discardUID(uid)
}
