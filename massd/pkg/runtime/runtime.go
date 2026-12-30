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

// ErrNativeCloseInitiated identifies a close or drain error after native
// session release started so callers retain releasing state while retrying.
var ErrNativeCloseInitiated = errors.New("native close initiated")

var ErrRecoveryMaterialMissing = errors.New("session recovery material missing")

var ErrWorkUnsettled = errors.New("work unsettled")

type Config map[string]any

type Address struct {
	Namespace   string `json:"namespace"`
	SessionName string `json:"sessionName"`
}
type SessionSpec struct {
	Config              *InitialSessionConfig `json:"config,omitempty"`
	Cwd                 string                `json:"cwd"`
	SystemPrompt        string                `json:"systemPrompt,omitempty"`
	AdditionalDirs      []string              `json:"additionalDirs,omitempty"`
	Tools               *ToolOptions          `json:"tools,omitempty"`
	MCPServers          *[]MCPServer          `json:"mcpServers,omitempty"`
	DisableNativeEvents bool                  `json:"disableNativeEvents,omitempty"`
}

func ExitedRuntimeProcess(ctx context.Context, core any) agent.LocalProcess {
	owner, ok := core.(agent.LocalProcessOwner)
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

type SessionInfo struct {
	SessionID           string
	LocalCwd            string
	Capabilities        agent.Capabilities
	EffectiveTools      agent.EffectiveTools
	Source              events.Source
	InitialInputReceipt *InputReceipt
	HistoryCoverage     *agent.HistoryCoverageReport
}

type Input struct {
	Content []agent.ContentBlock   `json:"content"`
	InputID string                 `json:"inputId,omitempty"`
	Purpose agent.UserInputPurpose `json:"purpose,omitempty"`
}

func (i Input) SDK() agent.Input { return agent.Input{Content: i.Content} }

func (i Input) Validate() error { return ValidateInput(i) }

type UserInputSession interface {
	SubmitUserInput(context.Context, agent.UserSubmitRequest) (agent.UserSubmitResult, error)
}

// ConfigChange is the MASS Session configuration contract. The SDK receives
// only model and effort through an explicit conversion at the Session boundary.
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

// InjectReceipt has no work identity; evidence does not prove consumption.
type InjectReceipt struct {
	Acceptance Acceptance `json:"acceptance"`
}

type InputReceipt struct {
	InputID    string            `json:"inputId,omitempty"`
	Submission string            `json:"submission"`
	Result     agent.InputResult `json:"result"`
	Acceptance Acceptance        `json:"acceptance"`
}

type InputEvidence struct {
	Receipt    InputReceipt           `json:"receipt"`
	Purpose    agent.UserInputPurpose `json:"purpose"`
	NativeID   string                 `json:"nativeId"`
	Generation uint64                 `json:"generation"`
	Applied    bool                   `json:"applied"`
	InputHash  string                 `json:"inputHash,omitempty"`
}
type InteractionReceipt struct {
	Interaction string     `json:"interaction"`
	Evidence    Acceptance `json:"evidence"`
}
type CancelReceipt struct {
	Acceptance Acceptance `json:"acceptance"`
	Result     string     `json:"result,omitempty"`
}
type CoreFactory interface {
	New(string, Config) (Core, error)
	Validate(Config) error
	// ValidateInitialInput checks resume input before a cold Runtime starts.
	ValidateInitialInput(Input) error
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

// ValidateInitialInput checks provider restrictions before starting a cold Core.
func (r *Registry) ValidateInitialInput(kind, name string, input Input) error {
	r.mu.Lock()
	f := r.factories[kind]
	core := r.cores[name]
	r.mu.Unlock()
	if core != nil {
		return core.ValidateInitialInput(input)
	}
	if f == nil {
		return InvalidArgument("unsupported runtime type")
	}
	return f.ValidateInitialInput(input)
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

type ObservationError struct{ Cause error }

func (failure *ObservationError) Error() string { return failure.Cause.Error() }
func (failure *ObservationError) Unwrap() error { return failure.Cause }
