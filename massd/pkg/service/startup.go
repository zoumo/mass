package service

import (
	"context"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const restartStateUnconfirmed = "state_unconfirmed_after_restart"

// Prepare corrects persisted run state before the application opens business
// admission. It performs no Runtime or Session control operations.
func (s *Service) Prepare(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.startup.Lock()
	defer s.startup.Unlock()

	runtimes, err := s.meta.ListRuntimes(resource.RuntimeQuery{})
	if err != nil {
		return err
	}
	for _, r := range runtimes {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch r.Status.State {
		case "stopped", "unknown":
			continue
		default:
			if _, err := s.runtimeStatus(r.Metadata.Name, func(status *resource.RuntimeStatus) {
				status.State = "unknown"
			}); err != nil {
				return err
			}
		}
	}

	query := resource.SessionQuery{Archive: resource.SessionArchiveAll, Limit: queueCapacity}
	for {
		page, err := s.meta.ListSessions(query)
		if err != nil {
			return err
		}
		for _, r := range page.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			if r.Recovery.ImportPending {
				if err := s.discardImport(resource.SessionRef{SessionID: r.Status.SessionID}); err != nil {
					return err
				}
				continue
			}
			if err := s.recoverDialogue(r); err != nil {
				return err
			}
			unresolved := unresolvedHistoryLoad(r)
			if r.Status.State == "offline" && !unresolved || r.Status.State == events.Unknown {
				continue
			}
			if _, err := s.sessionStatus(resource.SessionRef{SessionID: r.Status.SessionID}, func(session *resource.Session) {
				switch session.Status.State {
				case events.Running, events.RequiresAction:
					session.Status.LastWorkState = session.Status.State
				case events.Idle:
					session.Status.LastWorkState = ""
				}
				session.Status.State = events.Unknown
				session.Status.Reason = restartStateUnconfirmed
			}); err != nil {
				return err
			}
		}
		if page.Next == "" {
			return nil
		}
		query.After = page.Next
	}
}
