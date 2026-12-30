package file

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const (
	walIdentityFile = "identity.json"
	firstWALSegment = "00000000000000000001"
)

var errWALCorrupt = errors.New("corrupt event WAL")

func sessionWALDirName(id string) string {
	if parsed, err := uuid.Parse(id); err == nil && parsed.String() == id {
		return id
	}
	return "id-" + base64.RawURLEncoding.EncodeToString([]byte(id))
}

func walBinding(root string, r identity, create bool) (string, error) {
	if resource.ValidateSessionID(r.SessionID) != nil || !fileio.SafeComponent(r.Namespace) || !fileio.SafeComponent(r.Name) {
		return "", errors.New("invalid event log identity")
	}
	if err := fileio.CheckPath(root, true); err != nil {
		return "", err
	}
	path := root
	for _, part := range []string{"sessions", r.Namespace, r.Name, "eventlogs", sessionWALDirName(r.SessionID)} {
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
	identityPath := filepath.Join(binding, walIdentityFile)
	var existing identity
	if err := fileio.ReadJSON(identityPath, &existing); err == nil {
		return openBoundWAL(binding, r, segmentSize)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	temps, err := unboundWALTemps(binding)
	if err != nil {
		return nil, err
	}
	for _, path := range temps {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	opts := walOptions(segmentSize)
	log, err := wal.Open(binding, &opts)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(log.Sync(), fileio.SyncDirectory(binding)); err != nil {
		return nil, errors.Join(err, log.Close())
	}
	if err := fileio.AtomicFile(identityPath, r); err != nil {
		return nil, errors.Join(err, log.Close())
	}
	index, err := newWALIndex()
	if err != nil {
		return nil, errors.Join(err, closeWALHandle(log))
	}
	return newSessionWAL(binding, r, opts, log, index, walState{}), nil
}

// unboundWALTemps identifies files left by an interrupted identity write.
// The empty first segment must already exist when AtomicFile runs.
func unboundWALTemps(binding string) ([]string, error) {
	entries, err := os.ReadDir(binding)
	if err != nil {
		return nil, err
	}
	var first bool
	var temps []os.FileInfo
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("unexpected storage entry: %s", filepath.Join(binding, entry.Name()))
		}
		switch {
		case entry.Name() == firstWALSegment:
			if info.Size() != 0 {
				return nil, errors.New("unbound WAL contains history")
			}
			first = true
		case strings.HasPrefix(entry.Name(), ".write-") && entry.Name() != ".write-":
			temps = append(temps, info)
		default:
			return nil, fmt.Errorf("unbound WAL contains unknown data: %s", entry.Name())
		}
	}
	if len(temps) == 0 {
		return nil, nil
	}
	if !first {
		return nil, errors.New("unbound WAL has identity temporaries without a first segment")
	}

	dirName := filepath.Base(binding)
	id := dirName
	if encoded, ok := strings.CutPrefix(dirName, "id-"); ok {
		decoded, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("invalid unbound WAL directory %q: %w", dirName, err)
		}
		id = string(decoded)
	}
	if resource.ValidateSessionID(id) != nil || sessionWALDirName(id) != dirName {
		return nil, fmt.Errorf("invalid unbound WAL directory %q", dirName)
	}
	sessionDir := filepath.Dir(filepath.Dir(binding))
	expected, err := json.Marshal(identity{
		Namespace: filepath.Base(filepath.Dir(sessionDir)),
		Name:      filepath.Base(sessionDir),
		SessionID: id,
	})
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, temp := range temps {
		path := filepath.Join(binding, temp.Name())
		if temp.Size() > int64(len(expected)) {
			return nil, fmt.Errorf("unbound WAL contains unknown data: %s", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if !bytes.HasPrefix(expected, data) {
			return nil, fmt.Errorf("unbound WAL contains unknown data: %s", path)
		}
		paths = append(paths, path)
	}
	return paths, nil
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
	var existing identity
	if err := fileio.ReadJSON(filepath.Join(binding, walIdentityFile), &existing); err != nil {
		return nil, err
	}
	if existing != r {
		return nil, errors.New("event log identity mismatch")
	}
	opts := walOptions(segmentSize)
	log, index, state, err := openIndexedWAL(binding, r, opts, walState{}, nil)
	if err != nil {
		return nil, err
	}
	return newSessionWAL(binding, r, opts, log, index, state), nil
}

func openIndexedWAL(path string, r identity, opts wal.Options, confirmed walState, pending []walEntry) (*wal.Log, *walIndex, walState, error) {
	index, state, err := buildWALIndex(path, r, confirmed, pending)
	if err != nil {
		return nil, nil, walState{}, err
	}
	log, err := openScannedWAL(path, opts, state.end)
	if err != nil {
		return nil, nil, walState{}, errors.Join(err, index.file.Close())
	}
	return log, index, state, nil
}

func buildWALIndex(path string, r identity, confirmed walState, pending []walEntry) (_ *walIndex, _ walState, result error) {
	index, err := newWALIndex()
	if err != nil {
		return nil, walState{}, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, index.file.Close())
		}
	}()
	var verify func(walState, walEntry) error
	if confirmed.end != 0 || pending != nil {
		verify = func(state walState, entry walEntry) error {
			switch {
			case state.end == confirmed.end && state.prefix != confirmed.prefix:
				return fmt.Errorf("%w: confirmed WAL prefix changed through index %d", errWALCorrupt, confirmed.end)
			case state.end > confirmed.end:
				offset := state.end - confirmed.end - 1
				if offset >= uint64(len(pending)) {
					return fmt.Errorf("%w: recovered end %d is outside the expected batch", errWALCorrupt, state.end)
				}
				if entry != pending[offset] {
					return fmt.Errorf("%w: recovered WAL batch differs at index %d", errWALCorrupt, state.end)
				}
			}
			return nil
		}
	}
	state, err := scanWAL(path, r, 0, index, verify)
	if err != nil {
		return nil, walState{}, err
	}
	if state.end < confirmed.end {
		return nil, walState{}, fmt.Errorf("%w: recovered end %d precedes confirmed index %d", errWALCorrupt, state.end, confirmed.end)
	}
	return index, state, nil
}

// tidwall's Open may modify the log if it sees truncation markers. Its Read
// also assumes there are no holes between segments. Validate the on-disk
// append-only format before handing it to the library. A nonzero through
// position bounds read-only validation to an already projected prefix.
func scanWAL(path string, r identity, through uint64, index *walIndex, verify func(walState, walEntry) error) (walState, error) {
	var state walState
	if err := fileio.CheckPath(path, true); err != nil {
		return state, err
	}
	children, err := os.ReadDir(path)
	if err != nil {
		return state, err
	}
	segments := 0
	for _, child := range children {
		if child.Name() == walIdentityFile {
			continue
		}
		if segments != 0 && state.tailBytes == 0 {
			return state, fmt.Errorf("%w: empty non-tail segment", errWALCorrupt)
		}
		segment := filepath.Join(path, child.Name())
		if err := fileio.CheckPath(segment, false); err != nil {
			return state, err
		}
		start, err := strconv.ParseUint(child.Name(), 10, 64)
		if err != nil || fmt.Sprintf("%020d", start) != child.Name() || start != state.end+1 {
			return state, fmt.Errorf("%w: unexpected segment %q, want index %d", errWALCorrupt, child.Name(), state.end+1)
		}
		if err := scanWALSegment(segment, r, through, &state, index, verify); err != nil {
			return state, fmt.Errorf("WAL segment %s at index %d: %w", child.Name(), state.end+1, err)
		}
		if through != 0 && state.end == through {
			return state, nil
		}
		segments++
	}
	if segments == 0 {
		return state, fmt.Errorf("%w: missing first segment", errWALCorrupt)
	}
	return state, nil
}

func scanWALSegment(path string, r identity, through uint64, state *walState, index *walIndex, verify func(walState, walEntry) error) (result error) {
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
	for left := info.Size(); left > 0 && (through == 0 || state.end < through); {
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
		if index == nil {
			state.end++
			state.last = e.EventID
			if !e.Private() {
				state.publicTip = walPosition{index: state.end, eventID: e.EventID}
			}
		} else {
			entry := walEntry{e.EventID, sha256.Sum256(body)}
			state.advance(entry)
			if verify != nil {
				if err := verify(*state, entry); err != nil {
					return err
				}
			}
			if err := index.insert(state.end, entry); err != nil {
				if errors.Is(err, errDuplicateWALID) {
					return fmt.Errorf("%w: %w", errWALCorrupt, err)
				}
				return err
			}
		}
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
	if err := errors.Join(log.Sync(), fileio.SyncDirectory(path)); err != nil {
		return nil, errors.Join(err, log.Close())
	}
	return log, nil
}
