package file

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
)

const (
	historyFlushInterval    = 50 * time.Millisecond
	historyFlushConcurrency = 8
)

// FlushHistory confirms the current written tail before a caller relies on it
// for recovery or a durable completion. It does not wait for SQLite.
func (s *Store) FlushHistory(id string) error {
	s.gate.RLock()
	defer s.gate.RUnlock()
	if err := s.usable(true); err != nil {
		return err
	}
	if err := resource.ValidateSessionID(id); err != nil {
		return err
	}
	session := s.session(id)
	if session == nil {
		return nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return s.flushHistoryLocked(session)
}

func (s *Store) flushHistoryLocked(session *historySession) error {
	if session.discarding {
		return nil
	}
	if session.frozen {
		return unknownWAL(errors.New("WAL append outcome unresolved"))
	}
	if session.durable.index == session.end.index {
		return nil
	}
	if err := session.log.sync(session.syncErr != nil); err != nil {
		if session.syncErr == nil {
			slog.Warn("session WAL sync failed", "session_id", session.identity.SessionID, "error", err)
		}
		session.syncErr = unknownWAL(fmt.Errorf("WAL sync: %w", err))
		return session.syncErr
	}
	session.durable = session.end
	session.syncErr = nil
	s.notifyProjection()
	return nil
}

func (s *Store) runHistoryFlush() {
	// A tick dispatches work without waiting for the previous tick's workers.
	// Reserve a slot before trying a Session lock so a contended Session
	// never occupies a worker or queues another job.
	slots := make(chan struct{}, historyFlushConcurrency)
	var workers sync.WaitGroup
	tick := time.NewTicker(s.limits.flush)
	defer tick.Stop()
	idle := time.NewTicker(s.limits.idle)
	defer idle.Stop()
running:
	for {
		var flush bool
		select {
		case <-s.flushStop:
			break running
		case <-tick.C:
			flush = true
		case <-idle.C:
		}
		for _, session := range s.sessionList() {
			select {
			case <-s.flushStop:
				break running
			case slots <- struct{}{}:
			}
			if !session.mu.TryLock() {
				<-slots
				continue
			}
			needed := session.durable.index != session.end.index || session.frozen
			if !flush {
				needed = s.idleHistoryLocked(session)
			}
			if !needed {
				session.mu.Unlock()
				<-slots
				continue
			}
			workers.Go(func() {
				defer func() { <-slots }()
				defer session.mu.Unlock()
				if flush {
					_ = s.flushHistoryLocked(session)
				} else if err := session.closeWAL(); err != nil {
					slog.Warn("idle session WAL close failed", "session_id", session.identity.SessionID, "error", err)
				}
			})
		}
	}
	workers.Wait()
	s.flushed <- s.flushHistoryRound()
}

func (s *Store) idleHistoryLocked(session *historySession) bool {
	// Projection owns handles opened solely for startup catch-up.
	if session.log == nil || session.lastUse.IsZero() || session.frozen || session.syncErr != nil ||
		session.durable.index != session.end.index || time.Since(session.lastUse) < s.limits.idle {
		return false
	}
	session.projectionMu.Lock()
	defer session.projectionMu.Unlock()
	return session.projected == session.end.index
}

// flushHistoryRound is the final, blocking drain after periodic work has stopped.
func (s *Store) flushHistoryRound() error {
	sessions := s.sessionList()
	var dirty []*historySession
	for _, session := range sessions {
		session.mu.Lock()
		if session.end.index > session.durable.index || session.frozen {
			dirty = append(dirty, session)
		}
		session.mu.Unlock()
	}
	count := min(len(dirty), historyFlushConcurrency)
	var failures [historyFlushConcurrency]error
	var workers sync.WaitGroup
	for worker := range count {
		workers.Go(func() {
			for i := worker; i < len(dirty); i += count {
				session := dirty[i]
				session.mu.Lock()
				err := s.flushHistoryLocked(session)
				session.mu.Unlock()
				if err != nil {
					failures[worker] = errors.Join(failures[worker], fmt.Errorf("flush Session %s: %w", session.identity.SessionID, err))
				}
			}
		})
	}
	workers.Wait()
	return errors.Join(failures[:count]...)
}
