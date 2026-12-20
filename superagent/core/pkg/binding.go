package core

type SessionBinding struct {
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
	RetiredReason            string          `json:"retiredReason,omitempty"`
	PreviousSessionBindingID string          `json:"previousSessionBindingId,omitempty"`
	Close                    *BindingClose   `json:"close,omitempty"`
	Stop                     *StopRequest    `json:"stop,omitempty"`
	Recovery                 *Recovery       `json:"recovery,omitempty"`
	Archive                  *BindingArchive `json:"archive,omitempty"`
	StartEventID             string          `json:"startEventId,omitempty"`

	RetiredAt       string `json:"retiredAt,omitempty"`
	ReminderEventID string `json:"reminderEventId,omitempty"`
}

func (b SessionBinding) eventRecipientID() string {
	if b.Role == "router" {
		return "router"
	}
	return b.OwnerID
}
