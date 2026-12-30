package file

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

const (
	eventSchema = `CREATE TABLE event (
		session_id TEXT NOT NULL, position INTEGER NOT NULL CHECK(position > 0),
		event_id TEXT NOT NULL, type TEXT NOT NULL, item_id TEXT NOT NULL, payload BLOB NOT NULL,
		latest_position INTEGER NOT NULL CHECK(latest_position >= position),
		PRIMARY KEY(session_id,position), UNIQUE(session_id,type,item_id), UNIQUE(session_id,event_id))`
	typeIndexSchema = "CREATE INDEX event_type ON event(session_id,type,position)"
	progressSchema  = "CREATE TABLE sync_progress (session_id TEXT PRIMARY KEY, event_id TEXT NOT NULL, position INTEGER NOT NULL CHECK(position > 0))"
)

var (
	errProjectionMismatch = errors.New("event SQL projection differs from authority")
	errProjectionAhead    = errors.New("event SQL checkpoint ahead of confirmed WAL")
)

type replicas struct {
	path     string
	fileInfo os.FileInfo
	reader   *sql.DB
	writer   *sql.DB
}

func (r *replicas) close() error {
	if r == nil {
		return nil
	}
	var err error
	if r.reader != nil {
		err = r.reader.Close()
	}
	if r.writer != nil {
		err = errors.Join(err, r.writer.Close())
	}
	return err
}

func projectionDB(path, mode string, maxConns int) (*sql.DB, error) {
	params := make(url.Values)
	params.Set("mode", mode)
	if mode == "ro" {
		// A rollback-journal commit briefly excludes readers. Give its
		// filesystem sync time to finish without changing writer admission.
		params.Add("_pragma", "busy_timeout(250)")
	} else {
		params.Add("_pragma", "busy_timeout(25)")
	}
	params.Add("_pragma", "cache_size(-2048)")
	if mode != "ro" {
		params.Add("_pragma", "synchronous(FULL)")
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	return db, nil
}

func connectProjection(path string, readOnly bool) (_ *replicas, result error) {
	if err := checkProjectionPaths(path); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	r := &replicas{path: path, fileInfo: info}
	defer func() {
		if result != nil {
			result = errors.Join(result, r.close())
		}
	}()
	if !readOnly {
		r.writer, err = projectionDB(path, "rw", 1)
		if err != nil {
			return nil, err
		}
	}
	r.reader, err = projectionDB(path, "ro", 4)
	if err != nil {
		return nil, err
	}
	// DELETE mode needs no shared-memory sidecar for an external reader.
	// A writable open uses SQLite's normal rollback recovery before enabling readers.
	db := r.reader
	if r.writer != nil {
		db = r.writer
	}
	var mode string
	if err := db.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode); err != nil {
		return nil, err
	}
	if mode != "delete" {
		return nil, fmt.Errorf("%w: incompatible journal mode %s", errProjectionMismatch, mode)
	}
	return r, nil
}

func createProjection(path string) (result error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	db, err := projectionDB(path, "rw", 1)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	_, err = db.ExecContext(context.Background(), "PRAGMA journal_mode=DELETE;"+eventSchema+";"+typeIndexSchema+";"+progressSchema+";")
	return err
}

type sqlQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func historyProgress(q sqlQueryer, id string) (*string, uint64, error) {
	var last string
	var position uint64
	err := q.QueryRowContext(context.Background(), "SELECT event_id,position FROM sync_progress WHERE session_id=?", id).Scan(&last, &position)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if position == 0 || last == "" {
		return nil, 0, errProjectionMismatch
	}
	return &last, position, nil
}

func (s *Store) sqlProgress(q sqlQueryer, id string) (*string, error) {
	var last string
	err := q.QueryRowContext(context.Background(), "SELECT event_id FROM event WHERE session_id=? ORDER BY latest_position DESC LIMIT 1", id).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &last, nil
}

func verifyProjectionSchema(q sqlQueryer) error {
	var matches, extra int
	err := q.QueryRowContext(context.Background(), `SELECT
   coalesce(sum(CASE WHEN (type='table' AND name='event' AND sql=?)
       OR (type='index' AND name='event_type' AND sql=?)
       OR (type='table' AND name='sync_progress' AND sql=?) THEN 1 ELSE 0 END),0),
   count(*)
   FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'`,
		eventSchema, typeIndexSchema, progressSchema).Scan(&matches, &extra)
	if err != nil {
		return err
	}
	if matches != 3 || extra != 3 {
		return fmt.Errorf("%w: incompatible schema", errProjectionMismatch)
	}
	return nil
}

func invalidProjection(err error) bool {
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

func projectionReadError(err error) error {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY {
		return fmt.Errorf("%w: %w", store.ErrReplicaNotReady, err)
	}
	return err
}

const (
	maxHistoryRows  = 2048
	maxHistoryBytes = 32 << 20
)

type historySnapshot struct {
	payloads    [][]byte
	next        string
	progress    *string
	resumeAfter string
}

func (snap historySnapshot) decode() (store.HistoryPage, error) {
	page := store.HistoryPage{
		Events:        make([]events.SessionEvent, len(snap.payloads)),
		Next:          snap.next,
		SyncedEventID: snap.progress,
		ResumeAfter:   snap.resumeAfter,
	}
	for i, payload := range snap.payloads {
		if err := json.Unmarshal(payload, &page.Events[i]); err != nil {
			return store.HistoryPage{}, err
		}
		snap.payloads[i] = nil
	}
	return page, nil
}

func (s *Store) sqlHistory(tx *sql.Tx, id string, history store.HistoryQuery, start uint64, maxRows int, maxBytes int64) (historySnapshot, error) {
	_, end, err := historyProgress(tx, id)
	if err != nil {
		return historySnapshot{}, err
	}
	if start > end {
		return historySnapshot{}, fmt.Errorf("%w: cursor beyond projected history", store.ErrReplicaNotReady)
	}
	progress, err := s.sqlProgress(tx, id)
	if err != nil {
		return historySnapshot{}, err
	}
	snap := historySnapshot{progress: progress}
	query := " FROM event WHERE session_id=? AND position<=?"
	args := []any{id, end}
	orderBy := " ORDER BY position ASC LIMIT ?"
	if history.Order == store.HistoryOrderDesc {
		orderBy = " ORDER BY position DESC LIMIT ?"
		if start != 0 {
			query += " AND position<?"
			args = append(args, start)
		}
	} else {
		query += " AND position>?"
		args = append(args, start)
	}
	if len(history.Types) > 0 {
		query += " AND type IN (" + strings.TrimSuffix(strings.Repeat("?,", len(history.Types)), ",") + ")"
		for _, t := range history.Types {
			args = append(args, t)
		}
	}
	query += orderBy
	count, more, err := historyPageSize(tx, query, args, history.Limit, maxRows, maxBytes)
	if err != nil {
		return snap, err
	}
	var last uint64
	if count > 0 {
		rows, err := tx.QueryContext(context.Background(), "SELECT position,payload"+query, append(args, count)...)
		if err != nil {
			return snap, err
		}
		defer rows.Close()
		snap.payloads = make([][]byte, 0, count)
		for rows.Next() {
			var payload []byte
			if err := rows.Scan(&last, &payload); err != nil {
				return snap, err
			}
			snap.payloads = append(snap.payloads, payload)
		}
		if err := rows.Err(); err != nil {
			return snap, err
		}
	}
	if more {
		snap.next, err = s.encodeCursor(cursor{Session: id, Types: history.Types, Position: last, Order: effectiveHistoryOrder(history.Order)})
		if err != nil {
			return snap, err
		}
	}
	switch {
	case history.Order == store.HistoryOrderAsc && more:
		snap.resumeAfter = snap.next
	case history.Order == store.HistoryOrderAsc || history.Order == store.HistoryOrderDesc && start == 0:
		snap.resumeAfter, err = s.encodeCursor(cursor{Session: id, Types: history.Types, Position: end, Order: store.HistoryOrderAsc})
	}
	return snap, err
}

// Inspect only lengths, including the lookahead, before copying any BLOBs.
// Allow a single event of any supported size so exports can always advance.
func historyPageSize(q sqlQueryer, query string, args []any, limit, maxRows int, remaining int64) (int, bool, error) {
	lookahead := min(limit, maxRows) + 1
	rows, err := q.QueryContext(context.Background(), "SELECT length(payload)"+query, append(args, lookahead)...)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		if count == limit {
			return count, true, nil
		}
		var size int64
		if err := rows.Scan(&size); err != nil {
			return 0, false, err
		}
		if count == maxRows || (count > 0 && size > remaining) {
			return 0, false, &runtime.OperationError{
				Code: "resource_exhausted", Reason: "history_page_capacity",
				Message: "History page exceeds capacity. Retry with a smaller limit.",
			}
		}
		remaining -= size
		count++
	}
	return count, false, rows.Err()
}
