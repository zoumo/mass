package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"sync"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type TriggerStatus struct {
	CoreStatus
	Kind        string          `json:"kind"`
	Enabled     bool            `json:"enabled"`
	Observation json.RawMessage `json:"observation,omitempty"`
}

type triggerSlot struct {
	operation sync.Mutex
	status    CoreStatus
	route     *coreRoute
	cancel    context.CancelFunc
	wake      chan struct{}
	done      chan struct{}
}

func (slot *triggerSlot) signal() {
	select {
	case slot.wake <- struct{}{}:
	default:
	}
}

func (slot *triggerSlot) invalidate() {
	if slot.cancel != nil {
		slot.cancel()
	}
	if slot.route != nil {
		slot.route = nil
		slot.status.State = "stopping"
	}
	slot.signal()
}

func (s *service) signalTriggers() {
	for _, slot := range s.triggers {
		slot.signal()
	}
}

func (s *service) stopTriggers() {
	s.draining = true
	for _, slot := range s.triggers {
		slot.invalidate()
	}
	s.finishDrain()
}

func (s *service) finishDrain() {
	if !s.draining {
		return
	}
	for _, slot := range s.triggers {
		if slot.cancel != nil {
			return
		}
	}
	s.invalidateCore()
	s.draining = false
	s.signalTriggers()
}

func (s *service) triggerSnapshot(id string, slot *triggerSlot) TriggerStatus {
	desired := s.intent.Triggers[id]
	status := slot.status
	if status.State == "ready" && (slot.route == nil || !slot.route.active()) {
		status.State = "stopping"
	}
	return TriggerStatus{CoreStatus: status, Kind: desired.Kind, Enabled: desired.Enabled}
}

func (s *service) persistTrigger(id string, record triggerIntent, revision uint64) bool {
	next := s.intent
	next.Triggers = maps.Clone(next.Triggers)
	next.Triggers[id] = record
	next.Revision = revision
	return s.persist(next)
}

func (s *service) changeTrigger(id, action, requestID string) (Status, error) {
	if s.closing || s.fatal != nil {
		return Status{}, model.Problem("unavailable", "deployment state is unavailable")
	}
	slot := s.triggers[id]
	record := s.intent.Triggers[id]
	if action == "restart" {
		if revision, exists := record.Restarts[requestID]; exists {
			status := s.snapshot()
			status.OperationRevision = revision
			return status, nil
		}
		if !record.Enabled || !s.intent.Running {
			return Status{}, model.Problem("conflict", "start the deployment and enable the Trigger before restarting it")
		}
	}
	if action != "stop" && slot.status.Reason == "cleanup_unknown" {
		return Status{}, model.Problem("conflict", "Trigger cleanup is unconfirmed; replacement is blocked")
	}
	if action != "restart" && record.Enabled == (action == "start") {
		return s.snapshot(), nil
	}
	revision := s.intent.Revision + 1
	if action == "restart" {
		if record.Restarts == nil {
			record.Restarts = make(map[string]uint64)
		} else {
			record.Restarts = maps.Clone(record.Restarts)
		}
		record.Restarts[requestID] = revision
	} else {
		record.Enabled = action == "start"
	}
	if !s.persistTrigger(id, record, revision) {
		return Status{}, model.Problem("unavailable", "cannot persist Trigger intent")
	}
	slot.invalidate()
	status := s.snapshot()
	status.OperationRevision = revision
	return status, nil
}

func (s *service) reconcileTrigger(life context.Context, id string, slot *triggerSlot) {
	defer close(slot.done)
	var failures int
	for {
		s.mu.Lock()
		if s.closing || life.Err() != nil {
			s.mu.Unlock()
			return
		}
		record := s.intent.Triggers[id]
		if s.fatal == nil && record.Unsettled != "" && !record.CleanupBlocked {
			if settledGeneration(s.config.StateDir, triggerSettlementFile(id), record.Unsettled) {
				record.Unsettled = ""
				s.persistTrigger(id, record, s.intent.Revision)
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			timer := time.NewTimer(startupProbeInterval)
			select {
			case <-life.Done():
			case <-slot.wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		coreReady := s.route != nil && s.route.active()
		wanted := s.intent.Running && record.Enabled && !s.draining
		if s.fatal != nil || record.Unsettled != "" || !wanted || !coreReady {
			if s.fatal != nil {
				slot.status = CoreStatus{State: "blocked", Reason: "state_unavailable"}
			} else if record.Unsettled == "" {
				slot.status = CoreStatus{State: "stopped"}
				if wanted && !coreReady {
					slot.status.Reason = "waiting_for_core"
				}
			}
			s.mu.Unlock()
			select {
			case <-life.Done():
			case <-slot.wake:
			}
			continue
		}
		cycle, cancel := context.WithCancel(life)
		slot.cancel = cancel
		s.mu.Unlock()

		s.runTrigger(cycle, record.TriggerSpec, id, slot, &failures)
		if cycle.Err() != nil {
			failures = 0
		}
		cancel()
		s.mu.Lock()
		slot.cancel = nil
		s.finishDrain()
		s.mu.Unlock()
	}
}

func (s *service) runTrigger(cycle context.Context, spec TriggerSpec, id string, slot *triggerSlot, failures *int) {
	generation := rand.Text()
	s.mu.Lock()
	if cycle.Err() != nil {
		s.mu.Unlock()
		return
	}
	slot.status = CoreStatus{State: "starting", Generation: generation}
	s.mu.Unlock()
	startup, cancelStartup := context.WithTimeout(cycle, s.config.StartupTimeout)
	defer cancelStartup()
	if s.config.PrepareTrigger == nil {
		s.blockTrigger(cycle, slot, "configuration_unavailable")
		return
	}
	token := rand.Text()
	process, err := s.config.PrepareTrigger(startup, spec, id, s.origin, generation, token)
	if err != nil {
		if startup.Err() != nil {
			s.triggerBackoff(cycle, slot, failures, "startup_timeout")
		} else {
			s.blockTrigger(cycle, slot, "configuration_unavailable")
		}
		return
	}
	s.mu.Lock()
	saved := false
	if startup.Err() == nil && s.fatal == nil {
		record := s.intent.Triggers[id]
		record.Unsettled = generation
		saved = s.persistTrigger(id, record, s.intent.Revision)
	}
	s.mu.Unlock()
	if !saved {
		s.triggerBackoff(cycle, slot, failures, "startup_timeout")
		return
	}
	process.StartupFrame = true
	handle, err := childproc.Start(startup, process)
	if err != nil {
		s.finishTriggerGeneration(id, generation, true)
		s.triggerBackoff(cycle, slot, failures, "trigger_launch_failed")
		return
	}
	s.mu.Lock()
	slot.status.PID = handle.Identity().PID
	s.mu.Unlock()
	route, reason := awaitComponent(startup, cycle, handle, generation, "trigger", token)
	cancelStartup()
	if route != nil {
		s.mu.Lock()
		if cycle.Err() == nil && !s.closing && route.active() {
			slot.route = route
			slot.status.State = "ready"
		}
		s.mu.Unlock()
		readyAt := time.Now()
		reason = route.observe(cycle, generation, "trigger")
		route.close()
		if time.Since(readyAt) >= stableInterval {
			*failures = 0
		}
	}
	s.mu.Lock()
	slot.route = nil
	slot.status.State = "stopping"
	s.mu.Unlock()
	result, _ := handle.Stop(context.WithoutCancel(cycle))
	s.finishTriggerGeneration(id, generation, result.CanReplace())
	if !result.CanReplace() {
		s.mu.Lock()
		slot.status = CoreStatus{State: "blocked", Generation: generation, PID: result.PID, Reason: "cleanup_unknown"}
		s.mu.Unlock()
		return
	}
	if result.ExpectedStop && (result.Escalated || result.WaitErr != nil && result.ExitCode != 0) {
		s.mu.Lock()
		if s.closing {
			s.shutdownErr = errors.Join(s.shutdownErr, fmt.Errorf("Trigger %s did not shut down cleanly", id))
		}
		s.mu.Unlock()
	}
	if reason == "slot_conflict" || reason == "configuration_unavailable" {
		s.blockTrigger(cycle, slot, reason)
		return
	}
	s.triggerBackoff(cycle, slot, failures, reason)
}

func (s *service) finishTriggerGeneration(id, generation string, replaceable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.intent.Triggers[id]
	if s.fatal != nil || record.Unsettled != generation {
		return
	}
	if replaceable {
		record.Unsettled = ""
	} else {
		record.CleanupBlocked = true
	}
	s.persistTrigger(id, record, s.intent.Revision)
}

func (s *service) blockTrigger(ctx context.Context, slot *triggerSlot, reason string) {
	s.mu.Lock()
	if ctx.Err() == nil && s.fatal == nil {
		slot.status = CoreStatus{State: "blocked", Reason: reason}
	}
	s.mu.Unlock()
	<-ctx.Done()
}

func (s *service) triggerBackoff(ctx context.Context, slot *triggerSlot, failures *int, reason string) {
	s.mu.Lock()
	if ctx.Err() != nil || s.fatal != nil {
		s.mu.Unlock()
		return
	}
	delay := retryDelay(*failures, mathrand.N[time.Duration])
	*failures = min(*failures+1, 6)
	retryAt := time.Now().Add(delay)
	slot.status = CoreStatus{State: "backoff", Reason: reason, RetryAt: &retryAt}
	s.mu.Unlock()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
