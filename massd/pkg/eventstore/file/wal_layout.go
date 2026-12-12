package file

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const (
	walDirName      = "events.jsonl.wal"
	firstWALSegment = "00000000000000000001"
)

var errWALCorrupt = errors.New("corrupt event WAL")

func walBinding(root string, r identity, create bool) (string, error) {
	if resource.ValidateSessionID(r.SessionID) != nil || !fileio.SafeComponent(r.Namespace) || !fileio.SafeComponent(r.Name) {
		return "", errors.New("invalid event log identity")
	}
	if err := fileio.CheckPath(root, true); err != nil {
		return "", err
	}
	path := root
	for _, part := range []string{"sessions", r.Namespace, r.Name, "eventlogs", base64.RawURLEncoding.EncodeToString([]byte(r.SessionID))} {
		parent := path
		path = filepath.Join(path, part)
		if create {
			// A newly created parent must be durable before its child can be
			// relied on, including when retrying a failed directory sync.
			err := os.Mkdir(path, 0o700)
			if os.IsExist(err) {
				err = fileio.CheckPath(path, true)
			}
			if err != nil {
				return "", err
			}
			if err := fileio.SyncDirectory(parent); err != nil {
				return "", err
			}
		} else if err := fileio.CheckPath(path, true); err != nil {
			return "", err
		}
	}
	return path, nil
}

func walOptions(segmentSize int) wal.Options {
	if segmentSize <= 0 {
		segmentSize = wal.DefaultOptions.SegmentSize
	}
	return wal.Options{
		NoSync: true, SegmentSize: segmentSize, LogFormat: wal.Binary,
		DirPerms: 0o700, FilePerms: 0o600,
	}
}

// createSessionWAL is a writer-only path for a new binding. The empty first
// segment is durable before identity.json commits the binding. No event may
// be appended before that identity is durable.
func createSessionWAL(root string, r identity, segmentSize int) (*sessionWAL, error) {
	binding, err := walBinding(root, r, true)
	if err != nil {
		return nil, err
	}
	identityPath := filepath.Join(binding, "identity.json")
	var existing identity
	if err := fileio.ReadJSON(identityPath, &existing); err == nil {
		return openBoundWAL(binding, r, segmentSize)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := checkUnboundWAL(binding); err != nil {
		return nil, err
	}
	path := filepath.Join(binding, walDirName)
	if err := fileio.EnsureDirectory(path); err != nil {
		return nil, err
	}
	opts := walOptions(segmentSize)
	log, err := wal.Open(path, &opts)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(log.Sync(), fileio.SyncDirectory(path), fileio.SyncDirectory(binding)); err != nil {
		return nil, errors.Join(err, log.Close())
	}
	if err := fileio.AtomicFile(identityPath, r); err != nil {
		return nil, errors.Join(err, log.Close())
	}
	return newSessionWAL(path, r, opts, log, walState{ids: make(map[string]walRef)}), nil
}

// Startup may ignore an unfinished binding only when it contains no history.
func checkUnboundWAL(binding string) error {
	entries, err := os.ReadDir(binding)
	if err != nil || len(entries) == 0 {
		return err
	}
	if len(entries) != 1 || entries[0].Name() != walDirName {
		return errors.New("unbound event directory contains unknown data")
	}
	path := filepath.Join(binding, walDirName)
	if err := fileio.CheckPath(path, true); err != nil {
		return err
	}
	children, err := os.ReadDir(path)
	if err != nil || len(children) == 0 {
		return err
	}
	if len(children) != 1 || children[0].Name() != firstWALSegment {
		return errors.New("unbound WAL contains unknown data")
	}
	segment := filepath.Join(path, firstWALSegment)
	if err := fileio.CheckPath(segment, false); err != nil {
		return err
	}
	info, err := children[0].Info()
	if err != nil {
		return err
	}
	if info.Size() != 0 {
		return errors.New("unbound WAL contains history")
	}
	return nil
}

// openSessionWAL only opens an existing bound WAL. The Store's process-wide
// writer lock must be held, even when the handle is opened for projection.
func openSessionWAL(root string, r identity, segmentSize int) (*sessionWAL, error) {
	binding, err := walBinding(root, r, false)
	if err != nil {
		return nil, err
	}
	return openBoundWAL(binding, r, segmentSize)
}

func openBoundWAL(binding string, r identity, segmentSize int) (*sessionWAL, error) {
	path := filepath.Join(binding, walDirName)
	var existing identity
	if err := fileio.ReadJSON(filepath.Join(binding, "identity.json"), &existing); err != nil {
		return nil, err
	}
	if existing != r {
		return nil, errors.New("event log identity mismatch")
	}
	if err := fileio.CheckPath(path, true); os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: missing WAL directory for session %s", errWALCorrupt, r.SessionID)
	} else if err != nil {
		return nil, err
	}
	state, err := scanWAL(path, r)
	if err != nil {
		return nil, err
	}
	opts := walOptions(segmentSize)
	log, err := openScannedWAL(path, opts, state.end)
	if err != nil {
		return nil, err
	}
	return newSessionWAL(path, r, opts, log, state), nil
}

// tidwall's Open may modify the log if it sees truncation markers. Its Read
// also assumes there are no holes between segments. Validate the on-disk
// append-only format before handing it to the library.
func scanWAL(path string, r identity) (walState, error) {
	state := walState{ids: make(map[string]walRef)}
	if err := fileio.CheckPath(path, true); err != nil {
		return state, err
	}
	children, err := os.ReadDir(path)
	if err != nil {
		return state, err
	}
	if len(children) == 0 {
		return state, fmt.Errorf("%w: missing first segment", errWALCorrupt)
	}
	for i, child := range children {
		segment := filepath.Join(path, child.Name())
		if err := fileio.CheckPath(segment, false); err != nil {
			return state, err
		}
		start, err := strconv.ParseUint(child.Name(), 10, 64)
		if err != nil || fmt.Sprintf("%020d", start) != child.Name() || start != state.end+1 {
			return state, fmt.Errorf("%w: unexpected segment %q, want index %d", errWALCorrupt, child.Name(), state.end+1)
		}
		if err := scanWALSegment(segment, r, &state); err != nil {
			return state, fmt.Errorf("WAL segment %s at index %d: %w", child.Name(), state.end+1, err)
		}
		if state.tailBytes == 0 && i+1 != len(children) {
			return state, fmt.Errorf("%w: empty non-tail segment %s", errWALCorrupt, child.Name())
		}
	}
	return state, nil
}

func scanWALSegment(path string, r identity, state *walState) (result error) {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	reader := bufio.NewReader(f)
	state.tailBytes = info.Size()
	var body []byte
	for left := info.Size(); left > 0; {
		size, err := binary.ReadUvarint(reader)
		header := int64(uvarintBytes(size))
		if err != nil || size == 0 || left < header || size > uint64(left-header) || size > uint64(int(^uint(0)>>1)) {
			return fmt.Errorf("%w: invalid or incomplete binary frame", errWALCorrupt)
		}
		if int(size) > cap(body) {
			body = make([]byte, int(size))
		}
		body = body[:int(size)]
		if _, err := io.ReadFull(reader, body); err != nil {
			return fmt.Errorf("%w: incomplete frame: %w", errWALCorrupt, err)
		}
		e, err := decodeWALEvent(r, body)
		if err != nil {
			return fmt.Errorf("%w: %w", errWALCorrupt, err)
		}
		if _, ok := state.ids[e.EventID]; ok {
			return fmt.Errorf("%w: duplicate event ID %s", errWALCorrupt, e.EventID)
		}
		state.end++
		state.last = e.EventID
		state.ids[e.EventID] = walRef{index: state.end, digest: sha256.Sum256(body)}
		left -= header + int64(size)
	}
	return nil
}

func uvarintBytes(size uint64) int {
	var b [binary.MaxVarintLen64]byte
	return binary.PutUvarint(b[:], size)
}

func openScannedWAL(path string, opts wal.Options, end uint64) (*wal.Log, error) {
	log, err := wal.Open(path, &opts)
	if err != nil {
		return nil, err
	}
	last, err := log.LastIndex()
	if err != nil || last != end {
		return nil, errors.Join(err, fmt.Errorf("%w: scanned end %d differs from WAL end %d", errWALCorrupt, end, last), log.Close())
	}
	// A previous process might have stopped after writing a full frame but
	// before acknowledging it. Earlier segments are synced by rotation.
	if err := errors.Join(log.Sync(), fileio.SyncDirectory(path), fileio.SyncDirectory(filepath.Dir(path))); err != nil {
		return nil, errors.Join(err, log.Close())
	}
	return log, nil
}
