// Package runtime owns execution values and Core and Session contracts.
// It has no dependency on persistent resources, Store, or Service.
package runtime

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

var ErrResourcesReleased = errors.New("owned resources released")

var ErrRecoveryMaterialMissing = errors.New("session recovery material missing")

var ErrWorkUnsettled = errors.New("work unsettled")

type Config map[string]any

type Address struct {
	Namespace   string `json:"namespace"`
	SessionName string `json:"sessionName"`
}
type SessionSpec struct {
	Config         *InitialSessionConfig `json:"config,omitempty"`
	Cwd            string                `json:"cwd"`
	SystemPrompt   string                `json:"systemPrompt,omitempty"`
	AdditionalDirs []string              `json:"additionalDirs,omitempty"`
	Tools          *ToolOptions          `json:"tools,omitempty"`
	MCPServers     *[]MCPServer          `json:"mcpServers,omitempty"`
}

// SessionObservation reports termination of the sole SDK event relay.
// This lifecycle signal never carries or synthesizes agent events.
type SessionObservation interface {
	Done() <-chan struct{}
	Err() error
}

type SessionProcessLifecycle interface {
	WaitSessionExit(context.Context, string, events.Source) (unexpected bool, err error)
	ReleaseExitedSession(context.Context, string, events.Source) (exited bool, err error)
}

// HistoryLoadProcessLifecycle retains exit evidence when load cleanup releases
// the original process binding, including when cleanup is still incomplete.
type HistoryLoadProcessLifecycle interface {
	CancelHistoryLoadWithExit(context.Context, string, string) (exited bool, err error)
}

func ExitedRuntimeProcess(ctx context.Context, driver any) agent.LocalProcess {
	owner, ok := driver.(agent.LocalProcessOwner)
	if !ok {
		return nil
	}
	process, ok := owner.LocalProcess()
	if ok && ProcessExitedUnexpectedly(ctx, process) {
		return process
	}
	return nil
}

// ProcessExitedUnexpectedly checks for a retained exit result without waiting.
func ProcessExitedUnexpectedly(ctx context.Context, process agent.LocalProcess) bool {
	probe, cancel := context.WithCancel(ctx)
	cancel()
	exit, err := process.WaitExit(probe)
	return err == nil && !exit.Expected
}

func CloseBoundSession(ctx context.Context, driver Driver, id string, source events.Source) error {
	_, err := CloseBoundSessionWithExit(ctx, driver, id, source)
	return err
}

// CloseBoundSessionWithExit reports unexpected exit evidence even when release fails.
func CloseBoundSessionWithExit(ctx context.Context, driver Driver, id string, source events.Source) (exited bool, err error) {
	exited, _, err = CloseBoundSessionWithDelivery(ctx, driver, id, source)
	return exited, err
}

// CloseBoundSessionWithDelivery can return the closed connection's source when
// its accepted tail has been routed, not necessarily persisted or published.
// An empty source leaves the original delivery owner in place.
func CloseBoundSessionWithDelivery(ctx context.Context, driver Driver, id string, source events.Source) (bool, events.Source, error) {
	process, supported := driver.(SessionProcessLifecycle)
	if supported {
		if exited, err := process.ReleaseExitedSession(ctx, id, source); exited {
			return true, events.Source{}, err
		}
	}
	var delivery events.Source
	var closeErr error
	if closer, ok := driver.(interface {
		CloseSessionWithDelivery(context.Context, string) (events.Source, error)
	}); ok {
		delivery, closeErr = closer.CloseSessionWithDelivery(ctx, id)
	} else {
		closeErr = driver.CloseSession(ctx, id)
	}
	if closeErr != nil && supported {
		if exited, err := process.ReleaseExitedSession(ctx, id, source); exited {
			return true, events.Source{}, err
		}
	}
	if closeErr != nil || !source.SameRun(delivery) {
		delivery = events.Source{}
	}
	return false, delivery, closeErr
}

// TurnReconciler optionally reads native terminal evidence for the work
// associated with a failed Session observation. An empty ID is inconclusive.
type TurnReconciler interface {
	ReconcileTurn(context.Context, string, events.Source) (TurnReconciliation, error)
}

type TurnReconciliation struct {
	TurnID string
	Status string
	Latest bool // the bound Turn was the newest in the native Thread
}

type DriverSession = SessionInfo

type SessionInfo struct {
	Observation         SessionObservation
	SessionID           string
	Capabilities        agent.Capabilities
	EffectiveTools      agent.EffectiveTools
	Source              events.Source
	InitialInputReceipt *InputReceipt
}

type Input = agent.Input

// ConfigChange is the MASS Session configuration contract. The SDK receives
// only model and effort through an explicit conversion at the Driver seam.
type ConfigChange struct {
	ID    agent.ConfigID `json:"id"`
	Value string         `json:"value"`
}

func (c ConfigChange) SDK() agent.ConfigChange {
	return agent.ConfigChange{ID: c.ID, Value: c.Value}
}

// ConfigTitle is a MASS Session title change, not an SDK configuration ID.
const ConfigTitle = agent.ConfigID("title")

// ValidateConfigChange extends SDK validation with the MASS title ID.
func ValidateConfigChange(change ConfigChange) error {
	if change.ID != ConfigTitle {
		return change.SDK().Validate()
	}
	if change.Value == "" || strings.ContainsRune(change.Value, 0) || !utf8.ValidString(change.Value) {
		return InvalidArgument("Session title must be nonempty, valid UTF-8 and must not contain NUL")
	}
	return nil
}

type ConfigPersistence string

const (
	ConfigPersistenceCommitted    ConfigPersistence = "committed"
	ConfigPersistenceUnchanged    ConfigPersistence = "unchanged"
	ConfigPersistenceNotAttempted ConfigPersistence = "not_attempted"
	ConfigPersistenceFailed       ConfigPersistence = "failed"
	ConfigPersistenceUnknown      ConfigPersistence = "unknown"
)

// ConfigReceipt reports native acceptance and durable persistence separately.
type ConfigReceipt struct {
	Change      ConfigChange      `json:"change"`
	Acceptance  Acceptance        `json:"acceptance"`
	Persistence ConfigPersistence `json:"persistence"`
	Skipped     string            `json:"skipped,omitempty"`
}

type SessionTitleDriver interface {
	SetSessionTitle(ctx context.Context, sessionID, title string) error
}

// SessionConfigDriver is optional; custom Drivers need not implement it.
type SessionConfigDriver interface {
	SetSessionConfig(context.Context, string, ConfigChange) (ConfigReceipt, error)
}

// PendingInteractionDriver optionally reads the live requests for one run.
// The bool reports capability, and a replaced run has no candidates.
type PendingInteractionDriver interface {
	PendingInteractions(sessionID string, source events.Source) ([]events.SessionEvent, bool, error)
}

// Acceptance is the MASS JSON contract for native acceptance evidence.
type Acceptance struct {
	Sent           *bool `json:"sent,omitempty"`
	NativeAccepted *bool `json:"nativeAccepted,omitempty"`
	NativeRecorded *bool `json:"nativeRecorded,omitempty"`
}

func Bool(value bool) *bool {
	v := value
	return &v
}

// InjectDriver is optional and never falls back to SendPrompt.
type InjectDriver interface {
	Inject(context.Context, string, Input) (InjectReceipt, error)
}

// InjectReceipt has no work identity; evidence does not prove consumption.
type InjectReceipt struct {
	Acceptance Acceptance `json:"acceptance"`
}

type InputReceipt struct {
	Submission string            `json:"submission"`
	Result     agent.InputResult `json:"result"`
	Acceptance Acceptance        `json:"acceptance"`
	Work       string            `json:"-"` // Adapter-proven association with events.Source.Work.
}
type InteractionReceipt struct {
	Interaction string     `json:"interaction"`
	Evidence    Acceptance `json:"evidence"`
}
type CancelReceipt struct {
	Acceptance Acceptance `json:"acceptance"`
	Target     string     `json:"target,omitempty"`
	Result     string     `json:"result,omitempty"`
}
type Driver interface {
	Events() (events.Stream, error)
	Start(context.Context) (agent.Capabilities, error)
	OpenSession(context.Context, Address, SessionSpec) (DriverSession, error)
	ResumeSession(context.Context, string, Address, SessionSpec) (DriverSession, error)
	LoadSession(context.Context, string, Address, SessionSpec, string) error
	CancelHistoryLoad(context.Context, string, string) error
	SendPrompt(context.Context, string, Input) (InputReceipt, error)
	Cancel(context.Context, string) (CancelReceipt, error)
	AnswerInteraction(context.Context, string, string, any) (Acceptance, error)
	CloseSession(context.Context, string) error
	Stop(context.Context) error
}

// CreationDriver supports caller-explicit input while native identity is pending.
// Initial input is an operation, never part of SessionSpec or recovery material.
type CreationDriver interface {
	ValidateInitialInput(Input) error
	OpenSessionWithInput(context.Context, Address, SessionSpec, Input) (DriverSession, error)
}

// ResumptionDriver accepts one new transient input under the original restore
// owner. Saved targeting is validated before dispatch; success requires observed
// native identity, even when the provider needs input before its init event.
type ResumptionDriver interface {
	ValidateInitialInput(Input) error
	ResumeSessionWithInput(context.Context, string, Address, SessionSpec, Input) (DriverSession, error)
}

// PromptOverrideResumptionDriver handles an explicitly supplied resume prompt.
// SessionSpec contains the effective prompt, which can be empty. A non-nil
// input is submitted under the same rules as ResumptionDriver.
type PromptOverrideResumptionDriver interface {
	ResumeSessionWithPromptOverride(context.Context, string, Address, SessionSpec, *Input) (DriverSession, error)
}

type CoreFactory interface {
	New(string, Config) (Core, error)
	Validate(Config) error
}

// Registry manages only type factories and unstarted/current Core mappings.
type Registry struct {
	mu        sync.Mutex
	factories map[string]CoreFactory
	cores     map[string]Core
}

func NewCoreRegistry(factories map[string]CoreFactory) *Registry {
	copied := map[string]CoreFactory{}
	maps.Copy(copied, factories)
	return &Registry{factories: copied, cores: map[string]Core{}}
}

func (r *Registry) ValidateConfig(kind string, c Config) error {
	r.mu.Lock()
	f := r.factories[kind]
	r.mu.Unlock()
	if f == nil {
		return InvalidArgument("unsupported runtime type")
	}
	if err := f.Validate(c); err != nil {
		return errors.Join(ErrInvalidArgument, err)
	}
	return nil
}

func (r *Registry) Create(kind, name string, c Config) (Core, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cores[name] != nil {
		return nil, errors.New("core already registered")
	}
	f := r.factories[kind]
	if f == nil {
		return nil, errors.New("unsupported runtime type")
	}
	if err := f.Validate(c); err != nil {
		return nil, errors.Join(ErrResourcesReleased, ErrInvalidArgument, err)
	}
	d, err := f.New(name, c)
	if err == nil {
		r.cores[name] = d
	}
	return d, err
}

func (r *Registry) Remove(name string) { r.mu.Lock(); defer r.mu.Unlock(); delete(r.cores, name) }
