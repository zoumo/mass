// Package file owns event logs and their disposable SQLite query projection.
package file

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"sync"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type identity struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	SessionID string `json:"sessionId"`
}
type Store struct {
	gate      sync.RWMutex // Protects public operations from Close, not projection transactions.
	mu        sync.Mutex   // Protects the Session map.
	dir       string
	lock      *os.File
	readOnly  bool
	closed    bool
	closeDone chan struct{}
	closeErr  error
	cursorKey string
	sessions  map[string]*historySession
	sql       *replicas

	wake          chan struct{}
	stop          chan struct{}
	projected     chan error
	limits        projectionLimits
	projectCommit func(*sql.Tx) error
	flushStop     chan struct{}
	flushed       chan error
}

func (s *Store) usable(write bool) error {
	if s.closed {
		return errors.New("event store closed")
	}
	if write && s.readOnly {
		return store.ErrReadOnly
	}
	return nil
}

func validateEvent(r identity, e events.SessionEvent) error {
	if err := e.Validate(); err != nil {
		return err
	}
	if !e.Persistent() {
		return errors.New("event is live-only")
	}
	if e.SessionID != r.SessionID || e.Namespace != r.Namespace || e.SessionName != r.Name {
		return errors.New("event identity mismatch")
	}
	return nil
}

type cursor struct {
	Session  string   `json:"session,omitempty"`
	Types    []string `json:"types"`
	Position uint64   `json:"position"`
	Order    string   `json:"order"`
}

func (s *Store) cursorMAC(id string, hideSessionID bool, payload []byte) []byte {
	mac := hmac.New(sha256.New, []byte(s.cursorKey))
	if hideSessionID {
		mac.Write([]byte("history-v7\x00" + id + "\x00"))
	}
	mac.Write(payload)
	return mac.Sum(nil)
}

func (s *Store) encodeCursor(id string, query store.HistoryQuery, position uint64, order string) (string, error) {
	c := cursor{Types: query.Types, Position: position, Order: order}
	if !query.HideSessionID {
		c.Session = id
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(append(s.cursorMAC(id, query.HideSessionID, b), b...)), nil
}

func effectiveHistoryOrder(order string) string {
	if order == "" {
		return store.HistoryOrderAsc
	}
	return order
}

func normalized(types []string) ([]string, error) {
	if types != nil && len(types) == 0 {
		return nil, runtime.InvalidArgument("empty types filter")
	}
	for _, kind := range types {
		if !events.PublicType(kind) {
			return nil, runtime.InvalidArgument("unknown event type")
		}
	}
	out := append([]string(nil), types...)
	sort.Strings(out)
	out = slices.Compact(out)
	return out, nil
}

func (s *Store) ListHistory(id string, q store.HistoryQuery) (store.HistoryPage, error) {
	snapshot, err := s.readHistory(id, q, maxHistoryRows, maxHistoryBytes)
	if err != nil {
		return store.HistoryPage{}, err
	}
	return snapshot.decode()
}

// Copy the selected payloads and their pagination metadata from one committed
// view. JSON decoding only needs these owned bytes, not the writer mutex.
func (s *Store) readHistory(id string, q store.HistoryQuery, maxRows int, maxBytes int64) (historySnapshot, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	empty := historySnapshot{}
	if err := s.usable(false); err != nil {
		return empty, err
	}
	if err := resource.ValidateSessionID(id); err != nil {
		return empty, err
	}
	types, err := normalized(q.Types)
	if err != nil {
		return empty, err
	}
	q.Types = types
	if q.Order != "" && q.Order != store.HistoryOrderAsc && q.Order != store.HistoryOrderDesc {
		return empty, runtime.InvalidArgument("invalid history order")
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Limit < 1 {
		return empty, runtime.InvalidArgument("limit must be positive")
	}
	var start uint64
	if q.After != "" {
		b, err := base64.RawURLEncoding.DecodeString(q.After)
		if err != nil || len(b) <= sha256.Size {
			return empty, runtime.InvalidArgument("invalid history cursor")
		}
		if !hmac.Equal(b[:sha256.Size], s.cursorMAC(id, q.HideSessionID, b[sha256.Size:])) {
			return empty, runtime.InvalidArgument("invalid history cursor")
		}
		cursorSession := id
		if q.HideSessionID {
			cursorSession = ""
		}
		var anchor cursor
		if fileio.Decode(b[sha256.Size:], &anchor) != nil || anchor.Session != cursorSession || !slices.Equal(anchor.Types, q.Types) {
			return empty, runtime.InvalidArgument("cursor does not match query")
		}
		if anchor.Order != effectiveHistoryOrder(q.Order) || anchor.Position == 0 && anchor.Order != store.HistoryOrderAsc {
			return empty, runtime.InvalidArgument("cursor does not match query")
		}
		start = anchor.Position
	}
	lock, err := s.layoutLock(false)
	if err != nil {
		return empty, err
	}
	defer lock.Close()
	tx, err := s.readProjection()
	if err != nil {
		return empty, err
	}
	defer func() { _ = tx.Rollback() }()
	snapshot, err := s.sqlHistory(tx, id, q, start, maxRows, maxBytes)
	return snapshot, projectionReadError(err)
}

// GetSyncProgress reads the same committed view as history queries.
func (s *Store) GetSyncProgress(id string) (*string, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	if err := s.usable(false); err != nil {
		return nil, err
	}
	if err := resource.ValidateSessionID(id); err != nil {
		return nil, err
	}
	lock, err := s.layoutLock(false)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	tx, err := s.readProjection()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	progress, err := s.sqlProgress(tx, id)
	return progress, projectionReadError(err)
}

// readProjection starts an independent SQLite read snapshot. The caller holds
// the shared layout lock, so a cooperating writer cannot replace the database.
func (s *Store) readProjection() (*sql.Tx, error) {
	info, err := os.Lstat(s.sql.path)
	if err != nil || !os.SameFile(info, s.sql.fileInfo) {
		return nil, fmt.Errorf("%w: projection replaced or missing", store.ErrReplicaNotReady)
	}
	tx, err := s.sql.reader.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", store.ErrReplicaNotReady, err)
	}
	return tx, nil
}
