package agentrelay

import (
	"errors"

	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/client/codex"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func titleDispatchEvidence(err error) runtime.Acceptance {
	if err == nil {
		return runtime.Acceptance{Sent: new(true), NativeAccepted: new(true)}
	}
	if call, ok := errors.AsType[*codex.CallError](err); ok {
		if call.Method != "thread/name/set" {
			return runtime.Acceptance{}
		}
		switch call.Dispatch {
		case codex.NotSent:
			return runtime.Acceptance{Sent: new(false)}
		case codex.Responded:
			if call.ID.Valid() {
				evidence := runtime.Acceptance{Sent: new(true)}
				if _, rejected := errors.AsType[*codex.RPCError](call.Cause); rejected && agent.CodeOf(err) == agent.ErrorNativeRejected {
					evidence.NativeAccepted = new(false)
				}
				return evidence
			}
		case codex.OutcomeUnknown:
			if call.ID.Valid() && call.Written {
				return runtime.Acceptance{Sent: new(true)}
			}
		}
		return runtime.Acceptance{}
	}
	const operation = "rename_session"
	if dispatch, ok := errors.AsType[*claude.DispatchError](err); ok && dispatch.Op != operation {
		return runtime.Acceptance{}
	}
	if control, ok := errors.AsType[*claude.ControlError](err); ok && control.RequestID == "" {
		return runtime.Acceptance{}
	}
	evidence := MapAcceptance(claudeDispatchEvidence(agent.Acceptance{}, err, operation))
	if agent.CodeOf(err) == agent.ErrorUnsupported {
		evidence.NativeAccepted = nil
	}
	return evidence
}
