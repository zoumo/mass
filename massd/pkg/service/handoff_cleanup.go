package service

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	handoffSourceBudget    = 3 * time.Second
	handoffSealBudget      = 250 * time.Millisecond
	handoffInterruptBudget = time.Second
)

type handoffSource struct {
	run   *runBinding
	lane  *lane
	route uint64
}

func (s *Service) stopHandoffSource(ctx context.Context, source handoffSource) string {
	if source.lane == nil {
		return "notNeeded"
	}
	done := make(chan string, 1)
	go func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		done <- s.releaseHandoffSource(cleanup, source)
	}()
	timer := time.NewTimer(handoffSourceBudget)
	defer timer.Stop()
	select {
	case result := <-done:
		return result
	case <-timer.C:
		return "unconfirmed"
	}
}

func (s *Service) releaseHandoffSource(ctx context.Context, source handoffSource) string {
	return s.settleHandoffSource(ctx, source, false)
}

func (s *Service) settleHandoffSource(ctx context.Context, source handoffSource, stopping bool) string {
	run, old := source.run, source.lane
	id := old.session.Status.SessionID
	s.mu.Lock()
	detached := run.retired[old.binding] == old
	if s.runs[run.runtimeName] != run || !detached && run.lanes[id] != old || !old.parked || old.route != source.route {
		s.mu.Unlock()
		return "notNeeded"
	}
	if ctx.Err() != nil || old.closing || old.handoffCleaning ||
		!stopping && (s.closing || run.stopping || !run.admission.TryRLock()) {
		s.mu.Unlock()
		return "unconfirmed"
	}
	if !stopping {
		defer run.admission.RUnlock()
	}
	old.handoffCleaning = true
	defer func() {
		s.mu.Lock()
		old.handoffCleaning = false
		s.mu.Unlock()
	}()
	old.releasing = true
	old.settlingDelivery = true
	exited := old.processExited
	if retained := old.binding.blocked; retained != nil && retained.owner == old {
		retained.tryHandoffLocked(old)
	}
	s.mu.Unlock()

	stopped := exited
	if !exited {
		seal, cancelSeal := context.WithTimeout(ctx, handoffSealBudget)
		sealed := s.sealLane(seal, old) == nil
		cancelSeal()
		interrupt, cancel := context.WithTimeout(ctx, handoffInterruptBudget)
		receipt, err := old.binding.Cancel(interrupt)
		cancel()
		stopped = sealed && err == nil && (receipt.Result == "noActiveWork" || receipt.Result == "controlAcknowledged")
	}

	err := old.binding.release(ctx, false)
	if err != nil && !errors.Is(err, runtime.ErrResourcesReleased) {
		return "unconfirmed"
	}
	if s.sealLane(ctx, old) != nil {
		return "unconfirmed"
	}
	if s.drainLane(ctx, old) != nil {
		return "unconfirmed"
	}
	if detached {
		saved, err := s.updateSession(resource.SessionRef{SessionID: id}, func(current *resource.Session) bool {
			target := current.Recovery.Retired[source.route]
			if target.NativeID != old.session.Status.NativeID || target.RuntimeUID != old.session.Recovery.RuntimeUID ||
				target.RuntimeRef != run.runtimeName || target.ReleaseConfirmed {
				return false
			}
			target.ReleaseConfirmed = true
			current.Recovery.Retired = maps.Clone(current.Recovery.Retired)
			current.Recovery.Retired[source.route] = target
			return true
		})
		if err != nil || !saved.Recovery.Retired[source.route].ReleaseConfirmed {
			return "unconfirmed"
		}
	}
	s.mu.Lock()
	s.retireLane(run, old)
	s.mu.Unlock()
	if !detached && (!stopped || err != nil) {
		return "unconfirmed"
	}
	return "released"
}
