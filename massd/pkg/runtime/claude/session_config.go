package claude

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

var _ runtime.SessionConfigDriver = (*Driver)(nil)

func (d *Driver) SetSessionConfig(ctx context.Context, id string, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	receipt := runtime.ConfigReceipt{Change: change, Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}, Persistence: runtime.ConfigPersistenceNotAttempted}
	if err := runtime.ValidateConfigChange(change); err != nil {
		return receipt, agentrelay.MapConfigError(receipt, err)
	}
	if change.ID == runtime.ConfigTitle {
		return receipt, runtime.UnsupportedOption("session_config_unsupported", "SDK Session configuration does not accept titles")
	}
	s, err := d.get(id)
	if err != nil {
		return receipt, err
	}
	s.mu.Lock()
	unavailable := s.closing || s.err != nil
	s.mu.Unlock()
	if unavailable {
		return receipt, runtime.FailedPrecondition("session unavailable")
	}
	controller, ok := s.native.(agent.ConfigController)
	if !ok {
		return receipt, runtime.UnsupportedOption("session_config_unsupported", "SDK Session does not support configuration")
	}
	// Capture the SDK Session once. A later resume must not receive this call.
	native, err := controller.SetConfig(ctx, change.SDK())
	receipt.Acceptance = agentrelay.MapAcceptance(native.Acceptance)
	return receipt, agentrelay.MapConfigError(receipt, err)
}
