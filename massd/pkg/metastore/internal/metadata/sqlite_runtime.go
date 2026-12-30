package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func (s *Store) createRuntimeSQL(r resource.Runtime) (resource.Runtime, error) {
	ctx := context.Background()
	tx, err := s.beginSQLWrite(ctx)
	if err != nil {
		return r, err
	}
	defer func() { _ = tx.Rollback() }()

	r.Metadata, err = initialRuntime(r.Metadata)
	if err != nil {
		return r, err
	}
	saved, payload, err := encodeSQLRecord(r)
	if err != nil {
		return resource.Runtime{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO runtime (name, type, state, payload, resource_version)
		VALUES (?, ?, ?, ?, ?)`,
		saved.Metadata.Name, saved.Spec.Type, saved.Status.State, payload, saved.Metadata.ResourceVersion)
	if err != nil {
		return resource.Runtime{}, mapSQLUniqueConflict(err)
	}
	if err := s.commitSQLWrite(tx); err != nil {
		return resource.Runtime{}, err
	}
	return saved, nil
}

func (s *Store) updateRuntimeSQL(r resource.Runtime) (resource.Runtime, error) {
	ctx := context.Background()
	tx, err := s.beginSQLWrite(ctx)
	if err != nil {
		return r, err
	}
	defer func() { _ = tx.Rollback() }()

	old, err := readRuntimeSQL(ctx, tx, r.Metadata.Name)
	if err != nil {
		return r, err
	}
	version := r.Metadata.ResourceVersion
	changed := !fileio.Equal(old, r)
	r.Metadata, err = updated(old.Metadata, r.Metadata, !fileio.Equal(old.Spec, r.Spec), changed)
	if err != nil {
		return r, err
	}
	if !changed {
		return old, nil
	}
	saved, payload, err := encodeSQLRecord(r)
	if err != nil {
		return resource.Runtime{}, err
	}
	err = execSQLVersioned(ctx, tx, `UPDATE runtime SET type = ?, state = ?, payload = ?, resource_version = ?
		WHERE name = ? AND resource_version = ?`,
		saved.Spec.Type, saved.Status.State, payload, saved.Metadata.ResourceVersion, saved.Metadata.Name, version)
	if err != nil {
		return resource.Runtime{}, err
	}
	if err := s.commitSQLWrite(tx); err != nil {
		return resource.Runtime{}, err
	}
	return saved, nil
}

func (s *Store) deleteRuntimeSQL(name, version string) error {
	ctx := context.Background()
	tx, err := s.beginSQLWrite(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	saved, err := readRuntimeSQL(ctx, tx, name)
	if err != nil {
		return err
	}
	if saved.Metadata.ResourceVersion != version {
		return store.ErrConflict
	}
	if err := checkSessionRecordsSQL(ctx, tx, func(session resource.Session) error {
		if sessionReferencesRuntime(session, name) {
			return runtime.FailedPrecondition("runtime has persistent session references")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := execSQLVersioned(ctx, tx, "DELETE FROM runtime WHERE name = ? AND resource_version = ?", name, version); err != nil {
		return err
	}
	return s.commitSQLWrite(tx)
}

func readRuntimeSQL(ctx context.Context, tx *sql.Tx, name string) (resource.Runtime, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+runtimeSQLColumns+", resource_version FROM runtime WHERE name = ?", name)
	key, r, err := scanRuntimeSQL(row, true)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return resource.Runtime{}, store.ErrNotFound
	case err != nil:
		return resource.Runtime{}, err
	}
	if err := validateRuntimeRecord(key, r); err != nil {
		return resource.Runtime{}, fmt.Errorf("runtime %q: %w", key, err)
	}
	return r, nil
}
