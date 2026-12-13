package runtime

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

type Core interface {
	Start(context.Context) (agent.Capabilities, error)
	ValidateInitialInput(Input, bool) error
	NewSession(Address) Session
	Wait(context.Context) error
	Stop(context.Context) error
}

type OpenRequest struct {
	Spec           SessionSpec
	ResumeID       string
	LoadID         string
	InitialInput   *Input
	OverridePrompt bool
}

type Session interface {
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
