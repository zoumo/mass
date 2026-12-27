// Package session owns Core session bindings and their lifecycle records.
package session

import (
	"regexp"
	"strings"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type ExecutionProfile struct {
	RuntimeRef          string `mapstructure:"runtimeRef" json:"runtimeRef"`
	Model               string `mapstructure:"model" json:"model"`
	Effort              string `mapstructure:"effort" json:"effort,omitempty"`
	DisableNativeEvents bool   `mapstructure:"disableNativeEvents" json:"disableNativeEvents,omitempty" doc:"Disable live native events for new Sessions using this profile."`
}

type TemplateSnapshot struct {
	Name    string           `json:"name"`
	Version string           `json:"version"`
	Profile ExecutionProfile `json:"profile"`
}

type BindingConfig struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type BindingConfigChange struct {
	ID               string         `json:"id"`
	Status           string         `json:"status" enum:"outcome_unknown"`
	Field            agent.ConfigID `json:"field" enum:"model,effort"`
	Value            string         `json:"value"`
	ExpectedRevision int            `json:"expectedConfigRevision"`
	SessionUID       string         `json:"sessionUid"`
	NextCheckAt      string         `json:"nextCheckAt" hidden:"true"`
}

func (p ExecutionProfile) BindingConfig() BindingConfig {
	return BindingConfig{Model: p.Model, Effort: p.Effort}
}

func (c BindingConfig) SessionConfig() *runtime.InitialSessionConfig {
	return &runtime.InitialSessionConfig{Model: c.Model, Effort: c.Effort, PermissionPreset: agent.PermissionPresetFullAccess}
}

var runtimeNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func (p ExecutionProfile) Validate(field string) error {
	if len(p.RuntimeRef) > 253 || !runtimeNamePattern.MatchString(p.RuntimeRef) {
		return model.Problem("invalid_argument", field+".runtimeRef must be a valid Runtime name")
	}
	if p.Model != "" && (strings.TrimSpace(p.Model) == "" || (agent.SessionConfig{Model: p.Model}).Validate() != nil) {
		return model.Problem("invalid_argument", field+".model must be a nonblank model name")
	}
	if (agent.SessionConfig{Effort: p.Effort}).Validate() != nil {
		return model.Problem("invalid_argument", field+".effort contains an invalid value")
	}
	return nil
}

type BindingClose struct {
	At              string `json:"at"`
	ResourceVersion string `json:"resourceVersion"`
	Method          string `json:"method"`
	Reusable        bool   `json:"reusable"`
}

type BindingArchive struct {
	OperationID      string `json:"operationId"`
	ExpectedRevision int    `json:"expectedRevision"`
	NextAttemptAt    string `json:"nextAttemptAt"`
	LastError        string `json:"lastError,omitempty"`
}

type StopObservation struct {
	EventID    string `json:"eventId"`
	At         string `json:"at"`
	State      string `json:"state"`
	StopReason string `json:"stopReason,omitempty"`
}

type StopRequest struct {
	Status         string                 `json:"status"`
	RequestedAt    string                 `json:"requestedAt"`
	DispatchedAt   string                 `json:"dispatchedAt,omitempty"`
	ObservedAt     string                 `json:"observedAt,omitempty"`
	Receipt        *runtime.CancelReceipt `json:"receipt,omitempty"`
	ErrorCode      string                 `json:"errorCode,omitempty"`
	SessionState   string                 `json:"sessionState,omitempty"`
	Observation    *StopObservation       `json:"observation,omitempty"`
	ObservationGap string                 `json:"observationGap,omitempty"`
}

type RecoveryRequest struct {
	OperationID             string            `json:"operationId"`
	SessionBindingID        string            `json:"sessionBindingId"`
	Mode                    string            `json:"mode"`
	Reconciliation          string            `json:"reconciliation"`
	AcceptPossibleDuplicate bool              `json:"acceptPossibleDuplicate"`
	StopRuntime             bool              `json:"stopRuntime,omitempty"`
	Replacement             ReplacementTarget `json:"replacement,omitzero" hidden:"true"`
}

type ReplacementTarget struct {
	ExpectedConfigRevision int           `json:"expectedConfigRevision"`
	RuntimeRef             string        `json:"runtimeRef,omitempty"`
	Config                 BindingConfig `json:"config"`
	ConfigSpecified        bool          `json:"configSpecified"`
}

type ResumeDiagnostic struct {
	Classification string `json:"classification"`
	Code           string `json:"code,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type RuntimeBindingRelease struct {
	SessionBindingID string       `json:"sessionBindingId"`
	SessionID        string       `json:"sessionId"`
	SessionUID       string       `json:"sessionUid"`
	Close            BindingClose `json:"close"`
}

type Recovery struct {
	RecoveryRequest
	ObservedConfig              *BindingConfig          `json:"-"`
	TargetRevision              int                     `json:"targetRevision,omitempty" hidden:"true"`
	ResumeStartedAt             string                  `json:"resumeStartedAt,omitempty"`
	ResumeRequired              bool                    `json:"resumeRequired,omitempty" hidden:"true"`
	Resume                      *ResumeDiagnostic       `json:"resume,omitempty"`
	MissingMaterialGeneration   uint64                  `json:"missingMaterialGeneration,omitempty" hidden:"true"`
	CloseExpectedVersion        string                  `json:"closeExpectedVersion,omitempty"`
	CloseGeneration             uint64                  `json:"closeGeneration,omitempty"`
	ID                          string                  `json:"id"`
	CreatedAt                   string                  `json:"createdAt"`
	CompletedAt                 string                  `json:"completedAt,omitempty"`
	Status                      string                  `json:"status"`
	LastError                   string                  `json:"lastError,omitempty"`
	SessionID                   string                  `json:"sessionId,omitempty"`
	SessionUID                  string                  `json:"sessionUid,omitempty"`
	ClosedResource              string                  `json:"closedResourceVersion,omitempty"`
	ResumedResource             string                  `json:"resumedResourceVersion,omitempty"`
	ReplacementSessionBindingID string                  `json:"replacementSessionBindingId,omitempty"`
	ReplacementGeneration       int                     `json:"replacementGeneration,omitempty"`
	ReplacementName             string                  `json:"replacementName,omitempty"`
	Close                       *BindingClose           `json:"close,omitempty"`
	RelatedReleases             []RuntimeBindingRelease `json:"relatedReleases,omitempty"`
}

type SessionBinding struct {
	ID                       string          `json:"id"`
	Role                     string          `json:"role"`
	OwnerID                  string          `json:"ownerId"`
	Generation               int             `json:"generation"`
	Workspace                string          `json:"workspace"`
	Namespace                string          `json:"namespace"`
	Name                     string          `json:"name"`
	RuntimeRef               string          `json:"runtimeRef"`
	Config                   BindingConfig   `json:"config"`
	ConfigRevision           int             `json:"configRevision"`
	CreationDigest           string          `json:"creationDigest,omitempty" hidden:"true"`
	IdentityDigest           string          `json:"identityDigest,omitempty" hidden:"true"`
	RuntimeType              string          `json:"runtimeType,omitempty"`
	RuntimeUID               string          `json:"runtimeUid,omitempty"`
	RuntimeVersion           string          `json:"runtimeResourceVersion,omitempty"`
	RuntimeGeneration        uint64          `json:"runtimeGeneration,omitempty" hidden:"true"`
	PreviousOwnerUnknown     bool            `json:"previousOwnerUnknown,omitempty"`
	State                    string          `json:"state"`
	CreatedAt                string          `json:"createdAt"`
	SessionID                string          `json:"sessionId,omitempty"`
	SessionUID               string          `json:"sessionUid,omitempty"`
	LastError                string          `json:"lastError,omitempty"`
	NextAttemptAt            string          `json:"nextAttemptAt,omitempty"`
	IssueID                  string          `json:"issueId,omitempty"`
	TicketID                 string          `json:"ticketId,omitempty"`
	PreparationStarted       bool            `json:"preparationStarted"`
	CreationRejected         bool            `json:"creationRejected,omitempty" hidden:"true"`
	HandoffPending           bool            `json:"handoffPending,omitempty"`
	ReplacementStarted       bool            `json:"replacementStarted,omitempty" hidden:"true"`
	RetiredReason            string          `json:"retiredReason,omitempty"`
	PreviousSessionBindingID string          `json:"previousSessionBindingId,omitempty"`
	Close                    *BindingClose   `json:"close,omitempty"`
	Stop                     *StopRequest    `json:"stop,omitempty"`
	Recovery                 *Recovery       `json:"recovery,omitempty"`
	Archive                  *BindingArchive `json:"archive,omitempty"`
	StartEventID             string          `json:"startEventId,omitempty"`
	RetiredAt                string          `json:"retiredAt,omitempty"`
	ReminderEventID          string          `json:"reminderEventId,omitempty"`

	ConfigChange     *BindingConfigChange `json:"configChange,omitempty"`
	TemplateSnapshot *TemplateSnapshot    `json:"templateSnapshot,omitempty" hidden:"true"`
}

func (b SessionBinding) MayHaveSession() bool {
	return b.SessionUID != "" || b.PreparationStarted && !b.CreationRejected
}

func (b SessionBinding) EventRecipientID() string {
	if b.Role == "router" {
		return "router"
	}
	return b.OwnerID
}

func (b SessionBinding) AwaitingArchivedInput() bool {
	return b.State == "pending" && b.LastError == "session_archived" && !b.HandoffPending
}

type WatchdogDelivery struct {
	TicketID string    `json:"ticketId"`
	IssueID  string    `json:"issueId"`
	EventID  string    `json:"eventId"`
	SentAt   time.Time `json:"sentAt"`
}

type WatchdogResult struct {
	ObservedAt         time.Time `json:"observedAt"`
	Status             string    `json:"status" enum:"finding,no_finding,incomplete"`
	Reason             string    `json:"reason"`
	ReleaseUnconfirmed bool      `json:"releaseUnconfirmed,omitempty"`
	*WatchdogDelivery
	Judgment       string `json:"judgment,omitempty"`
	Recommendation string `json:"recommendation,omitempty"`
}
