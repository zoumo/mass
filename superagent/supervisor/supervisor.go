package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	startupProbeInterval = 100 * time.Millisecond
	healthInterval       = time.Second
	stableInterval       = 30 * time.Second
)

type Config struct {
	StateDir              string
	Token                 string
	OpenToken             func() (string, error)
	StartupTimeout        time.Duration
	ExplicitCoreBootstrap bool
	BootstrapCore         func(origin string, pending bool, allowFirstSave func() error) error
	PrepareCore           func(ctx context.Context, publicOrigin, generation string) (childproc.Spec, error)
	CoreConfigToken       string
	OfflineCoreConfig     func(origin string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error)
	Triggers              map[string]TriggerSpec
	PrepareTrigger        func(ctx context.Context, spec TriggerSpec, id, origin, generation, token string) (childproc.Spec, error)
	OfflineTriggerConfig  func(spec TriggerSpec, id, origin string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error)
	Watchdog              bool
	WatchdogEvidenceToken string
	PrepareWatchdog       func(ctx context.Context, mass corehttp.WatchdogMASS, origin, generation, token string) (childproc.Spec, error)
	OfflineWatchdogConfig func(update *corehttp.ConfigUpdate) (corehttp.ConfigView, error)
	LogRelay              interface {
		Done() <-chan struct{}
		Close() string
	}
}

var (
	errConfigurationUnavailable = errors.New("component configuration unavailable")
	errMassdUnavailable         = errors.New("massd unavailable")
	errStartupTimeout           = errors.New("startup deadline exceeded")
)

type Status struct {
	DeploymentID      string                   `json:"deploymentId"`
	DesiredRunning    bool                     `json:"desiredRunning"`
	Revision          uint64                   `json:"revision"`
	OperationRevision uint64                   `json:"operationRevision,omitempty"`
	Core              CoreStatus               `json:"core"`
	ExecutionState    string                   `json:"executionState,omitempty"`
	Triggers          map[string]TriggerStatus `json:"triggers,omitempty"`
	Watchdog          *WatchdogStatus          `json:"watchdog,omitempty"`
	Degraded          bool                     `json:"degraded,omitempty"`
}

type CoreStatus struct {
	State      string     `json:"state"`
	Generation string     `json:"generation,omitempty"`
	PID        int        `json:"pid,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	RetryAt    *time.Time `json:"retryAt,omitempty"`
}

type service struct {
	config       Config
	origin       string
	mu           sync.Mutex
	intent       intent
	core         CoreStatus
	route        *coreRoute
	cancelCycle  context.CancelFunc
	coreRevision uint64
	wake         chan struct{}
	triggers     map[string]*componentSlot
	watchdog     *componentSlot
	draining     bool
	closing      bool
	fatal        error
	shutdownErr  error
}

func Run(ctx context.Context, listener net.Listener, config Config, output io.Writer) (result error) {
	defer listener.Close()
	intent, lock, err := openState(config.StateDir, true, config.Triggers, config.Watchdog, config.ExplicitCoreBootstrap)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lock.Close()) }()
	origin := "http://" + listener.Addr().String()
	if intent.CoreBootstrapPending || config.ExplicitCoreBootstrap {
		if config.BootstrapCore == nil {
			return errors.New("Supervisor requires Core bootstrap to complete")
		}
		recovered := false
		allowFirstSave := func() error {
			if intent.Unsettled == "" {
				return nil
			}
			if intent.CleanupBlocked || !recoverLaunch(config.StateDir, intent.DeploymentID, slotKey{Role: "core"}, intent.Unsettled) {
				return fmt.Errorf("cannot save first Core configuration; omit --core-config to manage the deployment: %w", childproc.ErrCleanupUnknown)
			}
			recovered = true
			return nil
		}
		if err := config.BootstrapCore(origin, intent.CoreBootstrapPending, allowFirstSave); err != nil {
			return err
		}
		if recovered || intent.CoreBootstrapPending {
			intent.Unsettled = ""
			if intent.CoreBootstrapPending {
				intent.CoreBootstrapPending = false
				intent.Running = true
			}
			if err := saveState(config.StateDir, intent); err != nil {
				return err
			}
		}
	}
	if config.OpenToken != nil {
		config.Token, err = config.OpenToken()
		if err != nil {
			return err
		}
	}
	if config.Token == "" {
		return errors.New("Supervisor requires a management credential")
	}
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	service := &service{
		config: config, origin: origin, intent: intent,
		core: CoreStatus{State: "stopped"}, wake: make(chan struct{}, 1),
		triggers: make(map[string]*componentSlot, len(intent.Triggers)),
	}
	for id, desired := range intent.Triggers {
		service.triggers[id] = newComponentSlot("trigger", id, desired.componentIntent)
	}
	if intent.Watchdog != nil {
		service.watchdog = newComponentSlot("watchdog", "", *intent.Watchdog)
	}
	if intent.Unsettled != "" {
		service.core = CoreStatus{State: "blocked", Generation: intent.Unsettled, Reason: "cleanup_unknown"}
	}
	server := &http.Server{Handler: service, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	httpDone := make(chan error, 1)
	go func() { httpDone <- server.Serve(listener) }()
	defer server.Close()
	if err := json.NewEncoder(output).Encode(map[string]string{"endpoint": service.origin, "status": "listening"}); err != nil {
		return err
	}
	coreDone := make(chan struct{})
	for _, slot := range service.triggers {
		go service.reconcileComponent(life, slot)
	}
	if service.watchdog != nil {
		go service.reconcileComponent(life, service.watchdog)
	}
	go func() {
		defer close(coreDone)
		service.reconcile(life)
	}()
	var relayDone <-chan struct{}
	if config.LogRelay != nil {
		relayDone = config.LogRelay.Done()
	}
running:
	for {
		select {
		case <-ctx.Done():
			break running
		case err := <-httpDone:
			if !errors.Is(err, http.ErrServerClosed) {
				result = err
			}
			break running
		case <-relayDone:
			service.recordRelayLogExit(config.LogRelay.Close())
			relayDone = nil
		}
	}
	service.mu.Lock()
	service.closing = true
	service.stopDependents()
	service.mu.Unlock()
	_ = server.Close()
	for _, slot := range service.triggers {
		<-slot.done
	}
	if service.watchdog != nil {
		<-service.watchdog.done
	}
	cancel()
	<-coreDone
	if relayDone != nil {
		service.recordRelayLogExit(config.LogRelay.Close())
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.intent.Unsettled != "" {
		result = errors.Join(result, childproc.ErrCleanupUnknown)
	}
	for id, desired := range service.intent.Triggers {
		if desired.Unsettled != "" {
			result = errors.Join(result, fmt.Errorf("Trigger %s: %w", id, childproc.ErrCleanupUnknown))
		}
	}
	if service.intent.Watchdog != nil && service.intent.Watchdog.Unsettled != "" {
		result = errors.Join(result, fmt.Errorf("Watchdog: %w", childproc.ErrCleanupUnknown))
	}
	return errors.Join(result, service.fatal, service.shutdownErr)
}

func (s *service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *service) snapshot() Status {
	core := s.core
	if core.State == "ready" && (s.route == nil || !s.route.active()) {
		core.State = "stopping"
	}
	result := Status{
		DeploymentID: s.intent.DeploymentID, DesiredRunning: s.intent.Running, Revision: s.intent.Revision, Core: core,
		Degraded: (s.intent.Running && core.State != "ready") || core.Reason == "cleanup_unknown",
	}
	if len(s.triggers) != 0 {
		result.Triggers = make(map[string]TriggerStatus, len(s.triggers))
	}
	for id, slot := range s.triggers {
		status := s.triggerSnapshot(id, slot)
		result.Triggers[id] = status
		result.Degraded = result.Degraded || (s.intent.Running && status.Enabled && status.State != "ready") || status.Reason == "cleanup_unknown"
	}
	if s.watchdog != nil {
		status := s.watchdogSnapshot()
		result.Watchdog = &status
		result.Degraded = result.Degraded || (s.intent.Running && status.Enabled && status.State != "ready") || status.Reason == "cleanup_unknown"
	}
	return result
}

func (s *service) persist(next intent) bool {
	if err := saveState(s.config.StateDir, next); err != nil {
		s.failPersistence(fmt.Errorf("persist deployment intent: %w", err))
		return false
	}
	s.intent = next
	return true
}

func (s *service) failPersistence(err error) {
	s.fatal = err
	s.core = CoreStatus{State: "blocked", Generation: s.intent.Unsettled, Reason: "state_unavailable"}
	s.stopDependents()
}

func (s *service) prepareLaunch(slot slotKey, generation string) bool {
	if s.fatal != nil {
		return false
	}
	if err := prepareLaunch(s.config.StateDir, s.intent.DeploymentID, slot, generation); err != nil {
		s.failPersistence(fmt.Errorf("persist pending launch: %w", err))
		return false
	}
	return true
}

func (s *service) change(action, requestID string) (Status, *model.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changeLocked(action, requestID)
}

func (s *service) changeLocked(action, requestID string) (Status, *model.Error) {
	if s.closing || s.fatal != nil {
		return Status{}, model.Problem("unavailable", "deployment state is unavailable")
	}
	next := s.intent
	if action == "restart" {
		if revision, ok := next.Restarts[requestID]; ok {
			response := s.snapshot()
			response.OperationRevision = revision
			return response, nil
		}
		if !next.Running {
			return Status{}, model.Problem("conflict", "start the deployment before restarting Core")
		}
	} else {
		next.Running = action == "start"
	}
	if next.Running && s.core.Reason == "cleanup_unknown" {
		return Status{}, model.Problem("conflict", "Core cleanup is unconfirmed; replacement is blocked")
	}
	if action != "restart" && next.Running == s.intent.Running {
		return s.snapshot(), nil
	}
	next.Revision++
	if action == "restart" {
		next.Restarts = maps.Clone(next.Restarts)
		next.Restarts[requestID] = next.Revision
	}
	if !s.persist(next) {
		return Status{}, model.Problem("unavailable", "cannot persist deployment intent")
	}
	switch action {
	case "stop":
		s.stopDependents()
	case "restart":
		if !s.draining {
			s.invalidateCore()
		}
	}
	s.signal()
	s.signalDependents()
	response := s.snapshot()
	response.OperationRevision = next.Revision
	return response, nil
}

func (s *service) invalidateCore() {
	s.coreRevision++
	if s.cancelCycle != nil {
		s.cancelCycle()
	}
	if s.route != nil {
		s.route = nil
		if s.fatal == nil {
			s.core.State = "stopping"
		}
	}
	s.signal()
}

func (s *service) reconcile(ctx context.Context) {
	var failures int
	var lastRevision uint64
	for ctx.Err() == nil {
		s.mu.Lock()
		revision := s.coreRevision
		if s.fatal == nil && s.intent.Unsettled != "" && !s.intent.CleanupBlocked {
			if recoverLaunch(s.config.StateDir, s.intent.DeploymentID, slotKey{Role: "core"}, s.intent.Unsettled) {
				next := s.intent
				next.Unsettled = ""
				s.persist(next)
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			timer := time.NewTimer(startupProbeInterval)
			select {
			case <-ctx.Done():
			case <-s.wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		if !s.intent.Running || s.intent.Unsettled != "" || s.fatal != nil || s.draining || s.closing {
			if s.intent.Unsettled == "" && s.fatal == nil {
				s.core = CoreStatus{State: "stopped"}
			}
			s.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-s.wake:
			}
			continue
		}
		if revision != lastRevision {
			failures, lastRevision = 0, revision
		}
		cycle, cancel := context.WithCancel(ctx)
		s.cancelCycle = cancel
		s.mu.Unlock()
		s.runCycle(ctx, cycle, &failures)
		cancel()
		s.mu.Lock()
		s.cancelCycle = nil
		s.mu.Unlock()
	}
}

func (s *service) runCycle(life, cycle context.Context, failures *int) {
	generation := rand.Text()
	s.mu.Lock()
	if cycle.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.core = CoreStatus{State: "starting", Generation: generation}
	s.mu.Unlock()

	startup, cancelStartup := context.WithTimeout(cycle, s.config.StartupTimeout)
	defer cancelStartup()
	spec, err := s.config.PrepareCore(startup, s.origin, generation)
	if err != nil {
		deadline, _ := startup.Deadline()
		if errors.Is(err, context.DeadlineExceeded) || !time.Now().Before(deadline) {
			s.backoff(cycle, failures, "startup_timeout")
			return
		}
		var problem *model.Error
		if errors.As(err, &problem) && problem.Code == "invalid_argument" {
			s.mu.Lock()
			if cycle.Err() == nil {
				s.core = CoreStatus{State: "blocked", Reason: "invalid_core_configuration"}
			}
			s.mu.Unlock()
			<-cycle.Done()
			return
		}
		s.backoff(cycle, failures, "massd_unavailable")
		return
	}
	s.mu.Lock()
	if startup.Err() != nil {
		s.mu.Unlock()
		s.backoff(cycle, failures, "startup_timeout")
		return
	}
	next := s.intent
	next.Unsettled = generation
	saved := s.prepareLaunch(slotKey{Role: "core"}, generation) && s.persist(next)
	s.mu.Unlock()
	if !saved {
		return
	}
	spec.StartupFrame = true
	handle, err := childproc.Start(startup, spec)
	if err != nil {
		s.finishCoreGeneration(generation, childproc.Result{}, true)
		s.backoff(cycle, failures, "core_launch_failed")
		return
	}
	s.mu.Lock()
	s.core.PID = handle.Identity().PID
	s.mu.Unlock()
	route, reason := awaitComponent(startup, cycle, handle, generation, "core", "")
	cancelStartup()
	if route != nil {
		s.mu.Lock()
		if cycle.Err() == nil && !s.closing && !s.draining && route.active() {
			s.route = route
			s.core.State = "ready"
			s.signalDependents()
		}
		s.mu.Unlock()
		readyAt := time.Now()
		reason = route.observe(cycle, generation, "core")
		if time.Since(readyAt) >= stableInterval {
			*failures = 0
		}
		route.close()
	}
	s.mu.Lock()
	s.route = nil
	if s.fatal == nil {
		s.core.State = "stopping"
	}
	s.mu.Unlock()
	result, _ := handle.Stop(context.WithoutCancel(cycle))
	replaceable := result.CanReplace()
	s.finishCoreGeneration(generation, result, replaceable)
	if !replaceable {
		s.mu.Lock()
		s.core = CoreStatus{State: "blocked", Generation: generation, PID: result.PID, Reason: "cleanup_unknown"}
		s.mu.Unlock()
		return
	}
	if result.ExpectedStop && (result.Escalated || result.WaitErr != nil && result.ExitCode != 0) {
		s.mu.Lock()
		if s.closing || life.Err() != nil {
			s.shutdownErr = errors.Join(s.shutdownErr, errors.New("Core did not shut down cleanly"))
		}
		s.mu.Unlock()
	}
	if reason == "slot_conflict" || reason == "configuration_unavailable" {
		s.mu.Lock()
		if s.fatal == nil && cycle.Err() == nil {
			s.core = CoreStatus{State: "blocked", Reason: reason}
		}
		s.mu.Unlock()
		<-cycle.Done()
		return
	}
	s.backoff(cycle, failures, reason)
}

func (s *service) finishCoreGeneration(generation string, result childproc.Result, replaceable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fatal == nil && s.intent.Unsettled == generation {
		next := s.intent.withLogResult(slotKey{Role: "core"}, generation, result)
		if replaceable {
			next.Unsettled = ""
		} else {
			next.CleanupBlocked = true
		}
		s.persist(next)
	}
}

func (s *service) backoff(ctx context.Context, failures *int, reason string) {
	s.mu.Lock()
	if ctx.Err() != nil || s.fatal != nil {
		s.mu.Unlock()
		return
	}
	delay := retryDelay(*failures, mathrand.N[time.Duration])
	*failures = min(*failures+1, 6)
	retryAt := time.Now().Add(delay)
	s.core = CoreStatus{State: "backoff", Reason: reason, RetryAt: &retryAt}
	s.mu.Unlock()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func retryDelay(failures int, jitter func(time.Duration) time.Duration) time.Duration {
	window := 250 * time.Millisecond << min(failures, 6)
	return window + jitter(window)
}

func startupEndpoint(line, generation string) (*url.URL, error) {
	var frame struct {
		Endpoint   string `json:"endpoint"`
		Status     string `json:"status"`
		Generation string `json:"generation"`
	}
	if err := json.Unmarshal([]byte(line), &frame); err != nil || frame.Generation != generation {
		return nil, errors.New("invalid Core startup record")
	}
	if frame.Status == "slot_conflict" {
		return nil, childproc.ErrLockHeld
	}
	if frame.Status == "configuration_unavailable" {
		return nil, errConfigurationUnavailable
	}
	if frame.Status == "massd_unavailable" {
		return nil, errMassdUnavailable
	}
	if frame.Status == "startup_timeout" {
		return nil, errStartupTimeout
	}
	if frame.Status != "ready" {
		return nil, errors.New("invalid Core startup status")
	}
	origin, err := url.Parse(frame.Endpoint)
	if err != nil || origin.Scheme != "http" || origin.Hostname() != "127.0.0.1" ||
		origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return nil, errors.New("invalid internal Core endpoint")
	}
	if port, err := strconv.ParseUint(origin.Port(), 10, 16); err != nil || port == 0 {
		return nil, errors.New("invalid internal Core port")
	}
	return origin, nil
}
