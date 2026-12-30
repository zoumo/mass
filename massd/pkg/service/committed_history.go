package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

// The file store supports publishing ordinary runtime output after the whole
// batch is written. Implementations that already commit synchronously keep the
// ordinary EventStore path.
type liveHistoryStore interface {
	AppendLive(id string, records []events.SessionEvent) (map[string]struct{}, error)
	FlushHistory(id string) error
}

func (s *Service) flushHistory(id string) error {
	if live, ok := s.history.(liveHistoryStore); ok {
		return live.FlushHistory(id)
	}
	return nil
}

// Validate the fixed WAL prefix before starting a native resume. The SQLite
// projection can lag and cannot prove that this prefix is complete.
func (s *Service) validateCommittedHistory(ctx context.Context, r resource.Session) error {
	if err := s.validateInputJournalHead(r); err != nil {
		return err
	}
	id := r.Status.SessionID
	if err := s.flushHistory(id); err != nil {
		return err
	}
	_, end, err := s.history.CommittedBounds(id, "")
	if err != nil {
		return err
	}
	for i := range end {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, err := s.history.ReadCommitted(id, i+1)
		if err != nil {
			return fmt.Errorf("read committed WAL at %d: %w", i+1, err)
		}
		if err := e.Validate(); err != nil {
			return err
		}
		if e.SessionID != id || e.Namespace != r.Metadata.Namespace || e.SessionName != r.Metadata.Name || !e.Persistent() {
			return errors.New("invalid committed history identity")
		}
	}
	return nil
}
