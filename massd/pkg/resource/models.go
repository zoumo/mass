// Package resource contains shared persistent values, not Service operations.
package resource

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Metadata struct {
	Namespace       string            `json:"namespace"`
	Name            string            `json:"name" minLength:"1" maxLength:"253" pattern:"^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"`
	UID             string            `json:"uid" readOnly:"true"`
	CreatedAt       time.Time         `json:"createdAt" readOnly:"true"`
	Generation      uint64            `json:"generation" readOnly:"true" minimum:"1"`
	ResourceVersion string            `json:"resourceVersion" readOnly:"true"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

func (m *Metadata) UnmarshalJSON(data []byte) error {
	type metadata Metadata
	var snapshot metadata
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return err
	}
	*m = Metadata(snapshot)
	return nil
}

type RuntimeSpec struct {
	Type             string                 `json:"type"`
	Config           runtime.Config         `json:"config" nullable:"false"`
	Tools            *runtime.ToolOptions   `json:"tools,omitempty"`
	MCPServers       *[]runtime.MCPServer   `json:"mcpServers,omitempty"`
	PermissionPreset agent.PermissionPreset `json:"permissionPreset,omitempty"`
}
type RuntimeStatus struct {
	State             string              `json:"state" enum:"stopped,starting,running,stopping,unknown"`
	AppliedGeneration uint64              `json:"appliedGeneration,omitempty"`
	Capabilities      *agent.Capabilities `json:"capabilities,omitempty"`
}
type Runtime struct {
	Metadata Metadata      `json:"metadata"`
	Spec     RuntimeSpec   `json:"spec"`
	Status   RuntimeStatus `json:"status"`
}

type RuntimeModelCatalogStatus string

const (
	RuntimeModelsAvailable   RuntimeModelCatalogStatus = "available"
	RuntimeModelsUnsupported RuntimeModelCatalogStatus = "unsupported"
	RuntimeModelsUnavailable RuntimeModelCatalogStatus = "unavailable"
)

type RuntimeModelCatalog struct {
	Status RuntimeModelCatalogStatus `json:"status"`
	Models []agent.Model             `json:"models,omitzero"`
}

type SessionSpec struct {
	runtime.SessionSpec
	Archived   bool   `json:"archived"`
	RuntimeRef string `json:"runtimeRef"`
}

type ContextUsageState string

const (
	ContextUsageAvailable ContextUsageState = "available"
	ContextUsageUnknown   ContextUsageState = "unknown"
)

type ContextUsageFreshness string

const (
	ContextUsageFresh ContextUsageFreshness = "fresh"
	ContextUsageStale ContextUsageFreshness = "stale"
)

// ContextUsage is the latest context observation saved for a Session. The
// observation belongs to native context, not to this turn or cumulative usage.
type ContextUsage struct {
	State        ContextUsageState     `json:"state" enum:"available,unknown"`
	Freshness    ContextUsageFreshness `json:"freshness" enum:"fresh,stale"`
	ObservedAt   time.Time             `json:"observedAt"`
	UsedTokens   *int64                `json:"usedTokens,omitempty"`
	WindowTokens *int64                `json:"windowTokens,omitempty"`
	UsedPercent  *float64              `json:"usedPercent,omitempty"`
	Model        *string               `json:"model,omitempty"`
}

const (
	SessionReasonOwnerReleased   = "session_owner_released"
	SessionReasonRecoveryMissing = "session_recovery_missing"
)

type TokenUsage struct {
	TotalTokens      int64  `json:"totalTokens"`
	CacheReadTokens  *int64 `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens *int64 `json:"cacheWriteTokens,omitempty"`
}

type SessionStatus struct {
	HistoryLoad       *HistoryLoadStatus    `json:"historyLoad,omitempty"`
	SessionID         string                `json:"sessionId"`
	NativeID          string                `json:"nativeId"`
	State             events.SessionState   `json:"state"`
	LastWorkState     events.SessionState   `json:"lastWorkState,omitempty"`
	Reason            string                `json:"reason,omitempty"`
	AppliedGeneration uint64                `json:"appliedGeneration,omitempty"`
	RuntimeGeneration uint64                `json:"runtimeGeneration,omitempty"`
	Capabilities      *agent.Capabilities   `json:"capabilities,omitempty"`
	EffectiveTools    *agent.EffectiveTools `json:"effectiveTools,omitempty"`
	ContextUsage      *ContextUsage         `json:"contextUsage,omitempty"`
	TokenUsage        *TokenUsage           `json:"tokenUsage,omitempty"`
}

// MarshalJSON gives the SDK tool result its public wire names. The standard
// decoder reads these names into agent.EffectiveTools case-insensitively.
func (s SessionStatus) MarshalJSON() ([]byte, error) {
	type status SessionStatus
	type effectiveTools struct {
		Elicitation   bool `json:"elicitation"`
		RestrictLocal bool `json:"restrictLocal"`
	}
	wire := struct {
		status
		EffectiveTools *effectiveTools `json:"effectiveTools,omitempty"`
	}{status: status(s)}
	if s.EffectiveTools != nil {
		wire.EffectiveTools = &effectiveTools{
			Elicitation:   s.EffectiveTools.Elicitation,
			RestrictLocal: s.EffectiveTools.RestrictLocal,
		}
	}
	return json.Marshal(wire)
}

type SessionLoad struct {
	Config              *runtime.InitialSessionConfig `json:"config,omitempty"`
	Metadata            Metadata                      `json:"metadata"`
	RuntimeRef          string                        `json:"runtimeRef"`
	Cwd                 string                        `json:"cwd"`
	SessionID           string                        `json:"sessionId"`
	DisableNativeEvents bool                          `json:"disableNativeEvents,omitempty"`
	Tools               *runtime.ToolOptions          `json:"tools,omitempty"`
	MCPServers          *[]runtime.MCPServer          `json:"mcpServers,omitempty"`
}
type HistoryLoadStatus struct {
	LoadID               string                  `json:"loadId"`
	Phase                string                  `json:"phase" enum:"accepted,replaying,native_completed,completed,failed,canceled"`
	NativeVerified       bool                    `json:"nativeVerified"`
	NativeResumed        bool                    `json:"nativeResumed"`
	NativeCompleted      bool                    `json:"nativeCompleted"`
	DeliveryCompleted    bool                    `json:"deliveryCompleted"`
	CleanupCompleted     bool                    `json:"cleanupCompleted"`
	LastCommittedEventID string                  `json:"lastCommittedEventId,omitempty"`
	Error                *runtime.OperationError `json:"error,omitempty"`
}
type SessionLoadAccepted struct {
	Session Session `json:"session"`
	LoadID  string  `json:"loadId"`
}
type Session struct {
	Metadata Metadata        `json:"metadata"`
	Spec     SessionSpec     `json:"spec"`
	Status   SessionStatus   `json:"status"`
	Recovery SessionRecovery `json:"-"`
}

type SessionRecovery struct {
	ImportPending     bool                            `json:"importPending,omitempty"`
	ImportedThrough   uint64                          `json:"importedThrough,omitempty"`
	RuntimeUID        string                          `json:"runtimeUid"`
	LocalCwd          string                          `json:"localCwd,omitempty"`
	RuntimeGeneration uint64                          `json:"runtimeGeneration,omitempty"`
	Anchor            *agent.HistoryCoverageAnchor    `json:"anchor,omitempty"`
	InputJournalHead  string                          `json:"inputJournalHead,omitempty"`
	Route             uint64                          `json:"route,omitempty"`
	Previous          map[string]SessionTarget        `json:"previous,omitempty"`
	Retired           map[uint64]RetiredSessionTarget `json:"retired,omitempty"`
	HandoffHistory    HandoffHistory                  `json:"handoffHistory,omitzero"`
}

type RetiredSessionTarget struct {
	RuntimeRef       string `json:"runtimeRef"`
	RuntimeUID       string `json:"runtimeUid"`
	NativeID         string `json:"nativeId"`
	ReleaseConfirmed bool   `json:"releaseConfirmed,omitempty"`
}

type SessionTarget struct {
	ReleaseConfirmed  bool                         `json:"releaseConfirmed,omitempty"`
	RuntimeUID        string                       `json:"runtimeUid"`
	RuntimeGeneration uint64                       `json:"runtimeGeneration"`
	NativeID          string                       `json:"nativeId"`
	Spec              runtime.SessionSpec          `json:"spec"`
	Anchor            *agent.HistoryCoverageAnchor `json:"anchor,omitempty"`
	Through           uint64                       `json:"through,omitempty"`
}

type HandoffHistory struct {
	After      uint64 `json:"after"`
	Through    uint64 `json:"through"`
	EndEventID string `json:"endEventId,omitempty"`
	AttemptID  string `json:"attemptId,omitempty"`
}

type SessionHandoffTarget struct {
	RuntimeRef string `json:"runtimeRef"`
	Model      string `json:"model,omitempty"`
	Effort     string `json:"effort,omitempty"`
}

type SessionHandoff struct {
	Target         SessionHandoffTarget `json:"target"`
	WithoutHistory bool                 `json:"withoutHistory,omitempty"`
	Prompt         *runtime.Input       `json:"prompt,omitempty"`
}

const ManagedBindingAnnotation = "superagent.mass/binding-id"

// SessionCreateInput is transient operation data, not a persistent Session.
type SessionCreateInput struct {
	Metadata     Metadata       `json:"metadata"`
	Spec         SessionSpec    `json:"spec"`
	InitialInput *runtime.Input `json:"initialInput,omitempty"`
}

// SessionCreated preserves the resource response shape without persisting receipt.
type SessionCreated struct {
	Session
	InitialInputReceipt *runtime.InputReceipt   `json:"initialInputReceipt,omitempty"`
	InitialInputError   *runtime.OperationError `json:"initialInputError,omitempty"`
}

// ConfigUpdated is the persistent Session and the evidence from one setConfig call.
type ConfigUpdated struct {
	Session Session               `json:"session"`
	Receipt runtime.ConfigReceipt `json:"receipt"`
}

type CredentialBinding struct {
	ID         string `json:"id"`
	Generation int    `json:"generation"`
}

// FileName scopes the credential to one Session address and authority generation.
// Binding identifiers never become path components.
func (b CredentialBinding) FileName(namespace, name string) string {
	digest := sha256.Sum256([]byte(namespace + "\x00" + name + "\x00" + b.ID))
	return fmt.Sprintf("g%d-%x.env", b.Generation, digest)
}

type CredentialRotation struct {
	SessionUID      string            `json:"sessionUid"`
	ResourceVersion string            `json:"resourceVersion"`
	PreviousPath    string            `json:"previousPath"`
	Previous        CredentialBinding `json:"previous"`
	Next            CredentialBinding `json:"next"`
}

type SessionResume struct {
	CredentialRotation *CredentialRotation `json:"credentialRotation,omitempty"`
	// SystemPrompt overrides the saved additional instructions for this attachment.
	SystemPrompt *string        `json:"systemPrompt,omitempty"`
	Prompt       *runtime.Input `json:"prompt,omitempty"`
}

type CredentialRotationV7 struct {
	ResourceVersion string            `json:"resourceVersion"`
	PreviousPath    string            `json:"previousPath"`
	Previous        CredentialBinding `json:"previous"`
	Next            CredentialBinding `json:"next"`
}

type SessionResumeV7 struct {
	SystemPrompt       *string               `json:"systemPrompt,omitempty"`
	CredentialRotation *CredentialRotationV7 `json:"credentialRotation,omitempty"`
}

type SessionWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

const (
	SessionWarningHistoryUnavailable       = "history_unavailable"
	SessionWarningSourceCleanupUnconfirmed = "source_cleanup_unconfirmed"
)

// SessionTransition is the resume or handoff outcome, not a durable resource.
type SessionTransition struct {
	Session       `json:"session"`
	PromptReceipt *runtime.InputReceipt   `json:"promptReceipt,omitempty"`
	PromptError   *runtime.OperationError `json:"promptError,omitempty"`
	Warnings      []SessionWarning        `json:"warnings,omitempty"`
}

// MarshalJSON omits unknown fields on partial receipts. A definite
// not_applied receipt retains the SDK's required empty submission.
func (r SessionTransition) MarshalJSON() ([]byte, error) {
	type response SessionTransition
	return json.Marshal(struct {
		response
		Receipt any `json:"promptReceipt,omitempty"`
	}{response(r), initialInputReceiptJSON(r.PromptReceipt)})
}

func initialInputReceiptJSON(receipt *runtime.InputReceipt) any {
	if receipt == nil {
		return nil
	}
	if receipt.Result != "" {
		return receipt
	}
	return struct {
		InputID    string             `json:"inputId,omitempty"`
		Submission string             `json:"submission,omitempty"`
		Acceptance runtime.Acceptance `json:"acceptance"`
	}{receipt.InputID, receipt.Submission, receipt.Acceptance}
}

func InitialInputError(operation string, receipt *runtime.InputReceipt) *runtime.OperationError {
	if receipt != nil {
		switch receipt.Result {
		case agent.InputNotApplied:
			return &runtime.OperationError{Code: "conflict", Reason: "input_not_applied", Message: "Initial input was not applied"}
		case agent.InputApplied:
			if receipt.Submission != "" && (receipt.Acceptance.Sent == nil || *receipt.Acceptance.Sent) {
				return nil
			}
		}
	}
	return &runtime.OperationError{Code: "outcome_unknown", Reason: operation + "_input_unverified", Message: "Initial input result unconfirmed; inspect the event stream before sending again"}
}

type SessionRef struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	NativeID  string `json:"-"`
}

// SessionClosePrecondition fences close to the Session snapshot a caller
// inspected. An omitted precondition preserves the ordinary close contract.
type SessionClosePrecondition struct {
	ResourceVersion string `json:"resourceVersion" minLength:"1"`
}

type SessionPromptPrecondition struct {
	Namespace  string
	Name       string
	RuntimeRef string
	NativeID   string
}

type RuntimeQuery struct {
	Type  string `json:"type,omitempty"`
	State string `json:"state,omitempty"`
}

type PageRequest struct {
	After string `json:"after,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

type RuntimePage struct {
	Items []Runtime `json:"items"`
	Next  string    `json:"next,omitempty"`
}

// SessionArchiveFilter selects Sessions by archive visibility.
// An omitted filter means exclude at Service and all at MetaStore.
type SessionArchiveFilter string

const (
	SessionArchiveExclude SessionArchiveFilter = "exclude"
	SessionArchiveOnly    SessionArchiveFilter = "only"
	SessionArchiveAll     SessionArchiveFilter = "all"
)

func ValidateSessionArchiveFilter(filter SessionArchiveFilter) error {
	switch filter {
	case "", SessionArchiveExclude, SessionArchiveOnly, SessionArchiveAll:
		return nil
	default:
		return runtime.InvalidArgument("invalid Session archive filter")
	}
}

type SessionQuery struct {
	Namespace     string               `json:"namespace,omitempty"`
	RuntimeRef    string               `json:"runtimeRef,omitempty"`
	State         events.SessionState  `json:"state,omitempty"`
	SessionID     string               `json:"sessionId,omitempty"`
	Archive       SessionArchiveFilter `json:"archive,omitempty"`
	After         string               `json:"after,omitempty"`
	Limit         int                  `json:"limit,omitempty"`
	PublishedOnly bool                 `json:"-"`
}
type SessionPage struct {
	Items []Session `json:"items"`
	Next  string    `json:"next,omitempty"`
}

// ValidateSessionState accepts only current public Session states. Empty is a
// query wildcard.
func ValidateSessionState(state events.SessionState) error {
	switch state {
	case "", "offline", "opening", "idle", "running", "requires_action", "closing", "unknown":
		return nil
	default:
		return runtime.InvalidArgument("invalid session state")
	}
}

// ValidateLastWorkState accepts only omitted or active work states recorded
// before a Session went offline or unconfirmed.
func ValidateLastWorkState(state events.SessionState) error {
	switch state {
	case "", events.Running, events.RequiresAction:
		return nil
	default:
		return runtime.InvalidArgument("invalid session lastWorkState")
	}
}

// ValidateSessionID preserves opaque native identity, including whitespace and
// embedded separators, while rejecting empty, non-UTF-8 and dot-segment IDs.
func ValidateSessionID(id string) error {
	if id == "" || id == "." || id == ".." || !utf8.ValidString(id) {
		return &runtime.OperationError{Code: "invalid_argument", Reason: "invalid_session_id", Message: "Invalid session ID"}
	}
	return nil
}
