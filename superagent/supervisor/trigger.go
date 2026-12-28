package supervisor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	mathrand "math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type TriggerStatus struct {
	CoreStatus
	Kind        string          `json:"kind"`
	Enabled     bool            `json:"enabled"`
	Observation json.RawMessage `json:"observation,omitempty"`
}

type componentSlot struct {
	role      string
	id        string
	operation sync.Mutex
	status    CoreStatus
	route     *coreRoute
	cancel    context.CancelFunc
	wake      chan struct{}
	done      chan struct{}
}

func newComponentSlot(role, id string, desired componentIntent) *componentSlot {
	slot := &componentSlot{role: role, id: id, status: CoreStatus{State: "stopped"}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if desired.Unsettled != "" {
		slot.status = CoreStatus{State: "blocked", Generation: desired.Unsettled, Reason: "cleanup_unknown"}
	}
	return slot
}

func (slot *componentSlot) signal() {
	select {
	case slot.wake <- struct{}{}:
	default:
	}
}

func (slot *componentSlot) invalidate() {
	if slot.cancel != nil {
		slot.cancel()
	}
	if slot.route != nil {
		slot.route = nil
		slot.status.State = "stopping"
	}
	slot.signal()
}

func (s *service) signalDependents() {
	for _, slot := range s.triggers {
		slot.signal()
	}
	if s.watchdog != nil {
		s.watchdog.signal()
	}
}

func (s *service) stopDependents() {
	s.draining = true
	for _, slot := range s.triggers {
		slot.invalidate()
	}
	if s.watchdog != nil {
		s.watchdog.invalidate()
	}
	s.finishDrain()
}

func (s *service) finishDrain() {
	if !s.draining {
		return
	}
	if s.watchdog != nil && s.watchdog.cancel != nil {
		return
	}
	for _, slot := range s.triggers {
		if slot.cancel != nil {
			return
		}
	}
	s.invalidateCore()
	s.draining = false
	s.signalDependents()
}

func (s *service) triggerSnapshot(id string, slot *componentSlot) TriggerStatus {
	desired := s.intent.Triggers[id]
	return TriggerStatus{CoreStatus: slot.snapshot(), Kind: desired.Kind, Enabled: desired.Enabled}
}

func (s *service) githubEgress(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if request.Method != http.MethodPost || !strings.EqualFold("http://"+request.Host, s.origin) ||
		request.Header.Get("Origin") != "" || request.Header.Get("Sec-Fetch-Site") != "" || s.bearer(request, s.config.Token) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.mu.Lock()
	route, generation := s.route, s.core.Generation
	s.mu.Unlock()
	if route == nil || !route.active() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	connection := http.NewResponseController(w)
	_ = connection.SetReadDeadline(time.Now().Add(corehttp.GitHubEgressTimeout))
	input, err := corehttp.DecodeGitHubEgressRequest(w, request)
	_ = connection.SetReadDeadline(time.Time{})
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if sameCredential(input.Token, s.config.Token) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	body, err := json.Marshal(input)
	if err != nil || len(body) > corehttp.GitHubEgressRequestBytes {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), corehttp.GitHubEgressTimeout+time.Second)
	defer cancel()
	defer route.cancelOnRetirement(cancel)()
	if !route.active() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	send, err := http.NewRequestWithContext(ctx, http.MethodPost, route.target+corehttp.GitHubEgressPath, bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	send.Host = request.Host
	send.GetBody = nil
	send.Header.Set("Authorization", request.Header.Get("Authorization"))
	send.Header.Set(corehttp.GenerationHeader, generation)
	send.Header.Set(corehttp.GitHubEgressPeer, s.config.CoreConfigToken)
	response, err := route.transport.RoundTrip(send)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		if response.ContentLength < 0 || response.ContentLength > corehttp.GitHubEgressReplyBytes {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for _, header := range append(corehttp.GitHubEgressResponseHeaders(), corehttp.GitHubEgressStatus) {
			for _, value := range response.Header.Values(header) {
				w.Header().Add(header, value)
			}
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_ = connection.SetWriteDeadline(time.Now().Add(corehttp.GitHubEgressTimeout))
		defer func() { _ = connection.SetWriteDeadline(time.Time{}) }()
		w.Header().Set("Content-Length", response.Header.Get("Content-Length"))
		if _, err := io.CopyN(w, response.Body, response.ContentLength); err != nil {
			panic(http.ErrAbortHandler)
		}
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadRequest, http.StatusConflict:
		w.WriteHeader(response.StatusCode)
	default:
		w.WriteHeader(http.StatusBadGateway)
	}
}

func (slot *componentSlot) snapshot() CoreStatus {
	status := slot.status
	if status.State == "ready" && (slot.route == nil || !slot.route.active()) {
		status.State = "stopping"
	}
	return status
}

func (s *service) componentIntent(slot *componentSlot) componentIntent {
	if slot.role == "watchdog" {
		return *s.intent.Watchdog
	}
	return s.intent.Triggers[slot.id].componentIntent
}

func (s *service) persistComponent(slot *componentSlot, record componentIntent, revision uint64) bool {
	return s.persist(s.intent.withComponent(slot, record, revision))
}

func (next intent) withComponent(slot *componentSlot, record componentIntent, revision uint64) intent {
	if slot.role == "watchdog" {
		next.Watchdog = &record
	} else {
		trigger := next.Triggers[slot.id]
		trigger.componentIntent = record
		next.Triggers = maps.Clone(next.Triggers)
		next.Triggers[slot.id] = trigger
	}
	next.Revision = revision
	return next
}

func (s *service) changeComponent(slot *componentSlot, action, requestID string) (Status, error) {
	if s.closing || s.fatal != nil {
		return Status{}, model.Problem("unavailable", "deployment state is unavailable")
	}
	record := s.componentIntent(slot)
	if action == "restart" {
		if revision, exists := record.Restarts[requestID]; exists {
			status := s.snapshot()
			status.OperationRevision = revision
			return status, nil
		}
		if !record.Enabled || !s.intent.Running {
			return Status{}, model.Problem("conflict", "start the deployment and enable the component before restarting it")
		}
	}
	if action != "stop" && slot.status.Reason == "cleanup_unknown" {
		return Status{}, model.Problem("conflict", "component cleanup is unconfirmed; replacement is blocked")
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
	if !s.persistComponent(slot, record, revision) {
		return Status{}, model.Problem("unavailable", "cannot persist component intent")
	}
	slot.invalidate()
	status := s.snapshot()
	status.OperationRevision = revision
	return status, nil
}

func (s *service) reconcileComponent(life context.Context, slot *componentSlot) {
	defer close(slot.done)
	var failures int
	for {
		s.mu.Lock()
		if s.closing || life.Err() != nil {
			s.mu.Unlock()
			return
		}
		record := s.componentIntent(slot)
		if s.fatal == nil && record.Unsettled != "" && !record.CleanupBlocked {
			if recoverLaunch(s.config.StateDir, s.intent.DeploymentID, slotKey{Role: slot.role, ID: slot.id}, record.Unsettled) {
				record.Unsettled = ""
				s.persistComponent(slot, record, s.intent.Revision)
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
		coreRoute, coreGeneration := s.route, s.core.Generation
		coreReady := coreRoute != nil && coreRoute.active()
		trigger := s.intent.Triggers[slot.id].TriggerSpec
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

		s.runComponent(cycle, slot, &failures, func(ctx context.Context, generation, token string) (childproc.Spec, error) {
			if slot.role == "watchdog" {
				return s.prepareWatchdog(ctx, coreRoute, coreGeneration, generation, token)
			}
			if s.config.PrepareTrigger == nil {
				return childproc.Spec{}, errConfigurationUnavailable
			}
			return s.config.PrepareTrigger(ctx, trigger, slot.id, s.origin, generation, token)
		})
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

func (s *service) runComponent(cycle context.Context, slot *componentSlot, failures *int, prepare func(context.Context, string, string) (childproc.Spec, error)) {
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
	token := rand.Text()
	process, err := prepare(startup, generation, token)
	if err != nil {
		switch {
		case startup.Err() != nil:
			s.componentBackoff(cycle, slot, failures, "startup_timeout")
		case errors.Is(err, errCoreConnectionUnavailable):
			s.componentBackoff(cycle, slot, failures, "core_unavailable")
		default:
			s.blockComponent(cycle, slot, "configuration_unavailable")
		}
		return
	}
	s.mu.Lock()
	saved := false
	if startup.Err() == nil && s.prepareLaunch(slotKey{Role: slot.role, ID: slot.id}, generation) {
		record := s.componentIntent(slot)
		record.Unsettled = generation
		saved = s.persistComponent(slot, record, s.intent.Revision)
	}
	s.mu.Unlock()
	if !saved {
		s.componentBackoff(cycle, slot, failures, "startup_timeout")
		return
	}
	process.StartupFrame = true
	handle, err := childproc.Start(startup, process)
	if err != nil {
		s.finishComponentGeneration(slot, generation, childproc.Result{}, true)
		s.componentBackoff(cycle, slot, failures, slot.role+"_launch_failed")
		return
	}
	s.mu.Lock()
	slot.status.PID = handle.Identity().PID
	s.mu.Unlock()
	route, reason := awaitComponent(startup, cycle, handle, generation, slot.role, token)
	cancelStartup()
	if route != nil {
		s.mu.Lock()
		if cycle.Err() == nil && !s.closing && route.active() {
			slot.route = route
			slot.status.State = "ready"
		}
		s.mu.Unlock()
		readyAt := time.Now()
		reason = route.observe(cycle, generation, slot.role)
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
	replaceable := result.CanReplace()
	s.finishComponentGeneration(slot, generation, result, replaceable)
	if !replaceable {
		s.mu.Lock()
		slot.status = CoreStatus{State: "blocked", Generation: generation, PID: result.PID, Reason: "cleanup_unknown"}
		s.mu.Unlock()
		return
	}
	if result.ExpectedStop && (result.Escalated || result.WaitErr != nil && result.ExitCode != 0) {
		s.mu.Lock()
		if s.closing {
			s.shutdownErr = errors.Join(s.shutdownErr, fmt.Errorf("%s slot %q did not shut down cleanly", slot.role, slot.id))
		}
		s.mu.Unlock()
	}
	if reason == "slot_conflict" || reason == "configuration_unavailable" {
		s.blockComponent(cycle, slot, reason)
		return
	}
	s.componentBackoff(cycle, slot, failures, reason)
}

func (s *service) finishComponentGeneration(slot *componentSlot, generation string, result childproc.Result, replaceable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.componentIntent(slot)
	if s.fatal != nil || record.Unsettled != generation {
		return
	}
	if replaceable {
		record.Unsettled = ""
	} else {
		record.CleanupBlocked = true
	}
	next := s.intent.withComponent(slot, record, s.intent.Revision).
		withLogResult(slotKey{Role: slot.role, ID: slot.id}, generation, result)
	s.persist(next)
}

func (s *service) blockComponent(ctx context.Context, slot *componentSlot, reason string) {
	s.mu.Lock()
	if ctx.Err() == nil && s.fatal == nil {
		slot.status = CoreStatus{State: "blocked", Reason: reason}
	}
	s.mu.Unlock()
	<-ctx.Done()
}

func (s *service) componentBackoff(ctx context.Context, slot *componentSlot, failures *int, reason string) {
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
