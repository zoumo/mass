package file

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

type historySession struct {
	identity     identity
	mu           sync.Mutex
	log          *sessionWAL
	walErr       error // Permanent corruption observed before releasing a handle.
	bound        bool
	end          walPosition
	durable      walPosition
	pendingBytes int64
	syncErr      error
	frozen       bool
	discarding   bool
	generation   uint64 // Writes to frozen and generation also hold projectionMu.
	lastUse      time.Time

	// Projection settlement must be able to update these fields while a
	// WAL operation holds mu. If both locks are needed, take mu first.
	projectionMu  sync.Mutex
	projected     uint64
	backlog       int64
	projectionErr error
}

type projectionLimits struct {
	records   uint64
	bytes     int64
	freeBytes uint64
	idle      time.Duration
	flush     time.Duration
}

func defaultProjectionLimits() projectionLimits {
	return projectionLimits{records: 16_384, bytes: 128 << 20, freeBytes: 64 << 20, idle: time.Minute, flush: historyFlushInterval}
}

var (
	errHistoryBacklog = errors.New("event history projection backlog limit reached")
	errHistoryDisk    = errors.New("event history disk reserve reached")
)

func (s *Store) session(id string) *historySession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

func (s *Store) sessionList() []*historySession {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*historySession, 0, len(s.sessions))
	for _, session := range s.sessions {
		list = append(list, session)
	}
	return list
}

func (s *Store) appendSession(id string, records []events.SessionEvent) (*historySession, error) {
	if err := resource.ValidateSessionID(id); err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, errors.New("empty history batch")
	}
	r := identity{SessionID: id, Namespace: records[0].Namespace, Name: records[0].SessionName}
	if !fileio.SafeComponent(r.Namespace) || !fileio.SafeComponent(r.Name) {
		return nil, errors.New("invalid event log name")
	}
	session := s.session(id)
	if session != nil {
		r = session.identity
	}
	for _, e := range records {
		if err := validateEvent(r, e); err != nil {
			return nil, err
		}
	}
	if session == nil {
		// Validate the whole first batch before claiming a Session ID or
		// creating any authority. A conflicting batch must leave no binding.
		n, bytes, err := estimateFirstBatch(records)
		if err != nil {
			return nil, err
		}
		newSession := &historySession{identity: r}
		if err := s.admitHistory(newSession, n, bytes); err != nil {
			return nil, err
		}
		s.mu.Lock()
		session = s.sessions[id]
		if session == nil {
			s.sessions[id] = newSession
			session = newSession
		}
		s.mu.Unlock()
		if session.identity != r {
			return nil, errors.New("event identity mismatch")
		}
	}
	return session, nil
}

func (s *Store) ensureWAL(session *historySession) error {
	if session.discarding {
		return store.ErrNotFound
	}
	if session.walErr != nil {
		return session.walErr
	}
	if session.log != nil {
		return nil
	}
	var log *sessionWAL
	var err error
	if session.bound {
		log, err = openSessionWAL(s.dir, session.identity, 0)
	} else {
		log, err = createSessionWAL(s.dir, session.identity, 0)
	}
	if err != nil {
		return err
	}
	position, err := log.confirmed()
	if err != nil || position != session.end {
		return errors.Join(err, log.close(), fmt.Errorf("%w: confirmed WAL changed for Session %s", errWALCorrupt, session.identity.SessionID))
	}
	session.log, session.bound = log, true
	return nil
}

// Append returns the durable WAL tail after confirming this batch.
func (s *Store) Append(id string, records []events.SessionEvent) (*string, error) {
	position, _, err := s.appendBatch(id, records, true)
	if err != nil || position.eventID == "" {
		return nil, err
	}
	return &position.eventID, nil
}

// AppendLive returns the IDs newly written by this batch. The background
// flusher confirms durability before the SQLite projection can expose them.
func (s *Store) AppendLive(id string, records []events.SessionEvent) (map[string]struct{}, error) {
	_, added, err := s.appendBatch(id, records, false)
	return added, err
}

func (s *Store) appendBatch(id string, records []events.SessionEvent, durable bool) (walPosition, map[string]struct{}, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	if err := s.usable(true); err != nil {
		return walPosition{}, nil, err
	}
	session, err := s.appendSession(id, records)
	if err != nil {
		return walPosition{}, nil, err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := s.ensureWAL(session); err != nil {
		return walPosition{}, nil, err
	}
	session.lastUse = time.Now()
	if session.syncErr != nil {
		return walPosition{}, nil, session.syncErr
	}
	position, added, err := session.log.appendBatch(records, func(prepared []walRecord) error {
		var bytes int64
		for _, record := range prepared {
			bytes += int64(len(record.data))
		}
		if err := s.admitHistory(session, uint64(len(prepared)), bytes); err != nil {
			return err
		}
		session.pendingBytes = bytes
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrReplicaNotReady) && !session.frozen {
			session.projectionMu.Lock()
			session.generation++
			session.frozen = true
			session.projectionMu.Unlock()
			s.notifyProjection()
		}
		return walPosition{}, nil, err
	}
	resolved := session.frozen
	session.end = position
	session.projectionMu.Lock()
	session.frozen = false
	session.backlog += session.pendingBytes
	session.projectionMu.Unlock()
	session.pendingBytes = 0
	if resolved {
		s.notifyProjection()
	}
	if durable {
		return position, nil, s.flushHistoryLocked(session)
	}
	ids := make(map[string]struct{}, len(added))
	for _, record := range added {
		ids[record.id] = struct{}{}
	}
	return position, ids, nil
}

// estimateFirstBatch checks admission before creating any on-disk binding.
func estimateFirstBatch(records []events.SessionEvent) (uint64, int64, error) {
	var size int64
	seen := make(map[string][sha256.Size]byte, len(records))
	for _, record := range records {
		raw, err := json.Marshal(record.WithoutNative())
		if err != nil {
			return 0, 0, err
		}
		hash := sha256.Sum256(raw)
		if old, ok := seen[record.EventID]; ok {
			if old != hash {
				return 0, 0, errors.New("eventId content conflict")
			}
			continue
		}
		seen[record.EventID] = hash
		size += int64(len(raw))
	}
	return uint64(len(seen)), size, nil
}

func (s *Store) admitHistory(session *historySession, n uint64, bytes int64) error {
	if n == 0 {
		return nil
	}
	session.projectionMu.Lock()
	pending := session.end.index - session.projected
	backlog := session.backlog
	session.projectionMu.Unlock()
	if pending+n > s.limits.records || backlog+bytes > s.limits.bytes && (pending != 0 || n != 1) {
		return errHistoryBacklog
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &disk); err != nil {
		return err
	}
	if disk.Bavail*uint64(disk.Bsize) < s.limits.freeBytes+uint64(bytes) {
		return errHistoryDisk
	}
	return nil
}

// closeWAL runs under the Session lock or after the Store has drained
// its workers. A scratch close error still releases both owned handles.
func (session *historySession) closeWAL() error {
	err := session.log.close()
	if session.log.closed {
		session.walErr = session.log.bad
		session.log = nil
	}
	return err
}

func (s *Store) notifyProjection() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Close waits for in-flight appends, drains the confirmed WAL prefix, then
// releases authority and projection handles even if the database is unavailable.
func (s *Store) Close() error {
	s.gate.Lock()
	if s.closed {
		s.gate.Unlock()
		<-s.closeDone
		return s.closeErr
	}
	s.closed = true
	s.gate.Unlock()
	defer close(s.closeDone)
	var err error
	if s.flushStop != nil {
		close(s.flushStop)
		err = <-s.flushed
	}
	if s.stop != nil {
		close(s.stop)
		err = errors.Join(err, <-s.projected)
	}
	for _, session := range s.sessionList() {
		if session.log != nil {
			err = errors.Join(err, session.closeWAL())
		} else {
			err = errors.Join(err, session.walErr)
		}
	}
	err = errors.Join(err, s.sql.close())
	if s.lock != nil {
		err = errors.Join(err, s.lock.Close())
	}
	s.closeErr = err
	return err
}
