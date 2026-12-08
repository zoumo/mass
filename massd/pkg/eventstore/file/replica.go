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
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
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

// Existing projections use SQLite's normal journal/WAL recovery. A new
// projection is created privately and uses a rollback journal for installation.
func connectProjection(path string, create bool) (_ *replicas, result error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	info, statErr := f.Stat()
	if err := errors.Join(statErr, f.Close()); err != nil {
		return nil, err
	}
	r := &replicas{fileInfo: info}
	defer func() {
		if result != nil {
			result = errors.Join(result, r.close())
		}
	}()
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}).String()
	r.db, err = sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	r.db.SetMaxOpenConns(1)
	ctx := context.Background()
	r.conn, err = r.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := r.conn.ExecContext(ctx, `PRAGMA main.synchronous=FULL; PRAGMA main.cache_size=-2048; PRAGMA temp_store=FILE;`); err != nil {
		return nil, err
	}
	if create {
		_, err := r.conn.ExecContext(ctx, "PRAGMA main.journal_mode=DELETE;"+eventSchema+";"+typeIndexSchema+";"+progressSchema+";")
		if err != nil {
			return nil, err
		}
	}
	return r, r.conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&r.version)
}

func insertEvent(tx *sql.Tx, id string, position int, e events.SessionEvent, line []byte) error {
	_, err := tx.ExecContext(context.Background(), "INSERT INTO event VALUES(?,?,?,?,?)", id, position, e.EventID, e.Type(), line)
	return err
}

// Each transaction contains at most 128 streamed records; no all-history Go index.
func (r *replicas) syncHistory(f io.Reader, id identity, index *historyIndex, begin func() (*sql.Tx, error)) error {
	const batchSize = 128
	batchCount := 0
	var tx *sql.Tx
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	// Every restored batch advances public progress in the same transaction.
	flush := func() error {
		if err := checkpoint(tx, id.SessionID, index); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		tx = nil
		batchCount = 0
		return nil
	}
	err := eachEvent(f, id, func(e events.SessionEvent, line []byte) error {
		if tx == nil {
			var err error
			tx, err = begin()
			if err != nil {
				return err
			}
		}
		if err := index.add(e, line); err != nil {
			return err
		}
		if err := insertEvent(tx, id.SessionID, index.Count, e, line); err != nil {
			return fmt.Errorf("invalid history identity: %w", err)
		}
		batchCount++
		if batchCount == batchSize {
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
	eventID, _, err := historyProgress(q, id)
	return eventID, err
}

func historyProgress(q sqlQueryer, id string) (*string, int, error) {
	var idValue *string
	var position int
	err := q.QueryRowContext(context.Background(), "SELECT event_id,file_count FROM sync_progress WHERE session_id=?", id).Scan(&idValue, &position)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	return idValue, position, err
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
		if err := events.DecodeSessionEvent(payload, &page.Events[i]); err != nil {
			return store.HistoryPage{}, err
		}
		snap.payloads[i] = nil
	}
	return page, nil
}

func (s *Store) sqlHistory(tx *sql.Tx, id string, history store.HistoryQuery, start, maxRows int, maxBytes int64) (historySnapshot, error) {
	progress, end, err := historyProgress(tx, id)
	if err != nil {
		return historySnapshot{}, err
	}
	if start > end {
		return historySnapshot{}, runtime.InvalidArgument("cursor does not match query")
	}
	snap := historySnapshot{progress: progress}
	query := " FROM event WHERE session_id=?"
	args := []any{id}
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
	var last int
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
		snap.next, err = s.encodeCursor(cursor{Session: id, Types: history.Types, Position: last, Order: history.Order})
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

func (r *replicas) seedProgress(identities map[string]identity) error {
	tx, err := r.conn.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for id := range identities {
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
