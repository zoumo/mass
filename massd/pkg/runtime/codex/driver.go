// Package codex adapts the Codex agent provider to MASS runtime ownership.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	sdk "github.com/zoumo/agent-sdk-go/client/codex"
	ct "github.com/zoumo/agent-sdk-go/client/codex/types"
	"github.com/zoumo/agent-sdk-go/processenv"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/runtime/internal/recovery"
)

type options struct {
	runtime.ProcessConfig
	connect *agentcodex.ConnectOptions
}

var _ runtime.PendingInteractionDriver = (*Driver)(nil)

// codexReadClient is the read-only subset MASS uses for recovery and reconciliation.
// The concrete SDK client remains owned by the provider.
type codexReadClient interface {
	ReadThread(context.Context, ct.ThreadReadParams) (ct.ThreadReadResponse, error)
	ListThreadTurns(context.Context, ct.ThreadTurnsListParams) (ct.ThreadTurnsListResponse, error)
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
	config := agentcodex.Config{
		TracerProvider: f.TracerProvider,
		MeterProvider:  f.MeterProvider,
		Connect:        o.connect,
		Initialize:     ct.InitializeParams{ClientInfo: ct.ClientInfo{Name: "mass", Version: "2"}},
	}
	var environment processenv.Snapshot
	if o.connect == nil {
		o.Executable, err = o.ResolveExecutable("codex")
		if err != nil {
			return nil, err
		}
		environment, err = o.ResolveEnvironment()
		if err != nil {
			return nil, err
		}
		config.Launch = &agentcodex.LaunchOptions{
			Executable: o.Executable,
			Args:       o.Args,
			Dir:        o.Dir,
			Listen:     o.Listen,
			Env:        o.LaunchEnvironment(environment, "codex"),
		}
	}
	provider := agentcodex.New(config)
	driver := newDriver(
		recovery.Vault{Dir: f.RecoveryDir, Kind: "codex", Owner: name, Executable: o.Executable},
		o,
		provider,
		func() (codexReadClient, error) {
			client, err := provider.NativeClient()
			if err != nil {
				return nil, err
			}
			return client, nil
		},
	)
	driver.environment = environment
	return driver, nil
}

func newDriver(vault recovery.Vault, options options, provider agent.Core, nativeClient func() (codexReadClient, error)) *Driver {
	return &Driver{
		vault:        vault,
		options:      options,
		provider:     provider,
		nativeClient: nativeClient,
		pipe:         events.NewEventPipe(128),
		sessions:     map[string]*session{},
	}
}

type session struct {
	interactions agentrelay.Interactions
	native       agent.Session
	relay        *agentrelay.Relay
	address      runtime.Address
	source       events.Source
	closing      atomic.Bool
	closeMu      sync.Mutex
	closeOnce    sync.Once
	closeErr     error
	cancelOp     sync.Mutex
	controlMu    sync.Mutex

	activeWork    string
	observedTurn  string // root Turn identified by native events or an input receipt
	lastFinished  string
	cancelWork    string
	cancelReceipt runtime.CancelReceipt
	cancelErr     error
}

func (s *session) observationError() error {
	if s == nil || s.relay == nil {
		return runtime.FailedPrecondition("session observation unavailable")
	}
	if err := s.relay.Err(); err != nil {
		return err
	}
	select {
	case <-s.relay.Done():
		return fmt.Errorf("%w: observation ended", runtime.ErrSessionUnavailable)
	default:
		return nil
	}
}

type Driver struct {
	opening       int
	loads         map[string]*nativeLoad
	vault         recovery.Vault
	mu            sync.Mutex
	op            sync.Mutex
	options       options
	environment   processenv.Snapshot
	pipe          *events.EventPipe
	taken         bool
	provider      agent.Core
	nativeClient  func() (codexReadClient, error)
	providerReady bool
	providerCaps  agent.Capabilities
	sessions      map[string]*session
	stopped       bool
	stopping      bool
	stopErr       error
	life          context.Context
	cancel        context.CancelFunc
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

func (d *Driver) LocalProcess() (agent.LocalProcess, bool) {
	owner, ok := d.provider.(agent.LocalProcessOwner)
	if !ok {
		return nil, false
	}
	return owner.LocalProcess()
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
	if d.providerReady {
		capabilities := d.providerCaps.Clone()
		d.mu.Unlock()
		return capabilities, nil
	}
	provider := d.provider
	d.mu.Unlock()
	if provider == nil {
		return agent.Capabilities{}, errors.New("provider unavailable")
	}

	capabilities, err := provider.Start(ctx)
	if err != nil {
		return agent.Capabilities{}, agentrelay.MapError(err)
	}
	life, cancel := context.WithCancel(context.Background())

	d.mu.Lock()
	d.providerReady = true
	d.providerCaps = capabilities
	d.life = life
	d.cancel = cancel
	snapshot := d.providerCaps.Clone()
	d.mu.Unlock()
	return snapshot, nil
}

func (d *Driver) OpenSession(ctx context.Context, address runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	return d.open(ctx, "", address, spec)
}

func (*Driver) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateTextInput(input)
}

func (d *Driver) OpenSessionWithInput(ctx context.Context, address runtime.Address, spec runtime.SessionSpec, input runtime.Input) (runtime.DriverSession, error) {
	if err := d.ValidateInitialInput(input); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	native, err := d.OpenSession(ctx, address, spec)
	if err != nil {
		return native, err
	}
	if err := ctx.Err(); err != nil {
		return native, err
	}
	receipt, err := d.sendPrompt(context.WithoutCancel(ctx), native.SessionID, input)
	if err != nil {
		return native, err
	}
	native.InitialInputReceipt = &receipt
	return native, nil
}

func (d *Driver) ResumeSession(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	return d.open(ctx, id, address, spec)
}

func (d *Driver) ResumeSessionWithInput(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, input runtime.Input) (runtime.DriverSession, error) {
	if err := d.ValidateInitialInput(input); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	native, err := d.ResumeSession(ctx, id, address, spec)
	if err != nil {
		return native, err
	}
	if err := ctx.Err(); err != nil {
		return native, err
	}
	receipt, err := d.sendPrompt(context.WithoutCancel(ctx), native.SessionID, input)
	if err != nil {
		if public, ok := errors.AsType[*runtime.OperationError](err); ok && public.Code == "unavailable" &&
			(receipt.Acceptance.Sent == nil || *receipt.Acceptance.Sent) {
			err = outcomeUnknown("resume_input_unverified", "New input dispatch was not verified; do not resend", err)
		}
		return native, err
	}
	native.InitialInputReceipt = &receipt
	return native, nil
}

func (d *Driver) open(ctx context.Context, resume string, address runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	d.mu.Lock()
	unavailable := d.stopped || d.stopping || resume != "" && !d.providerReady
	if unavailable || len(d.sessions)+d.opening >= 128 {
		d.mu.Unlock()
		if resume != "" {
			reason := runtime.ErrResumeCapacity
			if unavailable {
				reason = runtime.ErrResumeUnavailable
			}
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, reason)
		}
		return runtime.DriverSession{}, noResources("driver unavailable or session capacity exhausted")
	}
	d.opening++
	provider := d.provider
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.opening--
		d.mu.Unlock()
	}()

	openOptions := spec.SDKOpenOptions()
	if err := openOptions.Validate(); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, agentrelay.MapError(err))
	}
	if err := d.vault.Check(); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	if !filepath.IsAbs(spec.Cwd) {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, runtime.InvalidArgument("absolute cwd required"))
	}
	if len(spec.AdditionalDirs) > 0 {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, runtime.UnsupportedOption("additional_dirs_unsupported", "Additional directories are not supported by this Codex runtime"))
	}
	mcpServers, err := codexMCPServers(spec.MCPServers, d.environment)
	if err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	reader, err := d.reader()
	if err != nil {
		return runtime.DriverSession{}, err
	}

	var saved ct.Thread
	if resume != "" {
		material, err := d.vault.Load(resume, address, spec)
		if err != nil {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
		}
		if err := json.Unmarshal(material.Context, &saved); err != nil {
			return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
		}
		if err := validateRecoveryMaterial(saved, resume, spec.Cwd); err != nil {
			return runtime.DriverSession{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return runtime.DriverSession{}, errors.Join(runtime.ErrResourcesReleased, err)
	}
	openOptions.MCPServers = mcpServers
	dispatchCtx := context.WithoutCancel(ctx)
	var native agent.Session
	if resume != "" {
		native, err = provider.Resume(dispatchCtx, agent.ResumeOptions{SessionID: resume, OpenOptions: openOptions})
	} else {
		native, err = provider.Open(dispatchCtx, openOptions)
	}
	if err != nil {
		mapped := agentrelay.MapError(err)
		if resume != "" {
			if _, released := errors.AsType[*sdk.ResumeReleasedError](err); released {
				mapped = errors.Join(mapped, runtime.ErrResourcesReleased)
			}
		}
		return runtime.DriverSession{}, mapped
	}
	if native == nil {
		return runtime.DriverSession{}, outcomeUnknown("native_identity_unverified", "Provider returned no native session", nil)
	}
	keep := false
	defer func() {
		if !keep {
			_ = native.Close(dispatchCtx)
		}
	}()

	id := native.ID()
	if id == "" || (resume != "" && id != resume) {
		return runtime.DriverSession{}, outcomeUnknown("native_identity_unverified", "Native session identity was not verified", nil)
	}
	read, err := reader.ReadThread(dispatchCtx, ct.ThreadReadParams{ThreadID: id, IncludeTurns: ct.Some(false)})
	if err != nil {
		return runtime.DriverSession{}, outcomeUnknown("native_identity_unverified", "Native session identity could not be read; do not retry by identity", err)
	}
	if err := validateOpenedThread(read.Thread, id, spec.Cwd); err != nil {
		return runtime.DriverSession{}, outcomeUnknown("native_identity_unverified", "Native session identity or context did not match", err)
	}
	if resume != "" {
		if !sameRecoveryIdentity(saved, read.Thread) {
			return runtime.DriverSession{}, errors.New("native recovery ownership mismatch")
		}
	} else if err := d.vault.Save(id, address, spec, read.Thread); err != nil {
		return runtime.DriverSession{}, outcomeUnknown("recovery_material_unverified", "Recovery material could not be saved", err)
	}

	s, err := d.bindSession(native, address, events.NewSource(), nil)
	if err != nil {
		return runtime.DriverSession{}, err
	}
	keep = true
	return runtime.DriverSession{
		Observation:    s.relay,
		SessionID:      id,
		Capabilities:   native.Capabilities(),
		EffectiveTools: native.EffectiveTools(),
		Source:         s.source,
	}, nil
}

func (d *Driver) bindSession(native agent.Session, address runtime.Address, source events.Source, replay *agentrelay.ReplayConfig) (*session, error) {
	if native == nil || native.ID() == "" {
		return nil, errors.New("bound agent session has no native identity")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped || d.stopping || d.life == nil {
		return nil, noResources("driver unavailable")
	}
	if d.sessions[native.ID()] != nil {
		return nil, errors.New("duplicate native identity")
	}
	s := &session{native: native, address: address, source: source}
	relay, err := agentrelay.Start(d.life, agentrelay.Config{
		Session:      native,
		Address:      address,
		Source:       source,
		Interactions: &s.interactions,
		Replay:       replay,
		ExpectedEOF: func() bool {
			return s.closing.Load()
		},
		Sink: func(ctx context.Context, event events.SessionEvent) error {
			if event.Replay != nil {
				return d.pipe.Send(ctx, event)
			}
			source := codexEventSource(event)
			if work := source.Work(); work != "" {
				s.observeWork(event, work)
				remapped, err := events.NewEvent(event.EventBase, event.Payload(), source)
				if err != nil {
					return err
				}
				event = remapped
			}
			return d.pipe.Send(ctx, event)
		},
	})
	if err != nil {
		return nil, err
	}
	s.relay = relay

	d.sessions[native.ID()] = s
	return s, nil
}

func (d *Driver) SendPrompt(ctx context.Context, id string, input runtime.Input) (runtime.InputReceipt, error) {
	if err := runtime.ValidateInput(input); err != nil {
		return runtime.InputReceipt{}, err
	}
	return d.sendPrompt(ctx, id, input)
}

func (d *Driver) sendPrompt(ctx context.Context, id string, input runtime.Input) (runtime.InputReceipt, error) {
	s, err := d.ordinarySession(id)
	if err != nil {
		return runtime.InputReceipt{}, err
	}
	receipt, err := s.native.StartOrSteer(ctx, input)
	mapped := agentrelay.MapInputReceipt(receipt)
	if err != nil {
		var dispatch *sdk.CallError
		if mapped.Acceptance.Sent == nil && agent.CodeOf(err) != agent.ErrorOutcomeUnknown &&
			errors.As(err, &dispatch) && dispatch.Dispatch == sdk.NotSent {
			mapped.Acceptance.Sent = runtime.Bool(false)
		}
		return mapped, agentrelay.MapError(err)
	}
	switch mapped.Result {
	case agent.InputAppliedNewWork, agent.InputAppliedCurrentWork:
		// Codex returns the same native turn ID in the receipt and its event source.
		mapped.Work = mapped.Submission
	}
	if mapped.Result != agent.InputNotApplied && mapped.Submission != "" {
		s.controlMu.Lock()
		if mapped.Work != "" {
			s.observedTurn = mapped.Work
		}
		if mapped.Submission != s.lastFinished {
			s.setActiveWorkLocked(mapped.Submission)
		}
		s.controlMu.Unlock()
	}
	return mapped, nil
}

func (d *Driver) AnswerInteraction(ctx context.Context, id, ref string, answer any) (runtime.Acceptance, error) {
	s, err := d.ordinarySession(id)
	if err != nil {
		return runtime.Acceptance{}, err
	}
	return s.interactions.Answer(ctx, s.native, agent.InteractionRef(ref), answer, agentrelay.MapError)
}

func (d *Driver) PendingInteractions(id string, source events.Source) ([]events.SessionEvent, bool, error) {
	s, err := d.ordinarySession(id)
	if err != nil {
		return nil, true, err
	}
	if !source.SameRun(s.source) {
		return nil, true, nil
	}
	return agentrelay.PendingInteractions(s.native, s.address, source)
}

func (d *Driver) Cancel(ctx context.Context, id string) (runtime.CancelReceipt, error) {
	unsent := runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	d.mu.Lock()
	s := d.sessions[id]
	stopped, stopping := d.stopped, d.stopping
	d.mu.Unlock()
	switch {
	case s == nil:
		return unsent, runtime.FailedPrecondition("session not found")
	case stopped || stopping:
		return unsent, runtime.FailedPrecondition("driver unavailable")
	case s.closing.Load():
		return unsent, runtime.FailedPrecondition("session closing")
	}
	s.cancelOp.Lock()
	defer s.cancelOp.Unlock()
	s.controlMu.Lock()
	if receipt, cancelErr, ok := s.cachedCancelLocked(); ok {
		s.controlMu.Unlock()
		return receipt, cancelErr
	}
	work := s.workForCancelLocked()
	s.controlMu.Unlock()
	if _, err := d.ordinarySession(id); err != nil {
		return unsent, err
	}
	if work == "" {
		unsent.Result = "noActiveWork"
		return unsent, nil
	}
	if err := ctx.Err(); err != nil {
		return unsent, fmt.Errorf("not_sent: interrupt: %w", err)
	}
	receipt, err := s.native.Interrupt(ctx, agent.InterruptOptions{})
	mapped := agentrelay.MapCancelReceipt(receipt)
	if err != nil {
		if sent := mapped.Acceptance.Sent; sent != nil && !*sent {
			return mapped, fmt.Errorf("not_sent: interrupt: %w", agentrelay.MapError(err))
		}
		cancelErr := mapCancelError(err)
		s.controlMu.Lock()
		if s.activeWork == work {
			s.cacheCancelLocked(work, mapped, cancelErr)
		}
		s.controlMu.Unlock()
		return mapped, cancelErr
	}
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	if s.activeWork != work {
		return mapped, nil
	}
	switch {
	case mapped.Result == "noActiveWork":
		s.clearActiveWorkLocked()
	case mapped.Target == "" || mapped.Target == work:
		s.cacheCancelLocked(work, mapped, nil)
	}
	return mapped, nil
}

func mapCancelError(err error) error {
	mapped := agentrelay.MapError(err)
	if agent.CodeOf(err) == agent.ErrorNativeRejected {
		return fmt.Errorf("native_rejected: interrupt: %w", mapped)
	}
	return fmt.Errorf("outcome_unknown: interrupt: %w", mapped)
}

func (s *session) observeWork(event events.SessionEvent, work string) {
	state, ok := event.Payload().(events.StateUpdate)
	if !ok || state.State == nil {
		return
	}
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	meta, _ := event.Meta["codex"].(map[string]any)
	if _, child := meta["sourceThreadId"]; !child {
		method, _ := meta["method"].(string)
		if method == "turn/started" || (method == "turn/completed" && s.observedTurn == "") {
			s.observedTurn = work
		}
	}
	if *state.State == events.Idle {
		s.lastFinished = work
		if s.activeWork == "" || s.activeWork == work {
			s.clearActiveWorkLocked()
		}
		return
	}
	s.setActiveWorkLocked(work)
}

func (s *session) setActiveWorkLocked(work string) {
	if work == "" || s.activeWork == work {
		return
	}
	s.activeWork = work
	if s.cancelWork != work {
		s.clearCancelLocked()
	}
}

func (s *session) clearActiveWorkLocked() {
	s.activeWork = ""
}

func (s *session) workForCancelLocked() string {
	return s.activeWork
}

func (s *session) cachedCancelLocked() (runtime.CancelReceipt, error, bool) {
	work := s.workForCancelLocked()
	if work == "" || s.cancelWork != work {
		return runtime.CancelReceipt{}, nil, false
	}
	return s.cancelReceipt, s.cancelErr, true
}

func (s *session) cacheCancelLocked(work string, receipt runtime.CancelReceipt, err error) {
	s.cancelWork = work
	s.cancelReceipt = receipt
	s.cancelErr = err
}

func (s *session) clearCancelLocked() {
	s.cancelWork = ""
	s.cancelReceipt = runtime.CancelReceipt{}
	s.cancelErr = nil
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
	s.closing.Store(true)
	d.mu.Unlock()

	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	process := runtime.ExitedRuntimeProcess(ctx, d)
	if process == nil {
		s.closeOnce.Do(func() { s.closeErr = agentrelay.MapError(s.native.Close(context.WithoutCancel(ctx))) })
		if s.closeErr != nil {
			process = runtime.ExitedRuntimeProcess(ctx, d)
			if process == nil {
				return events.Source{}, s.closeErr
			}
		}
	}
	if process != nil {
		if err := process.WaitRelease(ctx); err != nil {
			return events.Source{}, err
		}
	}
	select {
	case <-s.relay.Done():
	default:
		select {
		case <-s.relay.Done():
		case <-ctx.Done():
			return events.Source{}, ctx.Err()
		}
	}
	if err := d.pipe.FlushSession(ctx, s.address.Namespace, s.address.SessionName); err != nil {
		return events.Source{}, err
	}
	if process != nil {
		if err := s.relay.DeliveryErr(); err != nil {
			return events.Source{}, err
		}
	} else if err := s.relay.ReplayDeliveryErr(); err != nil {
		return events.Source{}, err
	}
	d.mu.Lock()
	if d.sessions[id] == s {
		delete(d.sessions, id)
	}
	d.mu.Unlock()
	if process == nil && s.relay.Err() == nil && s.relay.DeliveryErr() == nil {
		return s.source, nil
	}
	return events.Source{}, nil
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
	if len(d.sessions) != 0 || d.opening != 0 {
		d.mu.Unlock()
		return errors.New("close sessions before stopping")
	}
	d.stopping = true
	provider := d.provider
	d.mu.Unlock()

	var stopErr error
	if provider != nil {
		err := provider.Stop(context.WithoutCancel(ctx))
		if agentrelay.StopRejected(err) {
			d.mu.Lock()
			d.stopping = false
			d.mu.Unlock()
			return agentrelay.MapError(err)
		}
		stopErr = agentrelay.MapError(err)
	}
	d.mu.Lock()
	d.stopped = true
	d.stopErr = stopErr
	d.stopping = false
	cancel := d.cancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.pipe.End(nil)
	return stopErr
}

func (d *Driver) ordinarySession(id string) (*session, error) {
	d.mu.Lock()
	s := d.sessions[id]
	unavailable := d.stopped || d.stopping || s == nil || s.closing.Load()
	d.mu.Unlock()
	if unavailable {
		return nil, runtime.ErrSessionUnavailable
	}
	if err := s.observationError(); err != nil {
		return nil, err
	}
	return s, nil
}

func (d *Driver) reader() (codexReadClient, error) {
	d.mu.Lock()
	active := d.providerReady && !d.stopped && !d.stopping
	read := d.nativeClient
	d.mu.Unlock()
	if !active || read == nil {
		return nil, noResources("driver not running")
	}
	client, err := read()
	if err != nil {
		return nil, agentrelay.MapError(err)
	}
	if client == nil {
		return nil, noResources("native reader unavailable")
	}
	return client, nil
}

func validateRecoveryMaterial(saved ct.Thread, id, cwd string) error {
	if saved.ID != id || saved.SessionID == "" || saved.Ephemeral || !runtime.EqualNativePath(saved.Cwd, cwd) {
		return noResources("invalid native recovery context")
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

func validateOpenedThread(thread ct.Thread, id, cwd string) error {
	if thread.ID != id || thread.SessionID == "" || thread.Ephemeral || !runtime.EqualNativePath(thread.Cwd, cwd) {
		return errors.New("invalid native thread identity")
	}
	return nil
}

func sameRecoveryIdentity(saved, observed ct.Thread) bool {
	return observed.ID == saved.ID &&
		observed.SessionID == saved.SessionID &&
		runtime.EqualNativePath(observed.Cwd, saved.Cwd) &&
		sameNativeCreatedAt(observed.CreatedAt, saved.CreatedAt) &&
		observed.ModelProvider == saved.ModelProvider &&
		!observed.Ephemeral &&
		reflect.DeepEqual(observed.Path, saved.Path)
}

func noResources(message string) error {
	return errors.Join(runtime.ErrResourcesReleased, errors.New(message))
}

func outcomeUnknown(reason, message string, cause error) error {
	err := &runtime.OperationError{Code: "outcome_unknown", Reason: reason, Message: message}
	if cause != nil {
		return errors.Join(err, cause)
	}
	return err
}

func codexEventSource(event events.SessionEvent) events.Source {
	codexMeta, _ := event.Meta["codex"].(map[string]any)
	turnID, _ := codexMeta["turnId"].(string)
	if turnID == "" {
		return event.Source()
	}
	// Only a root turn completion can settle the Prompt, even when a child shares its ID.
	_, child := codexMeta["sourceThreadId"]
	if _, state := event.Payload().(events.StateUpdate); state && !child && codexMeta["method"] == "turn/completed" {
		return event.Source().WithTerminalWork(turnID)
	}
	return event.Source().WithWork(turnID)
}

func sameNativeCreatedAt(a, b int64) bool {
	return a > 0 && b > 0 && a-b >= -1 && a-b <= 1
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
