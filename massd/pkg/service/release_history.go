package service

import (
	"context"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type laneClose struct {
	done       chan struct{}
	value      resource.Session
	err        error
	drainRetry *closeBinding
}

type closeBinding struct {
	run    *runBinding
	lane   *lane
	source events.Source
}

func (b *closeBinding) currentLocked(run *runBinding, r resource.Session) bool {
	return b.run == run && b.lane.session.Metadata.UID == r.Metadata.UID &&
		run.lanes[r.Status.SessionID] == b.lane && b.lane.source == b.source && b.lane.nativeClosed
}

// A Driver can be waiting for Flush while the delivery lane is waiting for a
// history retry. A second public lifecycle call can retry accepted history on
// the in-flight owner, without taking over its native release or its locks.
// Use the lifecycle owner context so a caller leaving cannot lose a drain handoff.
func (s *Service) joinClosingHistory(ctx context.Context, r resource.Session) (*laneClose, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[r.Spec.RuntimeRef]
	if run == nil {
		return nil, nil
	}
	l := run.lanes[r.Status.SessionID]
	if l == nil || l.session.Metadata.UID != r.Metadata.UID || l.closeAttempt == nil {
		return nil, nil
	}
	attempt := l.closeAttempt
	err := s.retryReleaseHistoryLocked(ctx, run, attempt.done, func() *historyCommitRetry { return l.historyRetry })
	return attempt, err
}

func (s *Service) retryStoppingHistory(ctx context.Context, run *runBinding, attempt *runtimeStop) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retryReleaseHistoryLocked(ctx, run, attempt.done, func() *historyCommitRetry {
		if run.stop != attempt || !attempt.draining {
			return nil
		}
		for _, l := range run.lanes {
			if l.historyRetry != nil {
				return l.historyRetry
			}
		}
		for _, l := range run.retired {
			if l.historyRetry != nil {
				return l.historyRetry
			}
		}
		return nil
	})
}

// The caller holds Service.mu. Watch only this release, including history
// faults discovered after the retry caller arrived. A failed retry returns to
// that caller so a subsequent request can retry after storage recovers.
func (s *Service) retryReleaseHistoryLocked(ctx context.Context, run *runBinding, done <-chan struct{}, pending func() *historyCommitRetry) error {
	for {
		select {
		case <-done:
			return nil
		default:
		}
		retry := pending()
		if run.historyChanged == nil {
			run.historyChanged = make(chan struct{})
		}
		changed := run.historyChanged
		s.mu.Unlock()
		err := awaitReleaseHistory(ctx, done, changed, retry)
		s.mu.Lock()
		if err != nil {
			return err
		}
	}
}

func awaitReleaseHistory(ctx context.Context, done, changed <-chan struct{}, retry *historyCommitRetry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if retry != nil {
		return retry.reconcile(ctx)
	}
	select {
	case <-done:
		return nil
	case <-changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (run *runBinding) signalHistoryChangedLocked() {
	if run.historyChanged != nil {
		close(run.historyChanged)
		run.historyChanged = nil
	}
}
