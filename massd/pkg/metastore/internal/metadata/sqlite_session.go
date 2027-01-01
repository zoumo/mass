package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func (s *Store) createSessionSQL(r resource.Session) (resource.Session, error) {
	ctx := context.Background()
	tx, err := s.beginSQLWrite(ctx)
	if err != nil {
		return r, err
	}
	defer func() { _ = tx.Rollback() }()

	r.Metadata, err = initialSession(r)
	if err != nil {
		return r, err
	}
	if err := checkNativeReservationSQL(ctx, tx, r); err != nil {
		return resource.Session{}, err
	}
	record, payload, err := encodeSQLRecord(storedSession(r))
	if err != nil {
		return resource.Session{}, err
	}
	saved := resource.Session(record)
	m := saved.Metadata
	_, err = tx.ExecContext(ctx, `INSERT INTO session
		(key, uid, namespace, name, runtime_ref, state, archived, payload, resource_version, session_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		key(m.Namespace, m.Name), saved.Status.SessionID, m.Namespace, m.Name, saved.Spec.RuntimeRef,
		saved.Status.State, saved.Spec.Archived, payload, m.ResourceVersion, saved.Status.NativeID)
	if err != nil {
		return resource.Session{}, mapSQLUniqueConflict(err)
	}
	if err := s.commitSQLWrite(tx); err != nil {
		return resource.Session{}, err
	}
	return saved, nil
}

func checkNativeReservationSQL(ctx context.Context, tx *sql.Tx, candidate resource.Session) error {
	return checkSessionRecordsSQL(ctx, tx, func(session resource.Session) error {
		if nativeReservationConflict(candidate, session) {
			return store.ErrConflict
		}
		return nil
	})
}

func checkSessionRecordsSQL(ctx context.Context, tx *sql.Tx, check func(resource.Session) error) error {
	rows, err := tx.QueryContext(ctx, "SELECT "+sessionSQLColumns+", resource_version FROM session")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		key, session, err := scanSessionSQL(rows, true)
		if err != nil {
			return err
		}
		if err := validateSessionRecord(key, session); err != nil {
			return err
		}
		if err := check(session); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) updateSessionSQL(r resource.Session) (resource.Session, error) {
	ctx := context.Background()
	tx, err := s.beginSQLWrite(ctx)
	if err != nil {
		return r, err
	}
	defer func() { _ = tx.Rollback() }()

	ref := resource.SessionRef{Namespace: r.Metadata.Namespace, Name: r.Metadata.Name}
	old, err := readSessionSQL(ctx, tx, ref)
	if err != nil {
		return r, err
	}
	version := r.Metadata.ResourceVersion
	var changed bool
	r.Metadata, changed, err = updatedSession(old, r)
	if err != nil {
		return r, err
	}
	if !changed {
		return old, nil
	}
	if r.Recovery.Route != old.Recovery.Route {
		if err := checkNativeReservationSQL(ctx, tx, r); err != nil {
			return r, err
		}
	}
	record, payload, err := encodeSQLRecord(storedSession(r))
	if err != nil {
		return resource.Session{}, err
	}
	saved := resource.Session(record)
	err = execSQLVersioned(ctx, tx, `UPDATE session SET runtime_ref = ?, state = ?, archived = ?, payload = ?, resource_version = ?, session_id = NULLIF(?, '')
		WHERE key = ? AND resource_version = ?`,
		saved.Spec.RuntimeRef, saved.Status.State, saved.Spec.Archived, payload, saved.Metadata.ResourceVersion, saved.Status.NativeID,
		key(ref.Namespace, ref.Name), version)
	if err != nil {
		return resource.Session{}, mapSQLUniqueConflict(err)
	}
	if err := s.commitSQLWrite(tx); err != nil {
		return resource.Session{}, err
	}
	return saved, nil
}

func (s *Store) deleteSessionSQL(ref resource.SessionRef, version string) error {
	ctx := context.Background()
	tx, err := s.beginSQLWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := validateSessionRef(ref); err != nil {
		return err
	}
	r, err := readSessionSQL(ctx, tx, ref)
	if err != nil {
		return err
	}
	if err := canDeleteSession(r, version); err != nil {
		return err
	}
	if err := execSQLVersioned(ctx, tx, "DELETE FROM session WHERE key = ? AND resource_version = ?",
		key(r.Metadata.Namespace, r.Metadata.Name), version); err != nil {
		return err
	}
	return s.commitSQLWrite(tx)
}

func readSessionSQL(ctx context.Context, tx *sql.Tx, ref resource.SessionRef) (resource.Session, error) {
	const selectSession = "SELECT " + sessionSQLColumns + ", resource_version FROM session"
	var row *sql.Row
	if ref.SessionID != "" {
		row = tx.QueryRowContext(ctx, selectSession+" WHERE uid = ?", ref.SessionID)
	} else if ref.NativeID != "" {
		row = tx.QueryRowContext(ctx, selectSession+" WHERE session_id = ?", ref.NativeID)
	} else {
		row = tx.QueryRowContext(ctx, selectSession+" WHERE namespace = ? AND name = ?", ref.Namespace, ref.Name)
	}
	k, r, err := scanSessionSQL(row, true)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return resource.Session{}, store.ErrNotFound
	case err != nil:
		return resource.Session{}, err
	}
	if err := validateSessionRecord(k, r); err != nil {
		return resource.Session{}, fmt.Errorf("session %q: %w", k, err)
	}
	return r, nil
}
