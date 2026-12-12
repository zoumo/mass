package file

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

func (s *Store) openReadOnly() error {
	if err := s.validateReadOnlyStartup(); err != nil {
		return fmt.Errorf("%w: %w", store.ErrReplicaNotReady, err)
	}
	s.sessions = nil
	return nil
}

func (s *Store) validateReadOnlyStartup() error {
	var err error
	s.sql, err = connectProjection(filepath.Join(s.dir, "history.sqlite"), true)
	if err != nil {
		return err
	}
	tx, err := s.readProjection()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Establish the SQL snapshot before walking the bindings. A live writer
	// can publish new bindings while this reader is opening.
	if err := verifyProjectionSchema(tx); err != nil {
		return err
	}
	if err := s.loadIdentities(); err != nil {
		return err
	}
	return s.verifyProjectionBindings(tx)
}

func (s *Store) startProjection() error {
	path := filepath.Join(s.dir, "history.sqlite")
	if err := checkProjectionPaths(path); err != nil {
		return err
	}
	stage := filepath.Join(s.dir, stagedProjection)
	if err := clearProjectionStage(stage); err != nil {
		return err
	}
	r, err := connectProjection(path, false)
	if err == nil {
		s.sql = r
		err = s.validateStartup()
	}
	if err == nil {
		return nil
	}
	if !invalidProjection(err) && !os.IsNotExist(err) {
		return err
	}
	// Validate authority before replacing derived state, even when that state
	// is missing or unreadable. This pass also restores backlog accounting.
	if err := s.scanStartup(nil); err != nil {
		return err
	}
	if err := s.replaceProjection(path, stage); err != nil {
		return err
	}
	s.sql, err = connectProjection(path, false)
	return err
}

func (s *Store) validateStartup() error {
	ctx := context.Background()
	tx, err := s.sql.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyProjectionSchema(tx); err != nil {
		return err
	}
	if err := s.verifyProjectionBindings(tx); err != nil {
		return err
	}
	var integrity string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("%w: SQLite integrity check: %s", errProjectionMismatch, integrity)
	}
	return s.scanStartup(tx)
}

func (s *Store) verifyProjectionBindings(tx *sql.Tx) error {
	rows, err := tx.QueryContext(context.Background(), "SELECT session_id FROM sync_progress UNION SELECT DISTINCT session_id FROM event")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		session := s.sessions[id]
		if session == nil {
			return fmt.Errorf("%w: missing WAL binding for projected Session %q", errWALCorrupt, id)
		}
		if s.readOnly {
			// Readers use SQLite for history. They only check that the
			// projected Session still has a bound WAL.
			binding, err := walBinding(s.dir, session.identity, false)
			if err == nil {
				err = fileio.CheckPath(filepath.Join(binding, firstWALSegment), false)
			}
			if err != nil {
				return fmt.Errorf("%w: projected Session %q: %w", errWALCorrupt, id, err)
			}
		}
	}
	return rows.Err()
}

func (s *Store) scanStartup(tx *sql.Tx) error {
	for _, session := range s.sessions {
		if err := s.scanSession(session, tx); err != nil {
			return fmt.Errorf("validate Session %s history: %w", session.identity.SessionID, err)
		}
	}
	return nil
}

func (s *Store) scanSession(session *historySession, tx *sql.Tx) (result error) {
	log, err := openSessionWAL(s.dir, session.identity, 0)
	if err != nil {
		// Missing bound WAL is authority loss, even if the SQLite copy is valid.
		return fmt.Errorf("%w: %w", errWALCorrupt, err)
	}
	defer func() { result = errors.Join(result, log.close()) }()
	end, err := log.confirmed()
	if err != nil {
		return err
	}
	var position uint64
	if tx != nil {
		last, pos, err := historyProgress(tx, session.identity.SessionID)
		if err != nil {
			return err
		}
		position = pos
		if position > end.index {
			return fmt.Errorf("%w: SQLite has %d, WAL has %d", errProjectionAhead, position, end.index)
		}
		if err := verifyStartupRows(tx, session.identity.SessionID, log, position, last); err != nil {
			return err
		}
	}
	var backlogBytes int64
	for i := position + 1; i <= end.index; i++ {
		_, payload, err := log.read(i)
		if err != nil {
			return err
		}
		backlogBytes += int64(len(payload))
	}
	session.end, session.durable, session.projected, session.backlog = end, end, position, backlogBytes
	return nil
}

func verifyStartupRows(tx *sql.Tx, id string, log *sessionWAL, position uint64, checkpoint *string) error {
	rows, err := tx.QueryContext(context.Background(),
		"SELECT position,event_id,type,payload FROM event WHERE session_id=? ORDER BY position", id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var index uint64
	var last string
	for rows.Next() {
		var got uint64
		var kind string
		var payload []byte
		if err := rows.Scan(&got, &last, &kind, &payload); err != nil {
			return err
		}
		index++
		if got != index || got > position {
			return fmt.Errorf("%w: unexpected row position %d", errProjectionMismatch, got)
		}
		e, raw, err := log.read(got)
		if err != nil {
			return err
		}
		if last != e.EventID || kind != e.Type() || !bytes.Equal(payload, raw) {
			return fmt.Errorf("%w: row %d differs from WAL", errProjectionMismatch, got)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if index != position || checkpoint != nil && last != *checkpoint {
		return fmt.Errorf("%w: checkpoint does not match projected rows", errProjectionMismatch)
	}
	return nil
}
