package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type sessionResumeRequiredError struct {
	state events.SessionState
}

func (e *sessionResumeRequiredError) Error() string {
	return fmt.Sprintf("conflict: session unavailable in state %q; explicitly resume before dispatching work", e.state)
}

func (e *sessionResumeRequiredError) Unwrap() []error {
	return []error{
		runtime.ErrFailedPrecondition,
		&runtime.OperationError{
			Code:    "conflict",
			Reason:  "session_resume_required",
			Message: fmt.Sprintf("Session is unavailable in state %q; explicitly resume before dispatching work", e.state),
		},
	}
}

func sessionResumeRequired(state events.SessionState) error {
	return &sessionResumeRequiredError{state: state}
}

type sessionWorkOptions struct {
	expected             *lane
	operation            string
	input                bool
	prompt               bool
	canceling            bool
	allowObservedUnknown bool
}

// Admission pins the resolved identity and original run until dispatch settles.
// Caller cancellation ends only the wait after dispatch begins.
func sessionWork[T any](ctx context.Context, s *Service, ref resource.SessionRef, opts sessionWorkOptions, rejected T, dispatch func(context.Context, *runBinding, *lane) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		return rejected, err
	}
	r, err := s.GetSession(ref)
	if err != nil {
		return rejected, err
	}
	run, l, err := s.controlWork(ctx, r, opts)
	if err != nil {
		return rejected, err
	}
	if err := ctx.Err(); err != nil {
		s.settleWork(ctx, run, l, opts, err)
		return rejected, err
	}
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		owner, span := s.telemetry.start(context.WithoutCancel(ctx), opts.operation)
		span.SetAttributes(providerAttribute(run.provider))
		value, err := dispatch(owner, run, l)
		s.settleWork(owner, run, l, opts, err)
		finishOperation(span, err, "")
		done <- result{value, err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		select {
		case result := <-done:
			return result.value, result.err
		default:
		}
		var unknown T
		return unknown, &runtime.OperationError{Code: "outcome_unknown", Reason: "work_wait_abandoned", Message: "Operation remains owned by its original run; do not resend"}
	}
}

func (s *Service) settleWork(ctx context.Context, run *runBinding, l *lane, opts sessionWorkOptions, err error) {
	var problem *runtime.OperationError
	uncertain := opts.input && errors.As(err, &problem) && problem.Code == "outcome_unknown"
	s.mu.Lock()
	if opts.input {
		if uncertain {
			l.unknownInputSource = l.source
			l.unresolvedPrompt = opts.prompt
		}
		l.inputInFlight = false
	}
	s.releaseLaneAdmissionLocked(ctx, run, l)
	s.mu.Unlock()
	run.admission.RUnlock()
}

// Inject appends context only to the currently bound native Session.
func (s *Service) Inject(ctx context.Context, ref resource.SessionRef, input runtime.Input) (runtime.InjectReceipt, error) {
	notSent := runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	copied, err := runtime.CopyInput(input)
	if err != nil {
		return notSent, err
	}
	return sessionWork(ctx, s, ref, sessionWorkOptions{operation: "mass.session.inject", input: true}, notSent, func(owner context.Context, run *runBinding, lane *lane) (runtime.InjectReceipt, error) {
		return lane.binding.Inject(owner, copied)
	})
}
