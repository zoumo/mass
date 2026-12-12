package file

import (
	"fmt"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

// CommittedBounds captures an exclusive event-ID anchor and the inclusive WAL
// tail together. This recovery interface never advances the SQL projection.
func (s *Store) CommittedBounds(id, after string) (start, end uint64, err error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	session, err := s.lockCommitted(id)
	if err != nil {
		return 0, 0, err
	}
	if session == nil {
		if after != "" {
			return 0, 0, store.ErrNotFound
		}
		return 0, 0, nil
	}
	defer session.mu.Unlock()
	if after != "" {
		start, err = session.log.indexOf(after)
		if err != nil {
			return 0, 0, err
		}
		if start == 0 || start > session.durable.index {
			return 0, 0, store.ErrNotFound
		}
	}
	return start, session.durable.index, nil
}

// CommittedPosition resolves an event ID without relying on the SQL replica.
func (s *Store) CommittedPosition(id, eventID string) (uint64, error) {
	position, _, err := s.CommittedBounds(id, eventID)
	if err == nil && position == 0 {
		return 0, store.ErrNotFound
	}
	return position, err
}

// ReadCommitted reads one event from the confirmed WAL prefix, not a SQL page.
func (s *Store) ReadCommitted(id string, position uint64) (events.SessionEvent, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	session, err := s.lockCommitted(id)
	if err != nil {
		return events.SessionEvent{}, err
	}
	if session == nil {
		return events.SessionEvent{}, store.ErrNotFound
	}
	defer session.mu.Unlock()
	if position == 0 || position > session.durable.index {
		return events.SessionEvent{}, store.ErrNotFound
	}
	event, _, err := session.log.read(position)
	return event, err
}

func (s *Store) lockCommitted(id string) (*historySession, error) {
	if err := s.usable(true); err != nil {
		return nil, err
	}
	if err := resource.ValidateSessionID(id); err != nil {
		return nil, err
	}
	session := s.session(id)
	if session == nil {
		return nil, nil
	}
	session.mu.Lock()
	if session.frozen {
		session.mu.Unlock()
		return nil, fmt.Errorf("WAL append outcome unknown: %w", store.ErrReplicaNotReady)
	}
	if session.durable.index == 0 {
		session.mu.Unlock()
		return nil, nil
	}
	if err := s.ensureWAL(session); err != nil {
		session.mu.Unlock()
		return nil, err
	}
	session.lastUse = time.Now()
	return session, nil
}
