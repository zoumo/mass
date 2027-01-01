package agentrelay

import (
	"errors"

	"github.com/zoumo/agent-sdk-go/agent"
	codexagent "github.com/zoumo/agent-sdk-go/agent/codex"
	"github.com/zoumo/agent-sdk-go/client/claude"
)

func claudeDispatchEvidence(evidence agent.Acceptance, err error, operation string) agent.Acceptance {
	if evidence.Sent != nil && !*evidence.Sent {
		return evidence
	}
	dispatch, scoped := errors.AsType[*claude.DispatchError](err)
	if scoped && dispatch.Op == operation && dispatch.State == claude.NotSent {
		return agent.Acceptance{Sent: new(false)}
	}
	if control, ok := errors.AsType[*claude.ControlError](err); ok && control.Subtype == operation {
		return agent.Acceptance{Sent: new(true), NativeAccepted: new(false)}
	}
	if scoped && dispatch.Op == operation && dispatch.State == claude.OutcomeUnknown {
		if failure, ok := errors.AsType[*claude.Error](dispatch.Err); ok && failure.Written &&
			(failure.Op == "write" || failure.Op == operation) {
			return agent.Acceptance{Sent: new(true)}
		}
	}
	return agent.Acceptance{}
}

func answerDispatchEvidence(evidence agent.Acceptance, err error) agent.Acceptance {
	if err == nil || evidence.Sent != nil {
		return evidence
	}
	if failure, ok := errors.AsType[*agent.Error](err); ok {
		if failure.Reason == agent.ErrorReasonInteractionNotPending {
			evidence.Sent = new(false)
			return evidence
		}
		if evidence == (agent.Acceptance{}) {
			switch failure.Code {
			case agent.ErrorInvalidArgument:
				switch failure.Reason {
				case agent.ErrorReasonPermissionOptionNotOffered, agent.ErrorReasonInvalidFormAnswer, agent.ErrorReasonUnknownFormQuestion:
					return agent.Acceptance{Sent: new(false)}
				}
			case agent.ErrorUnsupported:
				switch failure.Reason {
				case codexagent.ErrorReasonPermissionCancelUnsupported, codexagent.ErrorReasonFormOutcomeUnsupported:
					return agent.Acceptance{Sent: new(false)}
				}
			}
		}
	}
	if permission, ok := errors.AsType[*claude.PermissionError](err); ok {
		if failure, ok := errors.AsType[*claude.Error](permission.Err); ok && failure.Op == "write" && failure.Written {
			evidence.Sent = new(true)
		}
	}
	return evidence
}
