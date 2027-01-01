package agentrelay

import (
	"context"
	"fmt"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (session *Session) openedForOperations() error {
	if session.opened != nil {
		select {
		case <-session.opened:
		default:
			return runtime.ErrSessionUnavailable
		}
	}
	return session.bound()
}

func (session *Session) available() error {
	if err := session.openedForOperations(); err != nil {
		return err
	}
	return session.checkRelay()
}

func (session *Session) bound() error {
	if session.closing.Load() || session.native == nil || session.relay == nil {
		return runtime.ErrSessionUnavailable
	}
	return nil
}

func (session *Session) checkRelay() error {
	select {
	case <-session.relay.Done():
		if err := session.relay.Err(); err != nil {
			return err
		}
		return runtime.ErrSessionUnavailable
	default:
		return nil
	}
}

func (session *Session) SendPrompt(ctx context.Context, input runtime.Input) (runtime.InputReceipt, error) {
	if err := runtime.ValidateInput(input); err != nil {
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
	}
	if err := session.available(); err != nil {
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
	}
	return session.submit(ctx, input)
}

func (session *Session) submit(ctx context.Context, input runtime.Input) (runtime.InputReceipt, error) {
	session.submitMu.Lock()
	defer session.submitMu.Unlock()
	if err := session.bound(); err != nil {
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
	}
	if err := session.checkRelay(); err != nil {
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
	}
	native, err := session.native.StartOrSteer(ctx, input.SDK())
	return MapInputReceipt(native), MapError(err)
}

func (session *Session) SubmitUserInput(ctx context.Context, request agent.UserSubmitRequest) (agent.UserSubmitResult, error) {
	session.submitMu.Lock()
	defer session.submitMu.Unlock()
	result := agent.UserSubmitResult{Receipt: agent.InputReceipt{Acceptance: agent.Acceptance{Sent: new(false)}}}
	if err := session.available(); err != nil {
		return result, err
	}
	if submitter, ok := session.native.(agent.UserInputSubmitter); ok {
		submission, err := submitter.SubmitUserInput(ctx, request)
		return submission, MapError(err)
	}
	receipt, err := session.native.StartOrSteer(ctx, agent.Input{Content: request.Original})
	result.Receipt = receipt
	return result, MapError(err)
}

func (session *Session) UserCapabilities(operation agent.UserInputOperation) agent.UserCapabilities {
	select {
	case <-session.ready:
		if reporter, ok := session.native.(agent.UserCapabilityReporter); ok {
			return reporter.UserCapabilities(operation)
		}
	default:
	}
	return agent.UserCapabilities{}
}

// Force archive makes one best-effort interrupt even when observation failed.
func (session *Session) InterruptForArchive(ctx context.Context) {
	if session.ready != nil {
		select {
		case <-session.ready:
		default:
			return
		}
	}
	if session.native != nil && !session.NativeCloseInitiated() {
		_, _ = session.native.Interrupt(ctx, agent.InterruptOptions{})
	}
}

func (session *Session) Cancel(ctx context.Context) (runtime.CancelReceipt, error) {
	unsent := runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	if err := ctx.Err(); err != nil {
		return unsent, fmt.Errorf("not_sent: interrupt: %w", err)
	}
	if err := session.openedForOperations(); err != nil {
		return unsent, err
	}
	if err := session.relay.DeliveryErr(); err != nil {
		return unsent, err
	}
	native, err := session.native.Interrupt(ctx, agent.InterruptOptions{OncePerTarget: true})
	receipt := MapCancelReceipt(native)
	if sent := receipt.Acceptance.Sent; sent != nil && !*sent {
		if err != nil {
			return receipt, fmt.Errorf("not_sent: interrupt: %w", MapError(err))
		}
		return receipt, nil
	}
	if err != nil {
		code := "outcome_unknown"
		if agent.CodeOf(err) == agent.ErrorNativeRejected {
			code = "native_rejected"
		}
		err = fmt.Errorf("%s: interrupt: %w", code, MapError(err))
	}
	return receipt, err
}

func (session *Session) AnswerInteraction(ctx context.Context, ref string, answer any) (runtime.Acceptance, error) {
	if err := session.available(); err != nil {
		return runtime.Acceptance{Sent: runtime.Bool(false)}, err
	}
	return session.interactions.Answer(ctx, session.native, agent.InteractionRef(ref), answer, MapError)
}

func (session *Session) PendingInteractions() ([]events.SessionEvent, bool, error) {
	if err := session.available(); err != nil {
		return nil, true, err
	}
	return PendingInteractions(session.native, session.address, session.source)
}

func (session *Session) Inject(ctx context.Context, input runtime.Input) (runtime.InjectReceipt, error) {
	notSent := runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	if err := runtime.ValidateInput(input); err != nil {
		return notSent, err
	}
	if err := session.available(); err != nil {
		return notSent, err
	}
	injector, ok := session.native.(agent.Injector)
	if !ok {
		return notSent, runtime.UnsupportedOption("inject_unsupported", "Session does not support context injection")
	}
	receipt, err := injector.Inject(ctx, input.SDK())
	if err != nil && session.core != nil && session.core.options.ClaudeReceipts {
		receipt.Acceptance = claudeDispatchEvidence(receipt.Acceptance, err, "submit")
	}
	return runtime.InjectReceipt{Acceptance: MapAcceptance(receipt.Acceptance)}, MapError(err)
}

func (session *Session) SetConfig(ctx context.Context, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	receipt := runtime.ConfigReceipt{Change: change, Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}, Persistence: runtime.ConfigPersistenceNotAttempted}
	if err := runtime.ValidateConfigChange(change); err != nil {
		return receipt, MapConfigError(receipt, err)
	}
	if change.ID == runtime.ConfigTitle {
		return receipt, runtime.UnsupportedOption("session_config_unsupported", "SDK Session configuration does not accept titles")
	}
	if err := session.available(); err != nil {
		return receipt, err
	}
	controller, ok := session.native.(agent.ConfigController)
	if !ok {
		return receipt, runtime.UnsupportedOption("session_config_unsupported", "SDK Session does not support configuration")
	}
	// Capture the SDK Session once. A later resume must not receive this call.
	native, err := controller.SetConfig(ctx, change.SDK())
	if err != nil && session.core != nil && session.core.options.ClaudeReceipts {
		operation := "set_model"
		if change.ID == agent.ConfigEffort {
			operation = "apply_flag_settings"
		}
		native.Acceptance = claudeDispatchEvidence(native.Acceptance, err, operation)
	}
	receipt.Acceptance = MapAcceptance(native.Acceptance)
	return receipt, MapConfigError(receipt, err)
}

func (session *Session) SetTitle(ctx context.Context, title string) (runtime.Acceptance, error) {
	notSent := runtime.Acceptance{Sent: runtime.Bool(false)}
	if err := session.available(); err != nil {
		return notSent, err
	}
	setter, ok := session.native.(agent.TitleSetter)
	if !ok {
		return notSent, runtime.UnsupportedOption("session_title_unsupported", "SDK Session does not support titles")
	}
	err := setter.SetTitle(ctx, title)
	return titleDispatchEvidence(err), MapError(err)
}
