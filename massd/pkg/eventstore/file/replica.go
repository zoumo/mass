package file

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

// One connection owns the event-only disk projection. No metadata database is
// attached; a transaction commits event rows and progress together.
const (
	eventSchema     = "CREATE TABLE event (session_id TEXT NOT NULL, position INTEGER NOT NULL, event_id TEXT NOT NULL, type TEXT NOT NULL, payload BLOB NOT NULL, PRIMARY KEY(session_id,position), UNIQUE(session_id,event_id))"
	typeIndexSchema = "CREATE INDEX event_type ON event(session_id,type,position)"
	progressSchema  = "CREATE TABLE sync_progress (session_id TEXT PRIMARY KEY, event_id TEXT, file_count INTEGER NOT NULL, file_end INTEGER NOT NULL, file_hash TEXT NOT NULL)"
)

var (
	errProjectionMismatch = errors.New("event SQL projection differs from authority")
	errProjectionWrite    = errors.New("unverified SQLite write")
)

type replicas struct {
	db          *sql.DB
	conn        *sql.Conn
	temporary   string
	version     int64
	hasTriggers bool
	fileInfo    os.FileInfo
}

func (r *replicas) close() error {
	if r == nil {
		return nil
	}
	var err error
	if r.conn != nil {
		err = r.conn.Close()
	}
	if r.db != nil {
		err = errors.Join(err, r.db.Close())
	}
	if r.temporary != "" {
		err = errors.Join(err, os.RemoveAll(r.temporary))
	}
	return err
}

func (s *Store) openReplicas() error {
	if err := s.sql.close(); err != nil {
		return err
	}
	s.sql = nil
	dir := s.dir
	r := &replicas{}
	if s.readOnly {
		var err error
		dir, err = os.MkdirTemp("", "mass-replicas-*")
		if err != nil {
			return err
		}
		r.temporary = dir
	}
	s.sql = r // Open failure is cleaned up by Store.Close.
	// These fixed names contain only disposable derived data. Reject symlinks and
	// nonregular entries rather than following or recursively removing user paths.
	for _, name := range []string{"history.sqlite"} {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
			path := filepath.Join(dir, name+suffix)
			if err := fileio.CheckPath(path, false); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	// Precreate with private permissions, independent of the driver's default mode.
	for _, name := range []string{"history.sqlite"} {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	var err error
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "history.sqlite")}).String()
	r.db, err = sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	r.db.SetMaxOpenConns(1)
	r.conn, err = r.db.Conn(context.Background())
	if err != nil {
		return err
	}
	_, err = r.conn.ExecContext(context.Background(), `
 PRAGMA main.journal_mode=DELETE;
 PRAGMA main.synchronous=FULL;
 PRAGMA main.cache_size=-2048;
 PRAGMA temp_store=FILE;
 `+eventSchema+";"+typeIndexSchema+";"+progressSchema+";")
	if err != nil {
		return err
	}
	r.fileInfo, err = os.Stat(filepath.Join(dir, "history.sqlite"))
	if err != nil {
		return err
	}
	return r.conn.QueryRowContext(context.Background(), "PRAGMA data_version").Scan(&r.version)
}

func insertEvent(tx *sql.Tx, id string, position int, e events.SessionEvent, line []byte) error {
	_, err := tx.ExecContext(context.Background(), "INSERT INTO event VALUES(?,?,?,?,?)", id, position, e.EventID, e.Type(), line)
	return err
}

func (s *Store) loadHistories() error {
	if err := s.openReplicas(); err != nil {
		return err
	}
	if err := s.seedProgress(); err != nil {
		return err
	}
	indexes := make(map[string]*historyIndex, len(s.identities))
	for _, r := range s.identities {
		index := emptyHistory()
		f, err := openHistory(s.historyPath(r), os.O_RDONLY)
		if err != nil {
			return err
		}
		err = s.restoreHistory(f, r, index)
		if err == nil {
			err = s.checkCommit(r, index)
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		indexes[r.SessionID] = index
	}
	s.histories = indexes
	return nil
}

// Validate every committed public history before extending any recovery tail.
// For Reconcile, also compare the original process checkpoints before mutation.
// SQL supplies bounded identity validation; only one checkpoint per Session is
// retained. Driver-private recovery validation remains outside Store.
func (s *Store) restoreBeforeAppend(intent appendIntent) (*historyIndex, error) {
	if intent.Offset < 0 {
		return nil, errors.New("invalid append offset")
	}
	if err := s.openReplicas(); err != nil {
		return nil, err
	}
	if err := s.seedProgress(); err != nil {
		return nil, err
	}
	var target *historyIndex
	for _, r := range s.identities {
		f, err := openHistory(s.historyPath(r), os.O_RDONLY)
		if err != nil {
			return nil, err
		}
		err = func() error {
			var reader io.Reader = f
			if r.SessionID == intent.SessionID {
				reader = io.NewSectionReader(f, 0, intent.Offset)
			}
			if old := s.histories[r.SessionID]; old != nil {
				prefix, e := scanHistory(io.NewSectionReader(f, 0, old.End), r)
				if e != nil || prefix.End != old.End || prefix.Hash != old.Hash {
					return errors.New("committed history prefix changed or missing")
				}
			}
			index := emptyHistory()
			if e := s.restoreHistory(reader, r, index); e != nil {
				return e
			}
			if r.SessionID == intent.SessionID {
				if err := s.checkPendingCommit(f, r, intent, index); err != nil {
					return err
				}
				target = index
			} else if err := s.checkCommit(r, index); err != nil {
				return err
			}
			return nil
		}()
		if err := errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	if target == nil {
		return nil, errors.New("append Session missing")
	}
	return target, nil
}

// Each transaction contains at most 128 streamed records; no all-history Go index.
func (s *Store) restoreHistory(f io.Reader, r identity, index *historyIndex) error {
	var tx *sql.Tx
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	// Every restored batch advances public progress in the same transaction.
	flush := func() error {
		if err := checkpoint(tx, r.SessionID, index); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		tx = nil
		return nil
	}
	err := eachEvent(f, r, func(e events.SessionEvent, line []byte) error {
		if tx == nil {
			var err error
			tx, err = s.sql.conn.BeginTx(context.Background(), nil)
			if err != nil {
				return err
			}
		}
		if err := index.add(e, line); err != nil {
			return err
		}
		if err := insertEvent(tx, r.SessionID, index.Count, e, line); err != nil {
			return fmt.Errorf("invalid history identity: %w", err)
		}
		if index.Count%128 == 0 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if tx != nil {
		return flush()
	}
	return nil
}

func (s *Store) syncAppend(tx *sql.Tx, r identity, intent appendIntent, old *historyIndex) error {
	if err := s.writeHistoryBatch(tx, r, bytes.NewReader(intent.Data), old); err != nil {
		return err
	}
	return s.appendCommit(tx)
}

func (s *Store) writeHistoryBatch(tx *sql.Tx, r identity, source io.Reader, old *historyIndex) error {
	updated := *old
	if err := eachEvent(source, r, func(e events.SessionEvent, line []byte) error {
		if err := updated.add(e, line); err != nil {
			return err
		}
		return insertEvent(tx, r.SessionID, updated.Count, e, line)
	}); err != nil {
		return err
	}
	if err := checkpoint(tx, r.SessionID, &updated); err != nil {
		return err
	}
	if s.sql.hasTriggers {
		if err := s.verifyAppend(tx, r.SessionID, &updated); err != nil {
			// The transaction will roll back. A bad proposed write does not
			// establish that rows already committed to SQLite are damaged.
			return fmt.Errorf("%w: %w", errProjectionWrite, err)
		}
	}
	return nil
}

func (s *Store) storedEvent(q sqlQueryer, id, eventID string) (events.SessionEvent, bool, error) {
	var b []byte
	err := q.QueryRowContext(context.Background(), "SELECT payload FROM event WHERE session_id=? AND event_id=?", id, eventID).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return events.SessionEvent{}, false, nil
	}
	if err != nil {
		return events.SessionEvent{}, false, err
	}
	var e events.SessionEvent
	err = events.DecodeSessionEvent(b, &e)
	return e, true, err
}

func (s *Store) sqlProgress(q sqlQueryer, id string) (*string, error) {
	var idValue *string
	err := q.QueryRowContext(context.Background(), "SELECT event_id FROM sync_progress WHERE session_id=?", id).Scan(&idValue)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return idValue, err
}

func (s *Store) sqlHistory(q sqlQueryer, id string, types []string, start, limit int) (store.HistoryPage, error) {
	progress, err := s.sqlProgress(q, id)
	if err != nil {
		return store.HistoryPage{}, err
	}
	page := store.HistoryPage{Events: []events.SessionEvent{}, SyncedEventID: progress}
	query := "SELECT position,payload FROM event WHERE session_id=? AND position>?"
	args := []any{id, start}
	if len(types) > 0 {
		query += " AND type IN (" + strings.TrimSuffix(strings.Repeat("?,", len(types)), ",") + ")"
		for _, t := range types {
			args = append(args, t)
		}
	}
	query += " ORDER BY position LIMIT ?"
	args = append(args, int64(limit)+1)
	rows, err := q.QueryContext(context.Background(), query, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	last := start
	for rows.Next() {
		var pos int
		var b []byte
		if err := rows.Scan(&pos, &b); err != nil {
			return page, err
		}
		if len(page.Events) == limit {
			page.Next, err = s.encodeCursor(cursor{id, types, last})
			if err != nil {
				return page, err
			}
			break
		}
		var e events.SessionEvent
		if err := events.DecodeSessionEvent(b, &e); err != nil {
			return page, err
		}
		page.Events = append(page.Events, e)
		last = pos
	}
	return page, rows.Err()
}

func (s *Store) seedProgress() error {
	tx, err := s.sql.conn.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for id := range s.identities {
		if _, err := tx.ExecContext(context.Background(), "INSERT INTO sync_progress VALUES(?,NULL,0,0,?)", id, hex.EncodeToString(make([]byte, 32))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Event rows and their consumed file boundary advance in one SQL transaction.
// These values are disposable checks, never authority for skipping file validation.
func checkpoint(tx *sql.Tx, id string, index *historyIndex) error {
	result, err := tx.ExecContext(context.Background(), "UPDATE sync_progress SET event_id=?,file_count=?,file_end=?,file_hash=? WHERE session_id=?", index.progress(), index.Count, index.End, hex.EncodeToString(index.Hash[:]), id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("event SQL checkpoint update did not affect one Session")
	}
	return nil
}

// Every public operation uses one SQLite snapshot. An external connection may
// create harmless triggers or alter derived data: data_version makes the common
// path constant-cost, while changes require a bounded verification of all rows.
type sqlQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Store) projectionTx() (*sql.Tx, error) {
	tx, err := s.sql.conn.BeginTx(context.Background(), nil)
	if err == nil {
		err = s.verifyProjection(tx)
	}
	if err != nil {
		if tx != nil {
			_ = tx.Rollback()
		}
		s.uncertain = true
		return nil, fmt.Errorf("outcome_unknown: %w: %w", store.ErrReplicaNotReady, err)
	}
	return tx, nil
}

func (s *Store) verifyProjection(tx *sql.Tx) error {
	var version int64
	if err := tx.QueryRowContext(context.Background(), "PRAGMA data_version").Scan(&version); err != nil {
		return err
	}
	if version == s.sql.version {
		return nil
	}
	if err := s.verifyCheckpoints(tx); err != nil {
		return err
	}
	if err := s.readProjectionTriggers(tx); err != nil {
		return err
	}
	s.sql.version = version
	return nil
}

func (s *Store) readProjectionTriggers(q sqlQueryer) error {
	var triggers int
	if err := q.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_schema WHERE type='trigger'").Scan(&triggers); err != nil {
		return err
	}
	s.sql.hasTriggers = triggers != 0
	return nil
}

func (s *Store) verifyCheckpoints(tx *sql.Tx) error {
	if err := s.verifyRows(tx); err != nil {
		return err
	}
	return s.verifyProgress(tx)
}

func (s *Store) verifyRows(tx *sql.Tx) error {
	rows, err := tx.QueryContext(context.Background(), "SELECT session_id,position,event_id,type,payload FROM event ORDER BY session_id,position")
	if err != nil {
		return err
	}
	defer rows.Close()
	current := ""
	index := emptyHistory()
	finish := func() error {
		if current != "" && (s.histories[current] == nil || *s.histories[current] != *index) {
			return fmt.Errorf("%w: event SQL rows differ from file checkpoint", errProjectionMismatch)
		}
		return nil
	}
	for rows.Next() {
		var id, eventID, kind string
		var position int
		var line []byte
		if err := rows.Scan(&id, &position, &eventID, &kind, &line); err != nil {
			return fmt.Errorf("%w: invalid event SQL row: %w", errProjectionMismatch, err)
		}
		if id != current {
			if err := finish(); err != nil {
				return err
			}
			current, index = id, emptyHistory()
		}
		r, ok := s.identities[id]
		if !ok {
			return fmt.Errorf("%w: SQL-only Session", errProjectionMismatch)
		}
		var e events.SessionEvent
		if err := events.DecodeSessionEvent(line, &e); err != nil {
			return fmt.Errorf("%w: invalid event payload: %w", errProjectionMismatch, err)
		}
		if err := validateEvent(r, e); err != nil {
			return fmt.Errorf("%w: invalid event identity: %w", errProjectionMismatch, err)
		}
		if position != index.Count+1 || eventID != e.EventID || kind != e.Type() {
			return fmt.Errorf("%w: event SQL identity or order differs from file", errProjectionMismatch)
		}
		if err := index.add(e, line); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := finish(); err != nil {
		return err
	}
	// Missing entire Sessions must also fail; an indexed count catches absent rows
	// without retaining any event identity or payload in application memory.
	for id, expected := range s.histories {
		var count int
		if err := tx.QueryRowContext(context.Background(), "SELECT count(*) FROM event WHERE session_id=?", id).Scan(&count); err != nil {
			return err
		}
		if count != expected.Count {
			return fmt.Errorf("%w: event SQL count differs from file", errProjectionMismatch)
		}
	}
	return nil
}

func (s *Store) verifyProgress(tx *sql.Tx) error {
	rows, err := tx.QueryContext(context.Background(), "SELECT session_id,event_id,file_count,file_end,file_hash FROM sync_progress")
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id, hash string
		var last *string
		var n int
		var end int64
		if err := rows.Scan(&id, &last, &n, &end, &hash); err != nil {
			return fmt.Errorf("%w: invalid event SQL progress: %w", errProjectionMismatch, err)
		}
		expected := s.histories[id]
		if expected == nil || n != expected.Count || end != expected.End || hash != hex.EncodeToString(expected.Hash[:]) || (last == nil) != (expected.Count == 0) || last != nil && *last != expected.Last {
			return fmt.Errorf("%w: event SQL progress differs from file checkpoint", errProjectionMismatch)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(s.histories) {
		return fmt.Errorf("%w: missing event SQL progress", errProjectionMismatch)
	}
	return nil
}

// External triggers can silently change rows in this connection, which does not
// change data_version. For that exceptional schema, verify the transaction's
// actual result against the new file boundary before acknowledging its commit.
func (s *Store) verifyAppend(tx *sql.Tx, id string, updated *historyIndex) error {
	old := s.histories[id]
	s.histories[id] = updated
	defer func() { s.histories[id] = old }()
	return s.verifyCheckpoints(tx)
}

// readSQLCheckpoint returns the projection's claimed file position. Callers
// must verify the claim against the authoritative log before continuing there.
func readSQLCheckpoint(q sqlQueryer, id string) (historyIndex, error) {
	var index historyIndex
	var last *string
	var hash string
	err := q.QueryRowContext(context.Background(), `SELECT event_id,file_count,file_end,file_hash FROM sync_progress WHERE session_id=?
		AND typeof(file_count)='integer' AND typeof(file_end)='integer'`, id).Scan(&last, &index.Count, &index.End, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return index, fmt.Errorf("%w: missing Session checkpoint", errProjectionMismatch)
	}
	if err != nil {
		return index, err
	}
	if len(hash) != hex.EncodedLen(len(index.Hash)) || index.Count < 0 || index.End < 0 || (last == nil) != (index.Count == 0) {
		return index, fmt.Errorf("%w: invalid Session checkpoint", errProjectionMismatch)
	}
	if _, err := hex.Decode(index.Hash[:], []byte(hash)); err != nil {
		return index, fmt.Errorf("%w: invalid Session checkpoint hash", errProjectionMismatch)
	}
	if last != nil {
		index.Last = *last
	}
	return index, nil
}

func verifyProjectionSchema(q sqlQueryer) error {
	var matches int
	err := q.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema
		WHERE (type='table' AND name='event' AND sql=?)
		   OR (type='index' AND name='event_type' AND sql=?)
		   OR (type='table' AND name='sync_progress' AND sql=?)`,
		eventSchema, typeIndexSchema, progressSchema).Scan(&matches)
	if err != nil {
		return err
	}
	if matches != 3 {
		return fmt.Errorf("%w: incompatible schema", errProjectionMismatch)
	}
	return nil
}

func invalidProjection(err error) bool {
	if errors.Is(err, errProjectionWrite) {
		return false
	}
	if errors.Is(err, errProjectionMismatch) {
		return true
	}
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}
