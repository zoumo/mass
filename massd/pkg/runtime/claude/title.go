package claude

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

var _ runtime.SessionTitleDriver = (*Driver)(nil)

func (d *Driver) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	session, err := d.get(sessionID)
	if err != nil {
		return err
	}
	session.mu.Lock()
	unavailable := session.closing || session.err != nil
	setter, ok := session.native.(agent.TitleSetter)
	session.mu.Unlock()
	if unavailable {
		return runtime.FailedPrecondition("session unavailable")
	}
	if !ok {
		return runtime.UnsupportedOption("session_title_unsupported", "SDK Session does not support titles")
	}
	return agentrelay.MapError(setter.SetTitle(ctx, title))
}
