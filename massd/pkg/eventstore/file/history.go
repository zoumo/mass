package file

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

// A checkpoint is constant size per Session; event identities and bodies live in SQL.
type historyIndex struct {
	Count int               `json:"count"`
	Last  string            `json:"last"`
	End   int64             `json:"end"`
	Hash  [sha256.Size]byte `json:"hash"`
}

func emptyHistory() *historyIndex { return &historyIndex{} }
func (h *historyIndex) progress() *string {
	if h.Count == 0 {
		return nil
	}
	id := h.Last
	return &id
}

func (h *historyIndex) advance(eventID string, line []byte) {
	h.Count++
	h.Last = eventID
	h.End += int64(len(line))
	digest := sha256.New()
	digest.Write(h.Hash[:])
	digest.Write(line)
	digest.Sum(h.Hash[:0])
}

func (s *Store) historyPath(r identity) string {
	return filepath.Join(s.dir, "sessions", r.Namespace, r.Name, "eventlogs", base64.RawURLEncoding.EncodeToString([]byte(r.SessionID)), "events.jsonl")
}

func openHistory(path string, flags int) (*os.File, error) {
	if err := fileio.CheckPath(path, false); err != nil {
		return nil, err
	}
	return os.OpenFile(path, flags, 0o600)
}

// The common path borrows the buffered line. Larger records reuse one scratch buffer.
func eachLine(reader io.Reader, visit func([]byte) error) error {
	buffer := bufio.NewReaderSize(reader, 64*1024)
	var scratch []byte
	for {
		line, err := buffer.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			scratch = append(scratch[:0], line...)
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = buffer.ReadSlice('\n')
				scratch = append(scratch, line...)
			}
			line = scratch
		}
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("incomplete JSONL record")
			}
			return err
		}
		if err := visit(line); err != nil {
			return err
		}
	}
}

func decodeHistoryEvent(r identity, line []byte) (events.SessionEvent, error) {
	var e events.SessionEvent
	if err := events.DecodeSessionEvent(line, &e); err != nil {
		return e, fmt.Errorf("invalid history record: %w", err)
	}
	return e, validateEvent(r, e)
}

func eachEvent(reader io.Reader, r identity, visit func(events.SessionEvent, []byte) error) error {
	return eachLine(reader, func(line []byte) error {
		e, err := decodeHistoryEvent(r, line)
		if err != nil {
			return err
		}
		return visit(e, line)
	})
}

func scanHistory(reader io.Reader, r identity) (*historyIndex, error) {
	index := emptyHistory()
	if err := eachEvent(reader, r, func(event events.SessionEvent, line []byte) error {
		index.advance(event.EventID, line)
		return nil
	}); err != nil {
		return nil, err
	}
	return index, nil
}

// Data contains only newly accepted JSONL bytes. Offset and PrefixHash protect
// the already committed prefix; no historical payload is copied into the intent.
type appendIntent struct {
	Format     int    `json:"format"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	SessionID  string `json:"sessionId"`
	UID        string `json:"uid"`
	Offset     int64  `json:"offset"`
	PrefixHash string `json:"prefixHash"`
	Data       []byte `json:"data"`
}

// Keep the I/O boundary narrow so real-file write/sync/close failures can be
// injected without substituting the storage protocol or the filesystem.
type appendFile interface {
	io.ReaderAt
	io.Writer
	Stat() (os.FileInfo, error)
	Sync() error
	Close() error
}

func (s *Store) intentPath() string {
	return filepath.Join(s.dir, ".events.append.pending.json")
}

func (s *Store) noPending() error {
	if _, err := os.Lstat(s.intentPath()); err == nil {
		return fmt.Errorf("incomplete file commit: writable reopen required: %w", store.ErrReplicaNotReady)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *Store) Append(id string, records []events.SessionEvent) (*string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(true); err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, errors.New("empty history batch")
	}
	lock, err := s.layoutLock(true)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if s.pending != nil {
		if err := s.recoverLiveAppend(); err != nil {
			return nil, err
		}
	}
	if err := s.noPending(); err != nil {
		return nil, err
	}
	r, err := s.bind(id, records)
	if err != nil {
		return nil, err
	}
	tx, err := s.projectionTx()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	f, err := openHistory(s.historyPath(r), os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	index := s.histories[id]
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != index.End {
		return nil, errors.New("history size changed: explicit reconciliation required")
	}
	var data bytes.Buffer
	newIDs := map[string][]byte{}
	for _, e := range records {
		if err := validateEvent(r, e); err != nil {
			return nil, err
		}
		if stored, exists, err := s.storedEvent(tx, id, e.EventID); err != nil {
			return nil, err
		} else if exists {
			if !fileio.Equal(stored, e) {
				return nil, errors.New("eventId content conflict")
			}
			continue
		}
		encoded, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		if previous, exists := newIDs[e.EventID]; exists {
			if !bytes.Equal(previous, encoded) {
				return nil, errors.New("eventId content conflict")
			}
			continue
		}
		newIDs[e.EventID] = encoded
		data.Write(encoded)
		data.WriteByte('\n')
	}
	if data.Len() == 0 {
		return s.sqlProgress(tx, id)
	}
	intent := appendIntent{Format: 1, Namespace: r.Namespace, Name: r.Name, SessionID: id, UID: r.SessionID, Offset: index.End, PrefixHash: hex.EncodeToString(index.Hash[:]), Data: data.Bytes()}
	pending := &pendingAppend{intent: intent, identity: r, prefix: index}
	s.pending, s.uncertain = pending, true
	if err := fileio.AtomicFile(s.intentPath(), intent); err != nil {
		return nil, fmt.Errorf("outcome_unknown: append intent: %w", err)
	}
	if err := s.persistTail(tx, pending); err != nil {
		return nil, fmt.Errorf("outcome_unknown: history append: %w", err)
	}
	if err := s.syncAppend(tx, r, intent, index); err != nil {
		return nil, appendPendingError(err)
	}
	if err := s.settleLiveAppend(pending, false); err != nil {
		return nil, appendPendingError(err)
	}
	return pending.target.progress(), nil
}

// applyAppend validates the committed prefix and all new records before writing.
// If a previous attempt wrote only part of Data, that exact prefix is retained
// and only the missing suffix is appended. Divergent tails are never truncated.
func (s *Store) applyAppend(q sqlQueryer, r identity, intent appendIntent, known *historyIndex) (_ *historyIndex, _ os.FileInfo, result error) {
	if err := intent.validateIdentity(r); err != nil {
		return nil, nil, err
	}
	f, err := s.appendOpen(s.historyPath(r))
	if err != nil {
		return nil, nil, err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.Size() < intent.Offset || info.Size()-intent.Offset > int64(len(intent.Data)) {
		return nil, nil, errors.New("append file length does not match intent")
	}
	if known.End != intent.Offset || hex.EncodeToString(known.Hash[:]) != intent.PrefixHash {
		return nil, nil, errors.New("committed history prefix does not match intent")
	}
	updated, err := indexIntent(r, intent, known, q)
	if err != nil {
		return nil, nil, err
	}
	present := info.Size() - intent.Offset
	if err := compareAppendPrefix(f, intent.Offset, intent.Data[:present]); err != nil {
		return nil, nil, err
	}
	if present < int64(len(intent.Data)) {
		if n, err := f.Write(intent.Data[present:]); err != nil {
			return nil, nil, err
		} else if n != len(intent.Data)-int(present) {
			return nil, nil, io.ErrShortWrite
		}
	}
	if err := f.Sync(); err != nil {
		return nil, nil, err
	}
	info, err = f.Stat()
	return updated, info, err
}

func (intent appendIntent) validateIdentity(r identity) error {
	if intent.Format != 1 || intent.Namespace != r.Namespace || intent.Name != r.Name || intent.SessionID != r.SessionID || intent.UID != r.SessionID || intent.Offset < 0 || len(intent.Data) == 0 {
		return errors.New("invalid append intent identity")
	}
	return nil
}

// indexIntent validates the batch. With a projection of the verified prefix it
// can also detect reuse of an already committed identity before touching the log.
func indexIntent(r identity, intent appendIntent, prefix *historyIndex, q sqlQueryer) (*historyIndex, error) {
	updated := *prefix
	batchIDs := map[string]bool{}
	err := eachEvent(bytes.NewReader(intent.Data), r, func(e events.SessionEvent, line []byte) error {
		if batchIDs[e.EventID] {
			return errors.New("duplicate event identity in intent")
		}
		batchIDs[e.EventID] = true
		if q != nil {
			var position int
			err := q.QueryRowContext(context.Background(), "SELECT position FROM event WHERE session_id=? AND event_id=? AND position<=?", r.SessionID, e.EventID, prefix.Count).Scan(&position)
			if err == nil {
				return errors.New("duplicate event identity in intent")
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		updated.advance(e.EventID, line)
		return nil
	})
	return &updated, err
}

func compareAppendPrefix(f io.ReaderAt, offset int64, expected []byte) error {
	buffer := make([]byte, 32*1024)
	for len(expected) != 0 {
		n := min(len(expected), len(buffer))
		if _, err := f.ReadAt(buffer[:n], offset); err != nil {
			return err
		}
		if !bytes.Equal(buffer[:n], expected[:n]) {
			return errors.New("append tail differs from intent")
		}
		offset += int64(n)
		expected = expected[n:]
	}
	return nil
}

// commit.json is a compact durable boundary, independent of disposable SQL.
// It detects syntactically valid changes and removal of whole committed records.
func (s *Store) commitPath(r identity) string {
	return filepath.Join(filepath.Dir(s.historyPath(r)), "commit.json")
}

func (s *Store) saveCommit(r identity, index *historyIndex) error {
	return fileio.AtomicFile(s.commitPath(r), index)
}

func (s *Store) checkCommit(r identity, index *historyIndex) error {
	var committed historyIndex
	err := fileio.ReadJSON(s.commitPath(r), &committed)
	if os.IsNotExist(err) && index.Count == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if committed != *index {
		return errors.New("committed history checkpoint mismatch")
	}
	return nil
}

// During recovery the durable checkpoint may describe either the old prefix or
// the completed batch (SQL/response outcome was unknown). Verify either before
// extending any tail; never rewrite a divergent committed prefix.
func (s *Store) checkPendingCommit(f *os.File, r identity, intent appendIntent, prefix *historyIndex) error {
	var committed historyIndex
	err := fileio.ReadJSON(s.commitPath(r), &committed)
	if os.IsNotExist(err) && prefix.Count == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if committed.End == intent.Offset {
		return s.checkCommit(r, prefix)
	}
	if committed.End != intent.Offset+int64(len(intent.Data)) {
		return errors.New("committed checkpoint outside append boundary")
	}
	actual, err := scanHistory(io.NewSectionReader(f, 0, committed.End), r)
	if err != nil {
		return err
	}
	if committed != *actual {
		return errors.New("committed history checkpoint mismatch")
	}
	return nil
}
