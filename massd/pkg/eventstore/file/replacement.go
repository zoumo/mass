package file

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
)

const stagedProjection = ".history-rebuild.sqlite"

var projectionFiles = [...]string{"", "-journal", "-wal", "-shm"}

// A damaged schema can still describe history. Read each table independently
// so losing one table or a derived index cannot hide the other's claims.
func (s *Store) readRebuildClaims(path string) (_ map[string]uint64, result error) {
	var db *sql.DB
	if s.sql != nil {
		db = s.sql.writer
	} else {
		var err error
		db, err = projectionDB(path, "ro", 1)
		if err != nil {
			return nil, err
		}
		defer func() { result = errors.Join(result, db.Close()) }()
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if invalidProjection(err) {
		return nil, nil // SQLite cannot read either table.
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	claims := make(map[string]uint64)
	for _, table := range []string{"sync_progress", "event"} {
		if err := s.readTableClaims(tx, table, claims); err != nil && !invalidProjection(err) {
			return nil, err
		}
	}
	return claims, nil
}

func (s *Store) readTableClaims(q sqlQueryer, table string, claims map[string]uint64) error {
	ctx := context.Background()
	var hasID, hasPosition, hasLatest bool
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(name='session_id'),0),
		coalesce(max(name='position'),0),coalesce(max(name='latest_position'),0)
		FROM pragma_table_info(?)`, table).Scan(&hasID, &hasPosition, &hasLatest)
	if err != nil || !hasID {
		return err
	}
	positionColumn := "0"
	if hasPosition {
		positionColumn = "position"
	}
	if hasLatest {
		positionColumn = "max(" + positionColumn + ",latest_position)"
	}
	rows, err := q.QueryContext(ctx, "SELECT session_id,"+positionColumn+" FROM "+table+" NOT INDEXED")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var position uint64
		if err := rows.Scan(&id, &position); err != nil {
			return err
		}
		if s.sessions[id] == nil {
			return missingProjectedBinding(id)
		}
		claims[id] = max(claims[id], position)
	}
	return rows.Err()
}

func checkProjectionPaths(path string) error {
	for _, suffix := range projectionFiles {
		if err := fileio.CheckPath(path+suffix, false); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func clearProjectionStage(path string) error {
	if err := checkProjectionPaths(path); err != nil {
		return err
	}
	for _, suffix := range projectionFiles {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// replaceProjection installs a private empty database under the layout lock.
// Its WAL authority has already passed validation. Catch-up starts separately.
func (s *Store) replaceProjection(path, stage string) (result error) {
	defer func() { result = errors.Join(result, clearProjectionStage(stage)) }()
	if err := createProjection(stage); err != nil {
		return err
	}
	f, err := os.OpenFile(stage, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := s.sql.close(); err != nil {
		return err
	}
	s.sql = nil
	for _, suffix := range projectionFiles[1:] {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(stage, path); err != nil {
		return err
	}
	return fileio.SyncDirectory(s.dir)
}
