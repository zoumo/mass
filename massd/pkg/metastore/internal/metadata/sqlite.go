package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "embed"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zoumo/mass/massd/pkg/internal/cursorkeys"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

const (
	previousAuthorityFormat = 2
	legacyAuthorityFormat   = 3
	sessionUIDFormat        = 5
	authorityFormat         = 6
	authorityFile           = "metadata-authority.sqlite"
	authorityMarker         = ".metadata-sqlite.json"
)

const (
	sessionRuntimeNameIndexDDL = `CREATE INDEX IF NOT EXISTS session_runtime_name ON session(runtime_ref, namespace, name);`
	sessionNativeIDIndexDDL    = `CREATE UNIQUE INDEX session_native_id ON session(session_id) WHERE session_id IS NOT NULL`
)

//go:embed migrations/005_authority.sql
var authorityDDL string

type authorityIdentity struct {
	Format int `json:"format"`
}

// SQLiteFormatError is a format diagnostic that is safe to report at startup.
type SQLiteFormatError struct {
	message string
}

func (e *SQLiteFormatError) Error() string { return e.message }

// This database is the resource authority, never a disposable projection.
type database struct {
	db   *sql.DB
	conn *sql.Conn
}

func (d *database) close() error {
	if d == nil {
		return nil
	}
	var err error
	if d.conn != nil {
		err = d.conn.Close()
	}
	if d.db != nil {
		err = errors.Join(err, d.db.Close())
	}
	return err
}

//nolint:contextcheck // Store initialization uses the metadata store lifetime, not a request.
func OpenSQLite(dir string, readOnly bool) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("absolute data directory required")
	}
	if !readOnly {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	if err := fileio.CheckPath(dir, true); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, readOnly: readOnly, sql: &database{}}
	if !readOnly {
		var err error
		s.lock, err = acquireWriter(dir)
		if err != nil {
			return nil, err
		}
	}
	if err := s.openSQL(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func (s *Store) openSQL() error {
	path := filepath.Join(s.dir, authorityFile)
	err := fileio.CheckPath(path, false)
	fresh := os.IsNotExist(err)
	if err != nil && !fresh {
		return err
	}
	ctx := context.Background()
	marker := filepath.Join(s.dir, authorityMarker)
	if fresh {
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			return &SQLiteFormatError{"SQLite authority is missing; restore authoritative backup, do not rebuild"}
		}
		if s.readOnly {
			return os.ErrNotExist
		}
		if _, err := os.Lstat(filepath.Join(s.dir, "metadata.sqlite")); !os.IsNotExist(err) {
			return errors.New("legacy metadata.sqlite requires explicit migration to SQLite authority")
		}
		// Refuse a directory owned by the file MetaStore, even when its
		// identity marker is missing or a commit is still pending.
		for _, name := range []string{".store.json", ".pending.json", "runtime.jsonl", "session_index.jsonl"} {
			if _, err := os.Lstat(filepath.Join(s.dir, name)); !os.IsNotExist(err) {
				return errors.New("existing file metadata requires explicit migration to SQLite authority")
			}
		}
		if err := s.walkSessions(func(path, _, _ string) error {
			if _, err := os.Lstat(filepath.Join(path, "state.json")); !os.IsNotExist(err) {
				return errors.New("existing Session metadata requires explicit migration")
			}
			return nil
		}); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := s.loadCursorKey(); err != nil {
			return err
		}
		if err := fileio.AtomicFile(marker, authorityIdentity{Format: authorityFormat}); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := s.sql.connect(ctx, path, false); err != nil {
			return err
		}
		if err := s.initializeSQL(ctx); err != nil {
			return err
		}
		return s.validateSQL(ctx, authorityFormat, false)
	}
	format, err := readAuthorityMarker(marker)
	if err != nil {
		return err
	}
	if format == sessionUIDFormat {
		return &SQLiteFormatError{"SQLite authority format 5 requires offline migrate-metastore before opening"}
	}
	if format != authorityFormat {
		return &SQLiteFormatError{fmt.Sprintf("unsupported SQLite authority identity format %d; use a new data directory", format)}
	}
	if err := s.loadCursorKey(); err != nil {
		return err
	}
	if err := s.sql.connect(ctx, path, s.readOnly); err != nil {
		return err
	}
	return s.validateSQL(ctx, format, !s.readOnly)
}

func (s *Store) loadCursorKey() error {
	keys, err := cursorkeys.Load(s.dir, s.readOnly)
	if err == nil {
		s.cursorKey = keys.SessionList
	}
	return err
}

func readAuthorityMarker(path string) (int, error) {
	var identity authorityIdentity
	if err := fileio.ReadJSON(path, &identity); err != nil || identity.Format == 0 {
		return 0, &SQLiteFormatError{"missing or invalid SQLite authority identity; explicit verification required"}
	}
	if identity.Format != previousAuthorityFormat && identity.Format != legacyAuthorityFormat && identity.Format != sessionUIDFormat && identity.Format != authorityFormat {
		return 0, &SQLiteFormatError{fmt.Sprintf("unsupported SQLite authority identity format %d; use a new data directory", identity.Format)}
	}
	return identity.Format, nil
}

func (d *database) connect(ctx context.Context, path string, readOnly bool) error {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Set("mode", "rw")
		// Wait for the writer lock before reading versions. Upgrading a
		// deferred read can return SQLITE_BUSY without honoring busy_timeout.
		q.Set("_txlock", "immediate")
	}
	u.RawQuery = q.Encode()
	var err error
	d.db, err = sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	d.db.SetMaxOpenConns(1)
	d.conn, err = d.db.Conn(ctx)
	if err != nil {
		return err
	}
	_, err = d.conn.ExecContext(ctx, `PRAGMA busy_timeout=5000; PRAGMA synchronous=FULL; PRAGMA cache_size=-2048; PRAGMA temp_store=FILE;`)
	return err
}

func (s *Store) initializeSQL(ctx context.Context) error {
	tx, err := s.sql.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, authorityDDL+sessionNativeIDIndexDDL+";"+sessionRuntimeNameIndexDDL); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO authority VALUES(?)", authorityFormat); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return fileio.SyncDirectory(s.dir)
}

func (s *Store) validateSQL(ctx context.Context, markerFormat int, installRuntimeIndex bool) error {
	tx, err := s.sql.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: !installRuntimeIndex})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := validateSQLAuthority(ctx, tx, markerFormat); err != nil {
		return err
	}
	if installRuntimeIndex {
		if _, err := tx.ExecContext(ctx, sessionRuntimeNameIndexDDL); err != nil {
			return fmt.Errorf("install SQLite Session Runtime index: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		if installRuntimeIndex {
			return fmt.Errorf("commit SQLite Session Runtime index: %w", err)
		}
		return err
	}
	return nil
}

// The caller holds the Store mutex through commit or rollback.
func (s *Store) beginSQLWrite(ctx context.Context) (*sql.Tx, error) {
	if err := s.usable(true); err != nil {
		return nil, err
	}
	return s.sql.conn.BeginTx(ctx, nil)
}

func (s *Store) commitSQLWrite(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		s.uncertain = true
		return fmt.Errorf("outcome_unknown: metadata authority commit: %w", err)
	}
	return nil
}

// Conditional writes first verify that the target exists in the transaction.
func execSQLVersioned(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return store.ErrConflict
	}
	return nil
}

func mapSQLUniqueConflict(err error) error {
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok {
		switch sqliteErr.Code() {
		case sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_UNIQUE:
			return store.ErrConflict
		}
	}
	return err
}
