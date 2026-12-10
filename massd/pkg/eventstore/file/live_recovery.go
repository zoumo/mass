package file

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

// A successful file sync and close establishes a checkpoint and file identity
// for the fast path. The durable intent is reread before any recovery.
type pendingAppend struct {
	intent        appendIntent
	identity      identity
	prefix        *historyIndex
	target        *historyIndex
	syncedFile    os.FileInfo
	intentRemoved bool
	rebuilding    bool
}

func appendPendingError(err error) error {
	return fmt.Errorf("outcome_unknown: %w: %w", store.ErrAppendPending, err)
}

func (s *Store) persistTail(q sqlQueryer, p *pendingAppend) error {
	target, info, err := s.applyAppend(q, p.identity, p.intent, p.prefix)
	if err != nil {
		return err
	}
	p.target, p.syncedFile = target, info
	return nil
}

func (s *Store) settleLiveAppend(p *pendingAppend, recovering bool) error {
	if err := s.saveCommit(p.identity, p.target); err != nil {
		return err
	}
	if recovering {
		// An earlier rename could have succeeded before its directory sync.
		// AtomicFile skips an identical checkpoint, so confirm that barrier.
		if err := fileio.SyncDirectory(filepath.Dir(s.commitPath(p.identity))); err != nil {
			return err
		}
	}
	if !p.intentRemoved {
		if err := os.Remove(s.intentPath()); err != nil {
			return err
		}
		p.intentRemoved = true
	}
	if err := fileio.SyncDirectory(s.dir); err != nil {
		return err
	}
	s.histories[p.identity.SessionID] = p.target
	s.pending, s.uncertain = nil, false
	return nil
}

func (s *Store) recoverLiveAppend() error {
	p := s.pending
	if err := s.checkLiveIntent(p); err != nil {
		return fmt.Errorf("outcome_unknown: verify append intent: %w", err)
	}
	f, err := openHistory(s.historyPath(p.identity), os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("outcome_unknown: open pending history: %w", err)
	}
	defer f.Close()
	if err := s.checkLiveHistory(f, p); err != nil {
		return fmt.Errorf("outcome_unknown: verify pending history: %w", err)
	}

	if !p.rebuilding {
		err = s.resumeProjection(f, p, true)
		p.rebuilding = invalidProjection(err)
	}
	if p.rebuilding {
		// The current projection cannot establish a trusted boundary. Use the
		// writable recovery preflight, which checks every committed log before
		// allowing a physical repair and reconstructs the prefix from authority.
		if err := s.checkLiveAuthority(f, p); err != nil {
			return fmt.Errorf("outcome_unknown: verify authority before rebuilding projection: %w", err)
		}
		if _, err = s.rebuildProjection(p); err == nil {
			p.rebuilding = false
			err = s.resumeProjection(f, p, true)
		}
	}
	if err == nil {
		err = s.settleLiveAppend(p, true)
	}
	if err != nil {
		if p.syncedFile != nil {
			return appendPendingError(err)
		}
		return fmt.Errorf("outcome_unknown: history recovery: %w", err)
	}
	return nil
}

func (s *Store) checkLiveIntent(p *pendingAppend) error {
	var intent appendIntent
	err := fileio.ReadJSON(s.intentPath(), &intent)
	if p.intentRemoved && os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.intentRemoved || !reflect.DeepEqual(p.intent, intent) {
		return errors.New("live append intent changed")
	}
	return nil
}

func (s *Store) checkLiveHistory(f *os.File, p *pendingAppend) error {
	r := p.identity
	var bound identity
	if err := fileio.ReadJSON(filepath.Join(filepath.Dir(s.historyPath(r)), "identity.json"), &bound); err != nil {
		return err
	}
	if bound != r {
		return errors.New("event log identity changed")
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	present := info.Size() - p.intent.Offset
	if present < 0 || present > int64(len(p.intent.Data)) {
		return errors.New("append file length does not match intent")
	}
	if err := compareAppendPrefix(f, p.intent.Offset, p.intent.Data[:present]); err != nil {
		return err
	}
	if p.syncedFile != nil && os.SameFile(p.syncedFile, info) && p.syncedFile.Size() == info.Size() && p.syncedFile.ModTime().Equal(info.ModTime()) {
		var committed historyIndex
		err := fileio.ReadJSON(s.commitPath(r), &committed)
		if os.IsNotExist(err) && p.prefix.Count == 0 && !p.intentRemoved {
			return nil
		}
		if err != nil {
			return err
		}
		if committed != *p.target && (committed != *p.prefix || p.intentRemoved) {
			return errors.New("committed history checkpoint mismatch")
		}
		return nil
	}
	// The file was changed or its original sync was not confirmed. Verify
	// the original file boundaries before allowing any physical tail repair.
	p.syncedFile = nil
	return s.checkLiveAuthority(f, p)
}

func (s *Store) checkLiveAuthority(f *os.File, p *pendingAppend) error {
	identities := make(map[string]identity, len(s.identities))
	if err := s.readIdentities(identities); err != nil {
		return err
	}
	if !maps.Equal(identities, s.identities) {
		return errors.New("committed history identities changed")
	}
	r := p.identity
	actual, err := scanHistory(io.NewSectionReader(f, 0, p.prefix.End), r)
	if err != nil {
		return err
	}
	if *actual != *p.prefix {
		return errors.New("committed history prefix changed or missing")
	}
	if err := s.checkPendingCommit(f, r, p.intent, actual); err != nil {
		return err
	}
	if p.intentRemoved {
		if err := s.checkCommit(r, p.target); err != nil {
			return err
		}
	}
	for id, expected := range s.histories {
		if id == r.SessionID {
			continue
		}
		if err := s.checkUnchangedHistory(identities[id], expected); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) checkUnchangedHistory(r identity, expected *historyIndex) error {
	f, err := openHistory(s.historyPath(r), os.O_RDONLY)
	if err != nil {
		return err
	}
	actual, err := scanHistory(f, r)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if *actual != *expected {
		return errors.New("committed history prefix changed or missing")
	}
	return s.checkCommit(r, expected)
}

func (s *Store) resumeProjection(f *os.File, p *pendingAppend, catchUp bool) error {
	path := filepath.Join(s.dir, "history.sqlite")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && info.Mode().IsRegular() && !os.SameFile(s.sql.fileInfo, info) {
		return fmt.Errorf("%w: projection file replaced or missing", errProjectionMismatch)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unexpected storage entry: %s", path)
	}

	ctx := context.Background()
	tx, err := s.sql.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyProjectionSchema(tx); err != nil {
		return err
	}
	id := p.identity.SessionID
	position, err := readSQLCheckpoint(tx, id)
	if err != nil {
		return err
	}
	var version int64
	if err := tx.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil {
		return err
	}
	switch {
	case position == *p.prefix:
		// The old SQL position is eligible for continuation.
	case p.target != nil && position == *p.target:
		if err := verifyIntentRows(tx, p); err != nil {
			return err
		}
	case catchUp && position.End < p.prefix.End && position.Count < p.prefix.Count:
		if err := s.catchUpPrefix(tx, f, p, &position); err != nil {
			return err
		}
		return s.resumeProjection(f, p, false)
	default:
		return fmt.Errorf("%w: SQL checkpoint outside append boundaries", errProjectionMismatch)
	}

	if version != s.sql.version {
		if err := s.verifyAppend(tx, id, &position); err != nil {
			return err
		}
		if err := s.readProjectionTriggers(tx); err != nil {
			return err
		}
		s.sql.version = version
	}
	if p.syncedFile == nil {
		// An intent rename can precede a failed directory sync. Confirm
		// that barrier before appending any bytes during recovery.
		if err := fileio.SyncDirectory(s.dir); err != nil {
			return err
		}
		if err := s.persistTail(tx, p); err != nil {
			return err
		}
	}
	if position == *p.target {
		return nil
	}
	return s.syncAppend(tx, p.identity, p.intent, p.prefix)
}

func (s *Store) catchUpPrefix(tx *sql.Tx, f *os.File, p *pendingAppend, position *historyIndex) error {
	r := p.identity
	claimed, err := scanHistory(io.NewSectionReader(f, 0, position.End), r)
	if err != nil || *claimed != *position {
		return fmt.Errorf("%w: unverifiable earlier SQL checkpoint", errProjectionMismatch)
	}
	if err := s.verifyAppend(tx, r.SessionID, position); err != nil {
		return err
	}
	if err := s.readProjectionTriggers(tx); err != nil {
		return err
	}
	tail := io.NewSectionReader(f, position.End, p.prefix.End-position.End)
	actual := *position
	if err := eachEvent(tail, r, func(event events.SessionEvent, line []byte) error {
		actual.advance(event.EventID, line)
		return nil
	}); err != nil {
		return err
	}
	if actual != *p.prefix {
		return errors.New("committed history prefix changed or missing")
	}
	_, err = tail.Seek(0, io.SeekStart)
	if err != nil {
		return err
	}
	if err := s.writeHistoryBatch(tx, r, tail, position); err != nil {
		return err
	}
	return tx.Commit()
}

func verifyIntentRows(q sqlQueryer, p *pendingAppend) error {
	rows, err := q.QueryContext(context.Background(), "SELECT position,event_id,type,payload FROM event WHERE session_id=? AND position>? ORDER BY position", p.identity.SessionID, p.prefix.Count)
	if err != nil {
		return err
	}
	defer rows.Close()
	position := p.prefix.Count
	err = eachEvent(bytes.NewReader(p.intent.Data), p.identity, func(e events.SessionEvent, line []byte) error {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return fmt.Errorf("%w: missing intent event", errProjectionMismatch)
		}
		position++
		var actualPosition int
		var id, kind string
		var payload []byte
		if err := rows.Scan(&actualPosition, &id, &kind, &payload); err != nil {
			return fmt.Errorf("%w: invalid intent row: %w", errProjectionMismatch, err)
		}
		if actualPosition != position || id != e.EventID || kind != e.Type() || !bytes.Equal(payload, line) {
			return fmt.Errorf("%w: event differs from append intent", errProjectionMismatch)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if rows.Next() {
		return fmt.Errorf("%w: extra events beyond append intent", errProjectionMismatch)
	}
	return rows.Err()
}
