package runtime

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

type Core interface {
	Start(context.Context) (agent.Capabilities, error)
	ValidateInitialInput(Input) error
	NewSession(Address) Session
	Wait(context.Context) error
	Stop(context.Context) error
}

// SessionArchiver operates on stored sessions without opening a binding.
type SessionArchiver interface {
	SetSessionArchived(context.Context, string, bool) error
}

type ArchiveInterrupter interface {
	InterruptForArchive(context.Context)
}

type OpenRequest struct {
	Spec             SessionSpec
	ResumeID         string
	LoadID           string
	InitialInput     *Input
	OverridePrompt   bool
	RecoverHistory   bool
	HistoryAnchor    *agent.HistoryCoverageAnchor
	ExpectedLocalCwd string
	RequireLocalCwd  bool
}

type Session interface {
	// Status returns the current attachment snapshot without native I/O.
	Status() agent.SessionStatus
	Events() events.Stream
	Open(context.Context, OpenRequest) (SessionInfo, error)
	Wait(context.Context) error
	Close(context.Context) error
	CancelHistoryLoad(context.Context) error
	SendPrompt(context.Context, Input) (InputReceipt, error)
	Inject(context.Context, Input) (InjectReceipt, error)
	Cancel(context.Context) (CancelReceipt, error)
	AnswerInteraction(context.Context, string, any) (Acceptance, error)
	PendingInteractions() ([]events.SessionEvent, bool, error)
	SetConfig(context.Context, ConfigChange) (ConfigReceipt, error)
	SetTitle(context.Context, string) error
}
