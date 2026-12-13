package agentrelay

import (
	"context"
	"fmt"
	"slices"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (session *Session) available() error {
	if session.opened != nil {
		select {
		case <-session.opened:
		default:
			return runtime.ErrSessionUnavailable
		}
	}
	return session.checkRelay()
}

func (session *Session) checkRelay() error {
	if session.closing.Load() || session.native == nil || session.relay == nil {
		return runtime.ErrSessionUnavailable
	}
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

type workState uint8

const (
	workUnknown workState = iota
	workInactive
	workAnonymous
	workReceiptOnly
	workActive
)

type pendingInput struct {
	retired []string
}

func (session *Session) setWork(work string, state workState) {
	session.workState = state
	if work != "" && session.work == work {
		return
	}
	session.epoch++
	session.work = work
	if work != "" && session.cached != nil && session.cached.Target == work {
		return
	}
	session.cached = nil
	session.cancelErr = nil
}

func (session *Session) deactivateWork(id string) {
	if id != "" {
		if session.pending != nil {
			session.pending.retired = append(session.pending.retired, id)
		}
		target := session.work
		if target == "" && session.cached != nil {
			target = session.cached.Target
		}
		if target != "" && id != target {
			return
		}
	} else {
		switch session.workState {
		case workReceiptOnly:
			return
		case workUnknown, workInactive:
			if session.pending != nil {
				return
			}
		case workActive:
			session.pending = nil
		}
	}
	session.setWork("", workInactive)
}

func (session *Session) send(ctx context.Context, event events.SessionEvent) error {
	if work := event.Work; work != nil && !work.Child {
		session.mu.Lock()
		switch work.Status {
		case agent.WorkActive:
			session.pending = nil
			session.setWork(work.ID, workActive)
		case agent.WorkInactive, agent.WorkTerminal:
			session.deactivateWork(work.ID)
		}
		session.mu.Unlock()
	}
	return session.pipe.Send(ctx, event)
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
	if err := session.checkRelay(); err != nil {
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
	}
	session.mu.Lock()
	session.pending = &pendingInput{}
	session.mu.Unlock()
	native, err := session.native.StartOrSteer(ctx, input)
	session.mu.Lock()
	if err == nil && session.pending != nil {
		switch {
		case slices.Contains(session.pending.retired, native.WorkID):
			session.setWork("", workInactive)
		case native.WorkID != "" && native.WorkID != session.work:
			session.setWork(native.WorkID, workReceiptOnly)
		case native.WorkID == "" && session.work != "" && native.Result == agent.InputAppliedBestEffort:
			session.setWork("", workInactive)
		case session.work == "" && (native.Result == agent.InputAppliedNewWork || native.Result == agent.InputAppliedBestEffort):
			session.workState = workAnonymous
		}
	}
	session.pending = nil
	session.mu.Unlock()
	return MapInputReceipt(native), MapError(err)
}

func (session *Session) Cancel(ctx context.Context) (runtime.CancelReceipt, error) {
	unsent := runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	session.mu.Lock()
	epoch := session.epoch
	session.mu.Unlock()
	session.cancelMu.Lock()
	defer session.cancelMu.Unlock()
	if err := ctx.Err(); err != nil {
		return unsent, fmt.Errorf("not_sent: interrupt: %w", err)
	}
	session.mu.Lock()
	if epoch != session.epoch || session.workState == workInactive && session.pending == nil {
		session.mu.Unlock()
		unsent.Result = "noActiveWork"
		return unsent, nil
	}
	if session.cached != nil {
		receipt, err := *session.cached, session.cancelErr
		session.mu.Unlock()
		return receipt, err
	}
	awaitingTarget := session.pending != nil && session.work == ""
	session.mu.Unlock()
	if err := session.available(); err != nil {
		return unsent, err
	}
	native, err := session.native.Interrupt(ctx, agent.InterruptOptions{})
	receipt := MapCancelReceipt(native)
	if native.Result == agent.InterruptNoActiveWork && err == nil {
		session.mu.Lock()
		if epoch == session.epoch && session.pending == nil {
			session.setWork("", workInactive)
		}
		session.mu.Unlock()
	}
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
	session.mu.Lock()
	defer session.mu.Unlock()
	sameTarget := epoch == session.epoch && (receipt.Target == "" || session.work == "" || receipt.Target == session.work)
	firstConfirmation := awaitingTarget && session.epoch == epoch+1 && receipt.Target != "" && receipt.Target == session.work
	if (sameTarget || firstConfirmation) && (err != nil || native.Result == agent.InterruptAcknowledged) {
		session.cached = &receipt
		session.cancelErr = err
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
	receipt, err := injector.Inject(ctx, input)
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
	receipt.Acceptance = MapAcceptance(native.Acceptance)
	return receipt, MapConfigError(receipt, err)
}

func (session *Session) SetTitle(ctx context.Context, title string) error {
	if err := session.available(); err != nil {
		return err
	}
	setter, ok := session.native.(agent.TitleSetter)
	if !ok {
		return runtime.UnsupportedOption("session_title_unsupported", "SDK Session does not support titles")
	}
	return MapError(setter.SetTitle(ctx, title))
}
