// Package claude orchestrates the Claude SDK provider behind MASS's Driver
// lifecycle. Live event normalization is owned by agent/claude.
package claude

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/processenv"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/runtime/internal/recovery"
)

type options = runtime.ProcessConfig

var _ runtime.PendingInteractionDriver = (*Driver)(nil)

func parse(c runtime.Config) (options, error) {
	o, err := runtime.ParseProcessConfig(c)
	if err != nil {
		return o, err
	}
	if o.Listen != "" {
		return o, errors.New("claude does not support listen")
	}
	return o, nil
}

type Factory struct {
	RecoveryDir    string
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

func (Factory) Validate(c runtime.Config) error { _, err := parse(c); return err }

func (f Factory) New(name string, c runtime.Config) (runtime.Driver, error) {
	o, err := parse(c)
	if err != nil {
		return nil, err
	}
	o.Executable, err = o.ResolveExecutable("claude")
	if err != nil {
		return nil, err
	}
	environment, err := o.ResolveEnvironment()
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	provider := agentclaude.New(agentclaude.Config{
		Launch:                 &agentclaude.LaunchOptions{Executable: o.Executable, Args: o.Args, Dir: o.Dir, Env: o.LaunchEnvironment(environment, "claude")},
		DisableContextSampling: o.ContextSampling == runtime.ContextSamplingDisabled,
		TracerProvider:         f.TracerProvider,
		MeterProvider:          f.MeterProvider,
	})
	return &Driver{
		provider:    provider,
		vault:       recovery.Vault{Dir: f.RecoveryDir, Kind: "claude", Owner: name, Executable: o.Executable},
		environment: environment,
		pipe:        events.NewEventPipe(128),
		sessions:    map[string]*session{},
		life:        life,
		cancel:      cancel,
	}, nil
}

type session struct {
	interactions    agentrelay.Interactions
	command         sync.Mutex
	closeOnce       sync.Once
	closeErr        error
	nativeReleased  bool
	drainedCloseErr error // terminal Close result after event drain, guarded by Driver.mu
	native          agent.Session
	process         agent.LocalProcess
	relay           *agentrelay.Relay
	address         runtime.Address
	source          events.Source

	mu           sync.Mutex
	closing      bool
	err          error
	cancelSet    bool
	cancelResult runtime.CancelReceipt
	cancelErr    error
}

func (s *session) clearCancelLocked() {
	s.cancelSet = false
	s.cancelResult = runtime.CancelReceipt{}
	s.cancelErr = nil
}

type Driver struct {
	opening int
	loading int
	vault   recovery.Vault

	mu          sync.Mutex
	op          sync.Mutex
	environment processenv.Snapshot
	pipe        *events.EventPipe
	taken       bool
	started     bool
	stopping    bool
	stopped     bool
	stopErr     error
	provider    agent.Core
	sessions    map[string]*session
	loads       map[string]*nativeLoad
	life        context.Context
	cancel      context.CancelFunc
}

func (d *Driver) Events() (events.Stream, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.taken {
		return nil, errors.New("Driver events already acquired")
	}
	d.taken = true
	return d.pipe, nil
}

func (d *Driver) Start(ctx context.Context) (agent.Capabilities, error) {
	d.op.Lock()
	defer d.op.Unlock()
	d.mu.Lock()
	if d.stopping {
		d.mu.Unlock()
		return agent.Capabilities{}, errors.New("driver stopping")
	}
	if d.stopped {
		d.mu.Unlock()
		return agent.Capabilities{}, errors.New("driver stopped")
	}
	d.mu.Unlock()
	capabilities, err := d.provider.Start(ctx)
	if err != nil {
		return agent.Capabilities{}, mapClaudeError(err)
	}
	d.mu.Lock()
	d.started = true
	d.mu.Unlock()
	return capabilities, nil
}

func (d *Driver) OpenSession(ctx context.Context, address runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	return d.open(ctx, "", address, spec, nil, false)
}

func (*Driver) ValidateInitialInput(input runtime.Input) error {
	return validateClaudeInput(input)
}

func (d *Driver) OpenSessionWithInput(ctx context.Context, address runtime.Address, spec runtime.SessionSpec, input runtime.Input) (runtime.DriverSession, error) {
	return d.open(ctx, "", address, spec, &input, false)
}

func (d *Driver) ResumeSession(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	return d.open(ctx, id, address, spec, nil, false)
}

func (d *Driver) ResumeSessionWithInput(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, input runtime.Input) (runtime.DriverSession, error) {
	return d.open(ctx, id, address, spec, &input, false)
}

func (d *Driver) ResumeSessionWithPromptOverride(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, input *runtime.Input) (runtime.DriverSession, error) {
	return d.open(ctx, id, address, spec, input, true)
}

func validateClaudeInput(input runtime.Input) error {
	if err := runtime.ValidateTextInput(input); err != nil {
		return err
	}
	if len(input.Content) != 1 {
		return &runtime.OperationError{
			Code:    "unsupported",
			Reason:  "multiple_content_blocks_unsupported",
			Message: "Claude text input supports exactly one content block",
		}
	}
	return nil
}

func (d *Driver) Wait(ctx context.Context) error { return d.provider.Wait(ctx) }
func (d *Driver) WaitSession(ctx context.Context, id string, source events.Source) error {
	d.mu.Lock()
	bound := d.sessions[id]
	d.mu.Unlock()
	if bound == nil || !bound.source.SameRun(source) {
		return runtime.ErrSessionUnavailable
	}
	return bound.native.Wait(ctx)
}

func (d *Driver) open(ctx context.Context, resume string, address runtime.Address, spec runtime.SessionSpec, initial *runtime.Input, overridePrompt bool) (runtime.DriverSession, error) {
	if initial != nil {
		if err := d.ValidateInitialInput(*initial); err != nil {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
		}
	}
	d.mu.Lock()
	if d.stopped || d.stopping || len(d.sessions)+d.opening >= 128 {
		var reason error
		if d.stopped || d.stopping {
			reason = runtime.ErrResumeUnavailable
		} else {
			reason = runtime.ErrResumeCapacity
		}
		d.mu.Unlock()
		if resume != "" {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, reason)
		}
		return runtime.DriverSession{}, noResources("driver unavailable or session capacity exhausted")
	}
	d.opening++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.opening--
		d.mu.Unlock()
	}()

	if err := spec.SDKOpenOptions().Validate(); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, agentrelay.MapError(err))
	}
	if err := d.vault.Check(); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	if !filepath.IsAbs(spec.Cwd) {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, runtime.InvalidArgument("absolute cwd required"))
	}
	if len(spec.AdditionalDirs) > 0 {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, runtime.UnsupportedOption(
			"additional_dirs_unsupported",
			"Claude runtime does not support additional directories",
		))
	}
	if resume != "" {
		material, err := d.vault.Load(resume, address, spec)
		if err != nil {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
		}
		var saved struct {
			ID  string `json:"id"`
			Cwd string `json:"cwd"`
		}
		if err := json.Unmarshal(material.Context, &saved); err != nil {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
		}
		if saved.ID != resume || !runtime.EqualNativePath(saved.Cwd, spec.Cwd) {
			return runtime.DriverSession{}, noResources("invalid Claude recovery context")
		}
	}

	mcpConfig, err := claudeMCPServers(spec.MCPServers, d.environment)
	if err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	openOptions := sessionOpenOptions(spec, mcpConfig)

	d.mu.Lock()
	started := d.started
	stopped := d.stopped || d.stopping
	d.mu.Unlock()
	if !started || stopped {
		if resume != "" {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, runtime.ErrResumeUnavailable)
		}
		return runtime.DriverSession{}, noResources("driver not running")
	}

	var native agent.Session
	resumeOptions := agent.ResumeOptions{SessionID: resume, OpenOptions: openOptions}
	switch {
	case resume == "":
		native, err = d.provider.Open(ctx, openOptions)
	case overridePrompt:
		provider, ok := d.provider.(interface {
			ResumeWithSystemPromptSnapshot(context.Context, agent.ResumeOptions, bool) (agent.Session, error)
		})
		if !ok {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, runtime.Unsupported())
		}
		native, err = provider.ResumeWithSystemPromptSnapshot(ctx, resumeOptions, false)
	default:
		native, err = d.provider.Resume(ctx, resumeOptions)
	}
	if err != nil {
		cause := mapClaudeError(err)
		if failedNativeCleanup(err) {
			return runtime.DriverSession{}, cause
		}
		if resume != "" && claudeRecoveryMissing(err) {
			cause = errors.Join(runtime.ErrRecoveryMaterialMissing, cause)
		}
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, cause)
	}
	id := native.ID()

	s := &session{
		native:  native,
		process: sessionLocalProcess(native),
		address: address,
		source:  events.NewSource(),
	}
	d.mu.Lock()
	if d.sessions[id] != nil {
		d.mu.Unlock()
		if cleanup := native.Close(context.WithoutCancel(ctx)); cleanup != nil {
			return runtime.DriverSession{}, mapClaudeError(cleanup)
		}
		return runtime.DriverSession{}, noResources("duplicate native identity")
	}
	d.sessions[id] = s
	d.mu.Unlock()

	remove := func() {
		d.mu.Lock()
		if d.sessions[id] == s {
			delete(d.sessions, id)
		}
		d.mu.Unlock()
	}
	fail := func(cause error) (runtime.DriverSession, error) {
		if resume != "" && initial != nil && s.process != nil && runtime.ProcessExitedUnexpectedly(ctx, s.process) {
			// The Service still owns the failed resume and its accepted facts.
			// Keep its original source available for process-exit settlement.
			return runtime.DriverSession{SessionID: id, Source: s.source}, cause
		}
		if cleanup := s.arcClose(ctx); cleanup != nil {
			return runtime.DriverSession{SessionID: id, Source: s.source}, errors.Join(cause, cleanup)
		}
		remove()
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, cause)
	}
	if err := d.startRelay(s, nil); err != nil {
		return fail(err)
	}

	if resume == "" {
		if err := d.vault.Save(id, address, spec, map[string]string{"id": id, "cwd": spec.Cwd}); err != nil {
			return fail(err)
		}
	}

	var receipt *runtime.InputReceipt
	if initial != nil {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		// The session is established; retain the SDK operation's receipt even if
		// the caller abandons its wait.
		result, inputErr := native.StartOrSteer(context.WithoutCancel(ctx), *initial)
		if inputErr != nil {
			cause := mapClaudeError(inputErr)
			if resume != "" && inputMayBeUnknown(inputErr) {
				cause = errors.Join(&runtime.OperationError{
					Code:    "outcome_unknown",
					Reason:  "resume_input_unverified",
					Message: "New input dispatch was not verified; do not resend",
				}, cause)
			}
			return fail(cause)
		}
		if result.Result == agent.InputNotApplied {
			return fail(errors.Join(
				runtime.ErrFailedPrecondition,
				runtime.ErrWorkUnsettled,
				errors.New("claude input was not applied"),
			))
		}
		mapped := agentrelay.MapInputReceipt(result)
		receipt = &mapped
	}

	return runtime.DriverSession{
		Observation:         s.relay,
		SessionID:           id,
		Capabilities:        native.Capabilities(),
		EffectiveTools:      native.EffectiveTools(),
		Source:              s.source,
		InitialInputReceipt: receipt,
	}, nil
}

func sessionOpenOptions(spec runtime.SessionSpec, mcpConfig claudeMCPConfig) agent.OpenOptions {
	options := spec.SDKOpenOptions()
	options.MCPServers = mcpConfig.servers
	options.ProcessEnv = mcpConfig.processEnv
	return options
}

func (s *session) closeNative(ctx context.Context) error {
	s.closeOnce.Do(func() {
		err := s.native.Close(context.WithoutCancel(ctx))
		s.nativeReleased = err == nil || releasedClaudeClose(err)
		s.closeErr = mapClaudeError(err)
	})
	return s.closeErr
}

func (s *session) arcClose(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	closeErr := s.closeNative(context.WithoutCancel(ctx))
	if closeErr != nil {
		return closeErr
	}
	if s.relay != nil {
		<-s.relay.Done()
	}
	return closeErr
}

func (d *Driver) startRelay(s *session, replay *agentrelay.ReplayConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	relay, err := agentrelay.Start(d.life, agentrelay.Config{
		Session:      s.native,
		Address:      s.address,
		Source:       s.source,
		Interactions: &s.interactions,
		Replay:       replay,
		ExpectedEOF: func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.closing
		},
		Sink: func(ctx context.Context, event events.SessionEvent) error {
			if event.Replay != nil {
				return d.pipe.Send(ctx, event)
			}
			s.mu.Lock()
			if state, ok := event.Payload().(events.StateUpdate); ok && state.State != nil && *state.State == events.Idle {
				s.clearCancelLocked()
			}
			s.mu.Unlock()
			return d.pipe.Send(ctx, event)
		},
	})
	if err != nil {
		return err
	}
	s.relay = relay
	go func() {
		<-relay.Done()
		s.mu.Lock()
		closing := s.closing
		if !closing {
			s.err = errors.Join(errors.New("claude event observation ended"), relay.Err())
		}
		s.mu.Unlock()
	}()
	return nil
}

func (d *Driver) get(id string) (*session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[id]
	if s == nil || d.stopped || d.stopping {
		return nil, runtime.ErrSessionUnavailable
	}
	return s, nil
}

func (d *Driver) SendPrompt(ctx context.Context, id string, input runtime.Input) (runtime.InputReceipt, error) {
	if err := runtime.ValidateInput(input); err != nil {
		return runtime.InputReceipt{}, err
	}
	s, err := d.get(id)
	if err != nil {
		return runtime.InputReceipt{}, err
	}
	s.command.Lock()
	defer s.command.Unlock()
	s.mu.Lock()
	if s.closing || s.err != nil {
		s.mu.Unlock()
		return runtime.InputReceipt{}, runtime.FailedPrecondition("session unavailable")
	}
	s.mu.Unlock()

	result, err := s.native.StartOrSteer(ctx, input)
	receipt := agentrelay.MapInputReceipt(result)
	if err != nil {
		var dispatch *nativeclaude.DispatchError
		if receipt.Acceptance.Sent == nil && agent.CodeOf(err) != agent.ErrorOutcomeUnknown &&
			errors.As(err, &dispatch) && dispatch.State == nativeclaude.NotSent {
			receipt.Acceptance.Sent = runtime.Bool(false)
		}
		return receipt, mapClaudeError(err)
	}
	if result.Result == agent.InputAppliedNewWork {
		s.mu.Lock()
		s.clearCancelLocked()
		s.mu.Unlock()
	}
	return receipt, nil
}

func (d *Driver) AnswerInteraction(ctx context.Context, id, ref string, answer any) (runtime.Acceptance, error) {
	s, err := d.get(id)
	if err != nil {
		return runtime.Acceptance{}, err
	}
	s.mu.Lock()
	if s.closing || s.err != nil {
		s.mu.Unlock()
		return runtime.Acceptance{}, runtime.FailedPrecondition("session unavailable")
	}
	s.mu.Unlock()
	return s.interactions.Answer(ctx, s.native, agent.InteractionRef(ref), answer, mapClaudeError)
}

func (d *Driver) PendingInteractions(id string, source events.Source) ([]events.SessionEvent, bool, error) {
	s, err := d.get(id)
	if err != nil {
		return nil, true, err
	}
	if !source.SameRun(s.source) {
		return nil, true, nil
	}
	s.mu.Lock()
	closing, failed := s.closing, s.err != nil
	s.mu.Unlock()
	if closing {
		return nil, true, runtime.ErrSessionUnavailable
	}
	if failed {
		return nil, true, cmp.Or(s.relay.Err(), runtime.ErrSessionUnavailable)
	}
	return agentrelay.PendingInteractions(s.native, s.address, source)
}

func (d *Driver) CloseSession(ctx context.Context, id string) error {
	_, err := d.CloseSessionWithDelivery(ctx, id)
	return err
}

// CloseSessionWithDelivery reports a source after a clean relay end and routing flush.
func (d *Driver) CloseSessionWithDelivery(ctx context.Context, id string) (events.Source, error) {
	d.mu.Lock()
	s := d.sessions[id]
	if s == nil {
		d.mu.Unlock()
		return events.Source{}, nil
	}
	if s.drainedCloseErr != nil {
		err := s.drainedCloseErr
		d.mu.Unlock()
		closetrace.NativeReleased(ctx, true)
		return events.Source{}, err
	}
	relay := s.relay
	d.mu.Unlock()
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	finish := closetrace.Start(ctx, "native_release")
	closeErr := s.closeNative(ctx)
	released := attribute.Bool("native_released", s.nativeReleased)
	closetrace.NativeReleased(ctx, s.nativeReleased)
	finish(closeErr, released)
	if !s.nativeReleased {
		return events.Source{}, closeErr
	}
	if err := d.drainSession(ctx, s, false); err != nil {
		return events.Source{}, cmp.Or(closeErr, err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if closeErr != nil {
		// Keep the SDK failure readable by repeated CloseSession calls until Stop.
		if s.drainedCloseErr == nil {
			s.drainedCloseErr = errors.Join(closeErr, runtime.ErrResourcesReleased)
		}
		return events.Source{}, s.drainedCloseErr
	}
	if d.sessions[id] == s {
		delete(d.sessions, id)
	}
	if relay != nil && relay.Err() == nil && relay.DeliveryErr() == nil {
		return s.source, nil
	}
	return events.Source{}, nil
}

func (d *Driver) drainSession(ctx context.Context, s *session, requireDelivery bool) error {
	released := attribute.Bool("native_released", true)
	d.mu.Lock()
	relay := s.relay
	d.mu.Unlock()
	if relay != nil {
		finish := closetrace.Start(ctx, "claude_relay")
		select {
		case <-relay.Done():
			relayErr := relay.Err()
			result := "no_error_reported"
			if relayErr != nil {
				result = "error_reported"
			}
			finish(relayErr, released, attribute.String("relay_result", result))
		case <-ctx.Done():
			finish(ctx.Err(), released, attribute.String("relay_result", "unknown"))
			return ctx.Err()
		}
		if requireDelivery {
			if err := relay.DeliveryErr(); err != nil {
				return err
			}
		} else if err := relay.ReplayDeliveryErr(); err != nil {
			return err
		}
	}
	finish := closetrace.Start(ctx, "driver_route_ack")
	err := d.pipe.FlushSession(ctx, s.address.Namespace, s.address.SessionName)
	finish(err, released)
	return err
}

func (d *Driver) Stop(ctx context.Context) error {
	d.op.Lock()
	defer d.op.Unlock()
	d.mu.Lock()
	if d.stopped {
		err := d.stopErr
		d.mu.Unlock()
		return err
	}
	if d.stopping {
		d.mu.Unlock()
		return errors.New("driver stopping")
	}
	for _, s := range d.sessions {
		if s.drainedCloseErr == nil {
			d.mu.Unlock()
			return errors.New("close sessions before stopping")
		}
	}
	if d.opening != 0 || d.loading != 0 {
		d.mu.Unlock()
		return errors.New("close sessions before stopping")
	}
	d.stopping = true
	d.mu.Unlock()
	err := d.provider.Stop(context.WithoutCancel(ctx))
	if agentrelay.StopRejected(err) {
		d.mu.Lock()
		d.stopping = false
		d.mu.Unlock()
		return mapClaudeError(err)
	}
	stopErr := mapClaudeError(err)
	d.cancel()
	d.mu.Lock()
	d.stopping = false
	d.stopped = true
	clear(d.sessions)
	d.stopErr = stopErr
	d.mu.Unlock()
	d.pipe.End(nil)
	return stopErr
}

func (d *Driver) Cancel(ctx context.Context, id string) (runtime.CancelReceipt, error) {
	unsent := runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	s, err := d.get(id)
	if err != nil {
		return unsent, err
	}
	s.command.Lock()
	defer s.command.Unlock()
	if err := ctx.Err(); err != nil {
		return unsent, fmt.Errorf("not_sent: interrupt: %w", err)
	}
	s.mu.Lock()
	if s.cancelSet {
		receipt, err := s.cancelResult, s.cancelErr
		s.mu.Unlock()
		return receipt, err
	}
	s.mu.Unlock()

	receipt, err := s.native.Interrupt(ctx, agent.InterruptOptions{})
	result := agentrelay.MapCancelReceipt(receipt)
	if err != nil {
		mapped := mapClaudeError(err)
		switch {
		case result.Acceptance.Sent != nil && !*result.Acceptance.Sent:
			return result, fmt.Errorf("not_sent: interrupt: %w", mapped)
		case agent.CodeOf(err) == agent.ErrorNativeRejected:
			mapped = fmt.Errorf("native_rejected: interrupt: %w", mapped)
		default:
			mapped = fmt.Errorf("outcome_unknown: interrupt: %w", mapped)
		}
		s.mu.Lock()
		s.cancelSet = true
		s.cancelErr = mapped
		s.cancelResult = result
		s.mu.Unlock()
		return result, mapped
	}
	if receipt.Result == agent.InterruptAcknowledged {
		s.mu.Lock()
		s.cancelSet = true
		s.cancelResult = result
		s.mu.Unlock()
	}
	return result, nil
}

func inputMayBeUnknown(err error) bool {
	if err == nil {
		return false
	}
	if dispatch, ok := errors.AsType[*nativeclaude.DispatchError](err); ok {
		return dispatch.State != nativeclaude.NotSent
	}
	switch agent.CodeOf(err) {
	case agent.ErrorOutcomeUnknown, agent.ErrorUnavailable:
		return true
	default:
		return false
	}
}

func claudeRecoveryMissing(err error) bool {
	var nativeError *agent.Error
	return errors.As(err, &nativeError) && nativeError != nil && nativeError.Reason == agentclaude.ErrorReasonResumePreflightMissing
}

func mapClaudeError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*runtime.OperationError](err); ok {
		return err
	}
	var native *agent.Error
	if errors.As(err, &native) && native != nil {
		return agentrelay.MapError(err)
	}
	switch {
	case errors.Is(err, context.Canceled):
		return errors.Join(&runtime.OperationError{
			Code:    "unavailable",
			Reason:  "operation_canceled",
			Message: "Agent operation was canceled",
		}, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return errors.Join(&runtime.OperationError{
			Code:    "unavailable",
			Reason:  "operation_deadline_exceeded",
			Message: "Agent operation exceeded its deadline",
		}, context.DeadlineExceeded)
	default:
		return &runtime.OperationError{
			Code:    "unavailable",
			Reason:  "agent_operation",
			Message: "Agent operation failed",
		}
	}
}

// Claude Close waits for native cleanup before returning the session terminal.
// Reject an unrecognized or joined close result and any incomplete shutdown.
//
//nolint:errorlint // Only the exact SDK close result proves release.
func releasedClaudeClose(err error) bool {
	closeErr, ok := err.(*agent.Error)
	if !ok || closeErr == nil || !strings.HasPrefix(closeErr.Reason, "close_") {
		return false
	}
	terminal, ok := closeErr.Cause.(*nativeclaude.Error)
	return ok && terminal != nil && terminal.Op == "session" && !errors.Is(terminal, nativeclaude.ErrShutdownTimeout)
}

//nolint:errorlint // Inspect each error-tree node so a matching branch cannot hide another failed close.
func failedNativeCleanup(err error) bool {
	if errors.Is(err, nativeclaude.ErrShutdownTimeout) {
		return true
	}
	if native, ok := err.(*agent.Error); ok && strings.HasPrefix(native.Reason, "close_") {
		// SDK Close waits for cleaned before returning the session terminal.
		// Its business outcome may still be unknown; only shutdown timeout
		// indicates unfinished cleanup. Separate close failures remain checked.
		return !releasedClaudeClose(native)
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return slices.ContainsFunc(joined.Unwrap(), failedNativeCleanup)
	}
	if cause := errors.Unwrap(err); cause != nil {
		return failedNativeCleanup(cause)
	}
	return false
}

func noResources(message string) error {
	return errors.Join(runtime.ErrResourcesReleased, errors.New(message))
}

// SessionObservation exposes the relay for a binding created by history load.
func (d *Driver) SessionObservation(id string) runtime.SessionObservation {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.sessions[id]; s != nil && s.relay != nil {
		return s.relay
	}
	return nil
}
