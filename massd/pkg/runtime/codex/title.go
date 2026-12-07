package codex

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

var _ runtime.SessionTitleDriver = (*Driver)(nil)

func (d *Driver) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	session, err := d.ordinarySession(sessionID)
	if err != nil {
		return err
	}
	setter, ok := session.native.(agent.TitleSetter)
	if !ok {
		return runtime.UnsupportedOption("session_title_unsupported", "SDK Session does not support titles")
	}
	return agentrelay.MapError(setter.SetTitle(ctx, title))
}
