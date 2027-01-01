package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

const addNativeSessionIDColumn = `
	ALTER TABLE session RENAME COLUMN session_id TO uid;
	ALTER TABLE session ADD COLUMN session_id TEXT CHECK (session_id <> '');
`

func MigrateSQLite(ctx context.Context, dir string) (result error) {
	if !filepath.IsAbs(dir) {
		return errors.New("absolute data directory required")
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if err := fileio.CheckPath(dir, true); err != nil {
		return err
	}
	path := filepath.Join(dir, authorityFile)
	if err := fileio.CheckPath(path, false); err != nil {
		return fmt.Errorf("migration requires an existing SQLite MetaStore authority: %w", err)
	}
	lock, err := acquireWriter(dir)
	if err != nil {
		return err
	}
	s := &Store{dir: dir, lock: lock, sql: &database{}}
	defer func() { result = errors.Join(result, s.Close()) }()

	marker := filepath.Join(dir, authorityMarker)
	markerFormat, err := readAuthorityMarker(marker)
	if err != nil {
		return err
	}
	if err := s.sql.connect(ctx, path, false); err != nil {
		return err
	}
	if markerFormat == authorityFormat {
		if err := s.loadCursorKey(); err != nil {
			return err
		}
		return s.validateSQL(ctx, markerFormat, false)
	}
	if markerFormat == sessionUIDFormat {
		if err := s.loadCursorKey(); err != nil {
			return err
		}
		if err := upgradeNativeSessionIDs(ctx, s.sql.conn); err != nil {
			return err
		}
		if err := fileio.AtomicFile(marker, authorityIdentity{Format: authorityFormat}); err != nil {
			return fmt.Errorf("finish SQLite authority marker update by rerunning migration: %w", err)
		}
		return nil
	}
	if err := migrateSQL(ctx, s.sql.conn, markerFormat); err != nil {
		return err
	}
	// SQLite commits before the marker changes. A retry validates the new
	// authority before completing a previously interrupted marker update.
	if markerFormat == previousAuthorityFormat {
		if err := fileio.AtomicFile(marker, authorityIdentity{Format: legacyAuthorityFormat}); err != nil {
			return fmt.Errorf("finish SQLite authority marker update by rerunning migration: %w", err)
		}
		return nil
	}
	// A prior rename might have succeeded before its directory sync failed.
	return fileio.SyncDirectory(dir)
}

func readLegacySQLAuthority(ctx context.Context, tx *sql.Tx) (format int, cursorKey string, err error) {
	var count int
	err = tx.QueryRowContext(ctx, "SELECT format, cursor_key, (SELECT count(*) FROM authority) FROM authority").
		Scan(&format, &cursorKey, &count)
	if err != nil {
		return 0, "", fmt.Errorf("invalid metadata authority: %w", err)
	}
	if count != 1 || cursorKey == "" {
		return 0, "", errors.New("invalid metadata authority identity record")
	}
	return format, cursorKey, nil
}

func migrateSQL(ctx context.Context, conn *sql.Conn, markerFormat int) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	format, cursorKey, err := readLegacySQLAuthority(ctx, tx)
	if err != nil {
		return err
	}
	switch {
	case format == previousAuthorityFormat && markerFormat == previousAuthorityFormat:
		if err := upgradeSQL(ctx, tx, cursorKey); err != nil {
			return err
		}
	case format != legacyAuthorityFormat:
		return fmt.Errorf("unsupported SQLite authority format combination: marker is %d, database is %d", markerFormat, format)
	}
	if err := checkSQLVersionColumns(ctx, tx); err != nil {
		return err
	}
	if _, err := readSQLSnapshot(ctx, tx, legacyAuthorityFormat); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("SQLite authority migration commit failed; rerun migration to verify the result: %w", err)
	}
	return nil
}

func upgradeSQL(ctx context.Context, tx *sql.Tx, cursorKey string) error {
	data, err := readSQLSnapshot(ctx, tx, previousAuthorityFormat)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE runtime ADD COLUMN resource_version TEXT;
		ALTER TABLE session ADD COLUMN resource_version TEXT;`); err != nil {
		return err
	}
	for name, row := range data.Runtimes {
		if _, err := tx.ExecContext(ctx, "UPDATE runtime SET resource_version = ? WHERE name = ?", row.Metadata.ResourceVersion, name); err != nil {
			return err
		}
	}
	for key, row := range data.Sessions {
		if _, err := tx.ExecContext(ctx, "UPDATE session SET resource_version = ? WHERE key = ?", row.Metadata.ResourceVersion, key); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		ALTER TABLE runtime ALTER COLUMN resource_version SET NOT NULL;
		ALTER TABLE session ALTER COLUMN resource_version SET NOT NULL;`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE authority SET format = ?", legacyAuthorityFormat); err != nil {
		return err
	}
	format, savedKey, err := readLegacySQLAuthority(ctx, tx)
	if err != nil {
		return err
	}
	if format != legacyAuthorityFormat || savedKey != cursorKey {
		return errors.New("SQLite authority identity changed unexpectedly during migration")
	}
	return nil
}

func upgradeNativeSessionIDs(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var format int
	if err := tx.QueryRowContext(ctx, "SELECT format FROM authority").Scan(&format); err != nil {
		return err
	}
	switch format {
	case sessionUIDFormat:
		if _, err := tx.ExecContext(ctx, addNativeSessionIDColumn); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session SET session_id = NULLIF(json_extract(CAST(payload AS TEXT), '$.status.nativeId'), '')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, sessionNativeIDIndexDDL); err != nil {
			if errors.Is(mapSQLUniqueConflict(err), store.ErrConflict) {
				return fmt.Errorf("duplicate native session identity: %w", store.ErrConflict)
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE authority SET format = ?", authorityFormat); err != nil {
			return err
		}
	case authorityFormat:
	default:
		return &SQLiteFormatError{fmt.Sprintf("unsupported SQLite authority format combination: marker is %d, database is %d", sessionUIDFormat, format)}
	}
	if err := validateSQLAuthority(ctx, tx, authorityFormat); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("SQLite authority migration commit failed; rerun migration to verify the result: %w", err)
	}
	return nil
}

func checkSQLVersionColumns(ctx context.Context, tx *sql.Tx) error {
	const versionColumn = `name = 'resource_version' AND type = 'TEXT' AND "notnull" = 1`
	for _, table := range []string{"runtime", "session"} {
		var present bool
		query := "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE " + versionColumn + ")"
		if err := tx.QueryRowContext(ctx, query, table).Scan(&present); err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("missing NOT NULL resource_version text column in %s", table)
		}
	}
	return nil
}
