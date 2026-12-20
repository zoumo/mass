// Package ticket owns Ticket records, mutation requests, replies, references,
// and the binding facts needed to coordinate Ticket Sessions.
package ticket

import (
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type ExecutionProfile struct {
	RuntimeRef          string `json:"runtimeRef"`
	Model               string `json:"model"`
	Effort              string `json:"effort,omitempty"`
	DisableNativeEvents bool   `json:"disableNativeEvents,omitempty"`
}

type Ticket struct {
	ID                      string                   `json:"id"`
	IssueID                 string                   `json:"issueId"`
	Title                   string                   `json:"title"`
	Workspace               string                   `json:"workspace"`
	Template                string                   `json:"template"`
	ExecutionProfile        ExecutionProfile         `json:"executionProfile"`
	StatusContent           *model.StructuredContent `json:"statusContent,omitempty"`
	Status                  string                   `json:"status"`
	Revision                int                      `json:"revision"`
	CurrentSessionBindingID string                   `json:"currentSessionBindingId,omitempty"`
	CreatedAt               string                   `json:"createdAt"`
	UpdatedAt               string                   `json:"updatedAt"`
}

func (t Ticket) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": t.ID, "title": t.Title, "revision": t.Revision, "status": t.Status})
}

const (
	TicketSessionStartedKind = "ticket_session_started"
	TicketSessionUpdateKind  = "ticket_session_update"
	TicketReplyKind          = "ticket_reply"
	UncertainReplyKind       = "ticket_execution_unconfirmed"
	ReplyReminderKind        = "reply_reminder"
	ContextSupplementKind    = "context_supplement"
)

type EventReference struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Inline bool   `json:"inline,omitempty" hidden:"true"`
}

type CreateTicketRequest struct {
	OperationID string                   `json:"operationId"`
	Title       string                   `json:"title"`
	Workspace   string                   `json:"workspace,omitempty"`
	Template    string                   `json:"template"`
	Content     *model.StructuredContent `json:"content,omitempty"`
	Refs        []EventReference         `json:"refs,omitempty"`
}

type TicketRequest struct {
	OperationID      string                   `json:"operationId"`
	TicketID         string                   `json:"ticketId"`
	ExpectedRevision int                      `json:"expectedRevision"`
	Content          *model.StructuredContent `json:"content,omitempty"`
	Refs             []EventReference         `json:"refs,omitempty"`
}

type ReplyIssueRequest struct {
	OperationID string                  `json:"operationId,omitempty"`
	Content     model.StructuredContent `json:"content"`
	Refs        []EventReference        `json:"refs,omitempty"`
}

type ReplyReceipt struct {
	EventID string `json:"event_id"`
}

type WorkReceipt struct {
	Ticket              Ticket   `json:"ticket"`
	SessionBinding      *Binding `json:"sessionBinding,omitempty"`
	NotificationEventID string   `json:"notificationEventId,omitempty"`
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
	OperationID             string `json:"operationId"`
	SessionBindingID        string `json:"sessionBindingId"`
	Mode                    string `json:"mode"`
	Reconciliation          string `json:"reconciliation"`
	AcceptPossibleDuplicate bool   `json:"acceptPossibleDuplicate"`
	StopRuntime             bool   `json:"stopRuntime,omitempty"`
}

type Recovery struct {
	RecoveryRequest
	ResumeStartedAt             string                  `json:"resumeStartedAt,omitempty"`
	ID                          string                  `json:"id"`
	CreatedAt                   string                  `json:"createdAt"`
	CompletedAt                 string                  `json:"completedAt,omitempty"`
	Status                      string                  `json:"status"`
	LastError                   string                  `json:"lastError,omitempty"`
	SessionID                   string                  `json:"sessionId,omitempty"`
	SessionUID                  string                  `json:"sessionUid,omitempty"`
	ReplacementSessionBindingID string                  `json:"replacementSessionBindingId,omitempty"`
	ReplacementGeneration       int                     `json:"replacementGeneration,omitempty"`
	ReplacementName             string                  `json:"replacementName,omitempty"`
	Resume                      *ResumeDiagnostic       `json:"resume,omitempty"`
	CloseExpectedVersion        string                  `json:"closeExpectedVersion,omitempty"`
	CloseGeneration             uint64                  `json:"closeGeneration,omitempty"`
	ClosedResource              string                  `json:"closedResourceVersion,omitempty"`
	ResumedResource             string                  `json:"resumedResourceVersion,omitempty"`
	Close                       *BindingClose           `json:"close,omitempty"`
	RelatedReleases             []RuntimeBindingRelease `json:"relatedReleases,omitempty"`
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

// Binding is the Ticket-facing session contract. Session owns the complete
// lifecycle object and supplies conversions at the composition boundary.
type Binding struct {
	ID         string `json:"id"`
	Role       string `json:"role"`
	OwnerID    string `json:"ownerId"`
	Generation int    `json:"generation"`
	Workspace  string `json:"workspace"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	ExecutionProfile
	RuntimeType              string          `json:"runtimeType,omitempty"`
	RuntimeUID               string          `json:"runtimeUid,omitempty"`
	RuntimeVersion           string          `json:"runtimeResourceVersion,omitempty"`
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
	HandoffPending           bool            `json:"handoffPending,omitempty"`
	RetiredAt                string          `json:"retiredAt,omitempty"`
	ReminderEventID          string          `json:"reminderEventId,omitempty"`
	PreviousSessionBindingID string          `json:"previousSessionBindingId,omitempty"`
	StartEventID             string          `json:"startEventId,omitempty"`
	RetiredReason            string          `json:"retiredReason,omitempty"`
	Stop                     *StopRequest    `json:"stop,omitempty"`
	Recovery                 *Recovery       `json:"recovery,omitempty"`
	Close                    *BindingClose   `json:"close,omitempty"`
	Archive                  *BindingArchive `json:"archive,omitempty"`
}
