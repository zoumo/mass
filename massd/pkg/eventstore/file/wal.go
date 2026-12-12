package file

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

type walPosition struct {
	index   uint64
	eventID string
}

type walRef struct {
	index  uint64
	digest [sha256.Size]byte
}

type walState struct {
	end       uint64
	last      string
	tailBytes int64
	prefix    [sha256.Size]byte
}

// The ordered frame digests commit to the complete written prefix. Recovery
// checks the digest exactly at the previously confirmed position.
func (s *walState) advance(entry walEntry) {
	var pair [2 * sha256.Size]byte
	copy(pair[:sha256.Size], s.prefix[:])
	copy(pair[sha256.Size:], entry.digest[:])
	s.prefix = sha256.Sum256(pair[:])
	s.end++
	s.last = entry.id
}

type walEntry struct {
	id     string
	digest [sha256.Size]byte
}

type walRecord struct {
	walEntry
	data []byte
}

// sessionWAL owns the one handle and confirmed index for a Session. Calls
// serialize even reads because tidwall Read can mutate its segment cache.
type sessionWAL struct {
	mu     sync.Mutex
	log    *wal.Log
	path   string
	id     identity
	opts   wal.Options
	state  walState
	index  *walIndex
	closed bool
	bad    error

	// The original ordered IDs and digests suffice to settle an ambiguous
	// batch. Do not keep a second in-memory copy of event bodies.
	pending []walEntry

	writeBatch func(*wal.Log, *wal.Batch) error
	syncDir    func(string) error
	syncLog    func(*wal.Log) error
}

func newSessionWAL(path string, r identity, opts wal.Options, log *wal.Log, index *walIndex, state walState) *sessionWAL {
	return &sessionWAL{
		path: path, id: r, opts: opts, log: log, index: index, state: state,
		writeBatch: (*wal.Log).WriteBatch, syncDir: fileio.SyncDirectory, syncLog: (*wal.Log).Sync,
	}
}

func decodeWALEvent(r identity, body []byte) (events.SessionEvent, error) {
	var e events.SessionEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return e, fmt.Errorf("invalid WAL event: %w", err)
	}
	return e, validateEvent(r, e)
}

func (w *sessionWAL) appendBatch(records []events.SessionEvent, admit func([]walRecord) error) (walPosition, []walRecord, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.bad != nil {
		return walPosition{}, nil, w.usable()
	}

	state := w.state
	// A scratch write failed after the WAL write. Restore the index before
	// classifying the retry, using only the previously confirmed prefix.
	rebuilt := w.index == nil
	if rebuilt {
		var err error
		state, err = w.reopen()
		if err != nil {
			return walPosition{}, nil, unknownWAL(err)
		}
	}
	prepared, err := w.prepare(records)
	if err != nil {
		return walPosition{}, nil, err
	}
	toWrite := prepared
	if w.pending != nil {
		if len(w.pending) != len(prepared) || !slices.EqualFunc(w.pending, prepared, func(a walEntry, b walRecord) bool {
			return a == b.walEntry
		}) {
			return walPosition{}, nil, unknownWAL(errors.New("retry must match the original WAL batch"))
		}
		if !rebuilt {
			state, err = w.reopen()
			if err != nil {
				return walPosition{}, nil, unknownWAL(err)
			}
		}
		// Keep the original pending batch through any further write errors.
		toWrite = prepared[state.end-w.state.end:]
	} else if admit != nil {
		if err := admit(prepared); err != nil {
			return walPosition{}, nil, err
		}
	}
	if err := w.write(&state, toWrite); err != nil {
		if w.pending == nil {
			w.pending = make([]walEntry, len(prepared))
			for i, rec := range prepared {
				w.pending[i] = rec.walEntry
			}
		}
		return walPosition{}, nil, unknownWAL(err)
	}
	w.state, w.pending = state, nil
	return walPosition{state.end, state.last}, prepared, nil
}

func (w *sessionWAL) prepare(records []events.SessionEvent) ([]walRecord, error) {
	if len(records) == 0 {
		return nil, errors.New("empty history batch")
	}
	newIDs := make(map[string][sha256.Size]byte, len(records))
	prepared := make([]walRecord, 0, len(records))
	for _, e := range records {
		if err := validateEvent(w.id, e); err != nil {
			return nil, err
		}
		data, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		ref, err := w.index.find(e.EventID)
		if err != nil {
			return nil, err
		}
		if ref.index != 0 && ref.index <= w.state.end {
			if ref.digest != digest {
				return nil, errors.New("eventId content conflict")
			}
			continue
		}
		if old, ok := newIDs[e.EventID]; ok {
			if old != digest {
				return nil, errors.New("eventId content conflict")
			}
			continue
		}
		newIDs[e.EventID] = digest
		prepared = append(prepared, walRecord{walEntry{e.EventID, digest}, data})
	}
	return prepared, nil
}

func (w *sessionWAL) write(state *walState, records []walRecord) error {
	if len(records) == 0 {
		return nil
	}
	var batch wal.Batch
	tail := state.tailBytes
	rotated := tail > int64(w.opts.SegmentSize)
	if rotated {
		tail = 0
	}
	for i, rec := range records {
		batch.Write(state.end+uint64(i)+1, rec.data)
		tail += int64(len(rec.data) + uvarintBytes(uint64(len(rec.data))))
		if tail >= int64(w.opts.SegmentSize) {
			// v1.2.1 rotates after the complete frame, including when it
			// is the last frame in the batch. The new tail may be empty.
			tail, rotated = 0, true
		}
	}

	if err := w.writeBatch(w.log, &batch); err != nil {
		return fmt.Errorf("WAL WriteBatch: %w", err)
	}
	if rotated {
		// There can be multiple new segments in one batch. Sync their
		// shared parent once, after WriteBatch synced rolled segments.
		// The current tail is confirmed by the next sync barrier.
		if err := w.syncDir(w.path); err != nil {
			return fmt.Errorf("WAL segment directory sync: %w", err)
		}
	}
	for _, rec := range records {
		state.advance(rec.walEntry)
		if err := w.index.insert(state.end, rec.walEntry); err != nil {
			closeErr := w.index.file.Close()
			w.index = nil
			return errors.Join(err, closeErr)
		}
	}
	state.tailBytes = tail
	return nil
}

func unknownWAL(cause error) error {
	return fmt.Errorf("outcome_unknown: %w: %w", store.ErrReplicaNotReady, cause)
}

func (w *sessionWAL) reopen() (walState, error) {
	if w.log != nil {
		if err := closeWALHandle(w.log); err != nil {
			return walState{}, fmt.Errorf("close uncertain WAL: %w", err)
		}
		w.log = nil
	}
	var onDisk identity
	if err := fileio.ReadJSON(filepath.Join(w.path, walIdentityFile), &onDisk); err != nil {
		return walState{}, err
	}
	if onDisk != w.id {
		return walState{}, errors.New("event log identity changed")
	}
	log, index, state, err := openIndexedWAL(w.path, w.id, w.opts, w.state, w.pending)
	if err != nil {
		return walState{}, err
	}
	oldIndex := w.index
	w.log, w.index = log, index
	if oldIndex != nil {
		return state, oldIndex.file.Close()
	}
	return state, nil
}

func (w *sessionWAL) usable() error {
	switch {
	case w.closed:
		return wal.ErrClosed
	case w.bad != nil:
		return w.bad
	case w.pending != nil:
		return unknownWAL(errors.New("WAL batch requires recovery"))
	default:
		return nil
	}
}

func (w *sessionWAL) confirmed() (walPosition, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return walPosition{}, err
	}
	return walPosition{w.state.end, w.state.last}, nil
}

func (w *sessionWAL) indexOf(eventID string) (uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return 0, err
	}
	ref, err := w.index.find(eventID)
	return ref.index, err
}

func (w *sessionWAL) sync(recovering bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return err
	}
	if recovering {
		// Reopen validates the identity and complete written prefix before it
		// declares a fresh commit barrier. No published UUID is replayed.
		state, err := w.reopen()
		if err != nil {
			return err
		}
		w.state = state
	}
	return w.syncLog(w.log)
}

func (w *sessionWAL) read(index uint64) (events.SessionEvent, []byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return events.SessionEvent{}, nil, err
	}
	if index == 0 || index > w.state.end {
		return events.SessionEvent{}, nil, wal.ErrNotFound
	}
	if w.log == nil {
		return events.SessionEvent{}, nil, unknownWAL(errors.New("WAL handle unavailable after failed reopen"))
	}
	data, err := w.log.Read(index)
	if err == nil {
		var e events.SessionEvent
		e, err = decodeWALEvent(w.id, data)
		if err == nil {
			var entry walEntry
			entry, err = w.index.refAt(index)
			if err == nil && entry == (walEntry{e.EventID, sha256.Sum256(data)}) {
				return e, data, nil
			}
			if err == nil {
				err = errors.New("record does not match its confirmed ID or content")
			}
		}
	}
	// ErrNotFound in the confirmed range is corruption, not end of log.
	w.bad = fmt.Errorf("%w: confirmed WAL index %d: %w", errWALCorrupt, index, err)
	return events.SessionEvent{}, nil, w.bad
}

func (w *sessionWAL) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	result := w.usable()
	if w.log != nil {
		if err := closeWALHandle(w.log); err != nil {
			return errors.Join(result, err)
		}
		w.log = nil
	}
	if w.index != nil {
		result = errors.Join(result, w.index.file.Close())
		w.index = nil
	}
	w.closed = true
	return result
}

// Rotation closes the previous tail before creating the next one. On a
// failed create v1.2.1 leaves no tail handle, so Close reports os.ErrInvalid.
func closeWALHandle(log *wal.Log) error {
	if err := log.Close(); !errors.Is(err, os.ErrInvalid) && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}
