package file

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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
	prefixes, err := s.readProjectedPrefixes()
	if err != nil {
		return err
	}
	for _, prefix := range prefixes {
		if err := s.verifyReadOnlyPrefix(prefix.identity, prefix.position); err != nil {
			return fmt.Errorf("validate Session %s history: %w", prefix.identity.SessionID, err)
		}
	}
	return nil
}

type projectedPrefix struct {
	identity identity
	position walPosition
}

func (s *Store) readProjectedPrefixes() ([]projectedPrefix, error) {
	tx, err := s.readProjection()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Establish the SQL snapshot before walking the bindings. A live writer
	// can publish new bindings while this reader is opening.
	if err := verifyProjectionSchema(tx); err != nil {
		return nil, err
	}
	if err := s.loadIdentities(); err != nil {
		return nil, err
	}
	sessions, err := s.projectedSessions(tx)
	if err != nil {
		return nil, err
	}
	prefixes := make([]projectedPrefix, 0, len(sessions))
	for _, session := range sessions {
		id := session.identity.SessionID
		last, position, err := historyProgress(tx, id)
		if err != nil {
			return nil, err
		}
		var terminal walPosition
		err = tx.QueryRowContext(context.Background(),
			"SELECT position,event_id FROM event WHERE session_id=? ORDER BY position DESC LIMIT 1", id).
			Scan(&terminal.index, &terminal.eventID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err != nil || last == nil || terminal.index != position || terminal.eventID != *last {
			return nil, fmt.Errorf("%w: checkpoint does not match projected rows for Session %q", errProjectionMismatch, id)
		}
		prefixes = append(prefixes, projectedPrefix{session.identity, terminal})
	}
	return prefixes, nil
}

func (s *Store) verifyReadOnlyPrefix(r identity, projected walPosition) error {
	binding, err := walBinding(s.dir, r, false)
	if err != nil {
		return fmt.Errorf("%w: %w", errWALCorrupt, err)
	}
	// The SQL snapshot can lag an active writer. Only inspect frames it
	// already projected, and release the SQL read transaction first.
	state, err := scanWAL(binding, r, projected.index, nil, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", errWALCorrupt, err)
	}
	if state.end < projected.index {
		return projectionAhead(projected.index, state.end)
	}
	if state.last != projected.eventID {
		return fmt.Errorf("%w: projected event ID differs at WAL index %d", errWALCorrupt, projected.index)
	}
	return nil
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
	var claims map[string]uint64
	if !os.IsNotExist(err) {
		claims, err = s.readRebuildClaims(path)
		if err != nil {
			return err
		}
	}
	// Validate authority before replacing derived state, even when that state
	// is missing or unreadable. This pass also restores backlog accounting.
	if err := s.scanStartup(nil); err != nil {
		return err
	}
	for id, position := range claims {
		if end := s.sessions[id].end.index; position > end {
			return fmt.Errorf("validate Session %s history: %w", id, projectionAhead(position, end))
		}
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
	if _, err := s.projectedSessions(tx); err != nil {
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

func (s *Store) projectedSessions(tx *sql.Tx) ([]*historySession, error) {
	rows, err := tx.QueryContext(context.Background(), "SELECT session_id FROM sync_progress UNION SELECT DISTINCT session_id FROM event")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []*historySession
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		session := s.sessions[id]
		if session == nil {
			return nil, missingProjectedBinding(id)
		}
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

func missingProjectedBinding(id string) error {
	return fmt.Errorf("%w: missing WAL binding for projected Session %q", errWALCorrupt, id)
}

func projectionAhead(position, end uint64) error {
	return fmt.Errorf("%w: SQLite has %d, WAL has %d", errProjectionAhead, position, end)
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
			return projectionAhead(position, end.index)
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
