package file

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
)

type startupHistory struct {
	prefix   historyIndex
	position historyIndex
	file     os.FileInfo
}

//nolint:contextcheck // Projection startup belongs to the event store lifetime.
func (s *Store) startProjection(rebuild bool) error {
	var pending *pendingAppend
	if s.readOnly {
		if err := s.noPending(); err != nil {
			return err
		}
	} else {
		if err := clearProjectionStage(filepath.Join(s.dir, stagedProjection)); err != nil {
			return err
		}
		var intent appendIntent
		err := fileio.ReadJSON(s.intentPath(), &intent)
		if err == nil {
			r, ok := s.identities[intent.SessionID]
			if !ok {
				return errors.New("append identity missing")
			}
			if err := intent.validateIdentity(r); err != nil {
				return err
			}
			pending = &pendingAppend{intent: intent, identity: r}
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	var histories map[string]startupHistory
	if !rebuild && !s.readOnly {
		var err error
		histories, err = s.reuseProjection(pending)
		if err != nil && !invalidProjection(err) {
			return err
		}
	}
	if histories == nil {
		var err error
		histories, err = s.rebuildProjection(pending)
		if err != nil {
			return err
		}
	}

	s.histories = make(map[string]*historyIndex, len(histories))
	for id, history := range histories {
		if history.position != history.prefix && (pending == nil || id != pending.identity.SessionID || history.position != *pending.target) {
			if err := s.catchUpHistory(s.identities[id], history); err != nil {
				return err
			}
		}
		s.histories[id] = &history.prefix
	}
	if pending == nil {
		return nil
	}
	return s.finishStartupAppend(pending, histories[pending.identity.SessionID])
}

func (s *Store) reuseProjection(pending *pendingAppend) (map[string]startupHistory, error) {
	path := filepath.Join(s.dir, "history.sqlite")
	if err := checkProjectionPaths(path); err != nil {
		return nil, err
	}
	r, err := connectProjection(path, false)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: projection missing", errProjectionMismatch)
	}
	if err != nil {
		return nil, err
	}
	s.sql = r
	tx, err := r.conn.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Read the version in the transaction that supplies the validated snapshot.
	if err := tx.QueryRowContext(context.Background(), "PRAGMA data_version").Scan(&r.version); err != nil {
		return nil, err
	}
	if err := verifyStartupSchema(tx); err != nil {
		return nil, err
	}
	if err := s.rejectSQLOnlySessions(tx); err != nil {
		return nil, err
	}
	return s.inspectHistories(pending, func(f *os.File, id identity, end int64) (historyIndex, historyIndex, error) {
		position, err := readSQLCheckpoint(tx, id.SessionID)
		if err != nil {
			return historyIndex{}, position, err
		}
		prefix, err := verifyStartupPrefix(tx, f, id, end, position)
		return prefix, position, err
	}, tx)
}

func verifyStartupSchema(q sqlQueryer) error {
	if err := verifyProjectionSchema(q); err != nil {
		return err
	}
	var extra int
	if err := q.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_schema
		WHERE name NOT IN ('event','event_type','sync_progress') AND name NOT GLOB 'sqlite_*'`).Scan(&extra); err != nil {
		return err
	}
	if extra != 0 {
		return fmt.Errorf("%w: unexpected schema objects", errProjectionMismatch)
	}
	var integrity string
	if err := q.QueryRowContext(context.Background(), "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("%w: SQLite integrity check: %s", errProjectionMismatch, integrity)
	}
	return nil
}

func (s *Store) rejectSQLOnlySessions(q sqlQueryer) error {
	ctx := context.Background()
	rows, err := q.QueryContext(ctx, `SELECT session_id FROM sync_progress UNION SELECT DISTINCT session_id FROM event`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("%w: invalid Session in projection: %w", errProjectionMismatch, err)
		}
		if _, ok := s.identities[id]; !ok {
			return fmt.Errorf("%w: SQL-only Session", errProjectionMismatch)
		}
	}
	return rows.Err()
}

// This pass keeps one file line and one SQL row live at a time. Previously
// committed payloads are compared byte-for-byte without materializing the SDK
// union. Only records after the SQL boundary need the full decoder.
func verifyStartupPrefix(q sqlQueryer, f *os.File, id identity, end int64, claimed historyIndex) (historyIndex, error) {
	var actual historyIndex
	if claimed.Count == 0 && claimed != actual {
		return actual, fmt.Errorf("%w: invalid empty checkpoint", errProjectionMismatch)
	}
	rows, err := q.QueryContext(context.Background(), `SELECT position,event_id,type,payload FROM event
		WHERE session_id=? ORDER BY position`, id.SessionID)
	if err != nil {
		return actual, err
	}
	defer rows.Close()
	err = eachLine(io.NewSectionReader(f, 0, end), func(line []byte) error {
		if actual.Count >= claimed.Count {
			event, err := decodeHistoryEvent(id, line)
			if err != nil {
				return err
			}
			actual.advance(event.EventID, line)
			return nil
		}
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return fmt.Errorf("%w: missing projection row", errProjectionMismatch)
		}
		var position int
		var eventID, kind string
		var payload sql.RawBytes
		if err := rows.Scan(&position, &eventID, &kind, &payload); err != nil {
			return fmt.Errorf("%w: invalid projection row: %w", errProjectionMismatch, err)
		}
		if position != actual.Count+1 || !bytes.Equal(line, payload) {
			return fmt.Errorf("%w: projection row order or payload differs", errProjectionMismatch)
		}
		if err := verifyHistoryHeader(id, line, eventID, kind); err != nil {
			return err
		}
		actual.advance(eventID, line)
		if actual.Count == claimed.Count && actual != claimed {
			return fmt.Errorf("%w: SQL checkpoint differs from file prefix", errProjectionMismatch)
		}
		return nil
	})
	if err != nil {
		return actual, err
	}
	// Any rows beyond the claimed count are invalid. When the claim includes
	// the pending append, inspectHistories checks those additional rows as a batch.
	if actual.Count >= claimed.Count && rows.Next() {
		return actual, fmt.Errorf("%w: extra projection row", errProjectionMismatch)
	}
	return actual, rows.Err()
}

func verifyHistoryHeader(id identity, line []byte, eventID, kind string) error {
	var head struct {
		identity
		Name    string `json:"sessionName"`
		EventID string `json:"eventId"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return fmt.Errorf("%w: invalid projected event header: %w", errProjectionMismatch, err)
	}
	if head.Namespace != id.Namespace || head.Name != id.Name || head.SessionID != id.SessionID || head.EventID != eventID || head.Type != kind {
		return fmt.Errorf("%w: projected event header differs", errProjectionMismatch)
	}
	return nil
}

// The entire committed layout is inspected before any startup catch-up or
// physical append. The same boundary checks run while rebuilding a private DB.
func (s *Store) inspectHistories(pending *pendingAppend, scan func(*os.File, identity, int64) (historyIndex, historyIndex, error), q sqlQueryer) (map[string]startupHistory, error) {
	histories := make(map[string]startupHistory, len(s.identities))
	for id, r := range s.identities {
		var intent *pendingAppend
		if pending != nil && id == pending.identity.SessionID {
			intent = pending
		}
		history, err := s.inspectHistory(r, intent, scan, q)
		if err != nil {
			return nil, fmt.Errorf("verify history for %s: %w", id, err)
		}
		histories[id] = history
	}
	return histories, nil
}

func (s *Store) inspectHistory(r identity, pending *pendingAppend, scan func(*os.File, identity, int64) (historyIndex, historyIndex, error), q sqlQueryer) (_ startupHistory, result error) {
	var history startupHistory
	f, err := openHistory(s.historyPath(r), os.O_RDONLY)
	if err != nil {
		return history, err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	history.file, err = f.Stat()
	if err != nil {
		return history, err
	}
	end := history.file.Size()
	if pending != nil {
		intent := pending.intent
		present := end - intent.Offset
		if present < 0 || present > int64(len(intent.Data)) {
			return history, errors.New("append file length does not match intent")
		}
		if err := compareAppendPrefix(f, intent.Offset, intent.Data[:present]); err != nil {
			return history, err
		}
		end = intent.Offset
	}
	history.prefix, history.position, err = scan(f, r, end)
	if err != nil {
		return history, err
	}
	if history.prefix.End != end {
		return history, errors.New("history length changed during verification")
	}
	if pending == nil {
		if history.position.Count > history.prefix.Count {
			return history, fmt.Errorf("%w: SQL checkpoint beyond committed history", errProjectionMismatch)
		}
		return history, s.checkCommit(r, &history.prefix)
	}
	pending.prefix = &history.prefix
	if err := s.checkPendingCommit(f, r, pending.intent, pending.prefix); err != nil {
		return history, err
	}
	pending.target, err = indexIntent(r, pending.intent, pending.prefix, nil)
	if err != nil {
		return history, err
	}
	if hex.EncodeToString(pending.prefix.Hash[:]) != pending.intent.PrefixHash {
		return history, errors.New("committed history prefix does not match intent")
	}
	if history.position.Count > history.prefix.Count {
		if history.position != *pending.target || history.file.Size() != pending.target.End {
			return history, fmt.Errorf("%w: SQL checkpoint outside append boundaries", errProjectionMismatch)
		}
		if err := verifyIntentRows(q, pending); err != nil {
			return history, err
		}
	}
	return history, nil
}

func (s *Store) catchUpHistory(id identity, history startupHistory) (result error) {
	f, err := openHistory(s.historyPath(id), os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	if err := checkStartupFile(f, history.file); err != nil {
		return err
	}
	position := history.position
	reader := io.NewSectionReader(f, position.End, history.prefix.End-position.End)
	if err := s.sql.syncHistory(reader, id, &position, s.startupTx); err != nil {
		return err
	}
	if position != history.prefix {
		return errors.New("committed history changed during catch-up")
	}
	return checkStartupFile(f, history.file)
}

func checkStartupFile(f *os.File, expected os.FileInfo) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, expected) || info.Size() != expected.Size() || !info.ModTime().Equal(expected.ModTime()) {
		return errors.New("committed history changed during startup")
	}
	return nil
}

func (s *Store) startupTx() (*sql.Tx, error) {
	info, err := os.Lstat(filepath.Join(s.dir, "history.sqlite"))
	if err != nil {
		return nil, err
	}
	if !os.SameFile(s.sql.fileInfo, info) {
		return nil, errors.New("projection file replaced during startup")
	}
	ctx := context.Background()
	tx, err := s.sql.conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	var version int64
	if err = tx.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err == nil && version != s.sql.version {
		err = errors.New("projection changed during startup")
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Store) finishStartupAppend(pending *pendingAppend, history startupHistory) error {
	f, err := openHistory(s.historyPath(pending.identity), os.O_RDONLY)
	if err != nil {
		return err
	}
	if err := errors.Join(checkStartupFile(f, history.file), f.Close()); err != nil {
		return err
	}
	tx, err := s.startupTx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fileio.SyncDirectory(s.dir); err != nil {
		return err
	}
	if err := s.persistTail(tx, pending); err != nil {
		return err
	}
	if history.position != *pending.target {
		if err := s.syncAppend(tx, pending.identity, pending.intent, pending.prefix); err != nil {
			return err
		}
	}
	return s.settleLiveAppend(pending, true)
}
