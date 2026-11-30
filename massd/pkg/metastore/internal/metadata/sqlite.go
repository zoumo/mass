package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "embed"
	_ "modernc.org/sqlite"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
)

const (
	previousAuthorityFormat = 2
	authorityFormat         = 3
	authorityFile           = "metadata-authority.sqlite"
	authorityMarker         = ".metadata-sqlite.json"
)

//go:embed migrations/003_authority.sql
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
	tx   *sql.Tx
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
		return s.refreshSQL(authorityFormat)
	}
	format, err := readAuthorityMarker(marker)
	if err != nil {
		return err
	}
	if err := s.sql.connect(ctx, path, s.readOnly); err != nil {
		return err
	}
	return s.refreshSQL(format)
}

func readAuthorityMarker(path string) (int, error) {
	var identity authorityIdentity
	if err := fileio.ReadJSON(path, &identity); err != nil || identity.Format == 0 {
		return 0, &SQLiteFormatError{"missing or invalid SQLite authority identity; explicit verification required"}
	}
	if identity.Format != previousAuthorityFormat && identity.Format != authorityFormat {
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
	if _, err = tx.ExecContext(ctx, authorityDDL); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO authority VALUES(?,?)", authorityFormat, uuid.NewString()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return fileio.SyncDirectory(s.dir)
}

func (s *Store) refreshSQL(markerFormat int) error {
	ctx := context.Background()
	tx, err := s.sql.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.readSQL(ctx, tx, markerFormat); err != nil {
		return err
	}
	if err := checkSQLVersionColumns(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) beginSQL() error {
	ctx := context.Background()
	tx, err := s.sql.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	s.sql.tx = tx
	return s.readSQL(ctx, tx, authorityFormat)
}

func (s *Store) rollbackSQL() {
	if s.sql != nil && s.sql.tx != nil {
		_ = s.sql.tx.Rollback()
		s.sql.tx = nil
	}
}

func (s *Store) commitSQL(next snapshot) error {
	tx := s.sql.tx
	if tx == nil {
		return errors.New("metadata transaction required")
	}
	if err := s.syncMetadata(tx, next, s.data); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		s.uncertain = true
		return fmt.Errorf("outcome_unknown: metadata authority commit: %w", err)
	}
	s.data = next
	return nil
}

func (s *Store) syncMetadata(tx *sql.Tx, next, previous snapshot) error {
	ctx := context.Background()
	// Replace only changed resource rows.
	for name := range previous.Runtimes {
		if _, exists := next.Runtimes[name]; !exists {
			if _, err := tx.ExecContext(ctx, "DELETE FROM runtime WHERE name = ?", name); err != nil {
				return err
			}
		}
	}
	for k, old := range previous.Sessions {
		current, exists := next.Sessions[k]
		if exists && current.Status.SessionID == old.Status.SessionID {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM session WHERE key = ?", k); err != nil {
			return err
		}
	}
	for name, r := range next.Runtimes {
		if old, exists := previous.Runtimes[name]; exists && fileio.Equal(old, r) {
			continue
		}
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO runtime (name, type, state, payload, resource_version)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET type = excluded.type, state = excluded.state,
				payload = excluded.payload, resource_version = excluded.resource_version`,
			name, r.Spec.Type, r.Status.State, b, r.Metadata.ResourceVersion)
		if err != nil {
			return err
		}
	}
	for k, r := range next.Sessions {
		if old, exists := previous.Sessions[k]; exists && fileio.Equal(old, r) {
			continue
		}
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO session
			(key, session_id, namespace, name, runtime_ref, state, archived, payload, resource_version)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET session_id = excluded.session_id, namespace = excluded.namespace,
				name = excluded.name, runtime_ref = excluded.runtime_ref, state = excluded.state,
				archived = excluded.archived, payload = excluded.payload, resource_version = excluded.resource_version`,
			k, r.Status.SessionID, r.Metadata.Namespace, r.Metadata.Name, r.Spec.RuntimeRef, string(r.Status.State),
			r.Archived, b, r.Metadata.ResourceVersion)
		if err != nil {
			return err
		}
	}
	return nil
}
