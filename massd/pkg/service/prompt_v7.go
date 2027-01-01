package service

import (
	"context"
	"errors"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

var errSamePromptInFlight = errors.New("same prompt is in flight")

func (s *Service) SendPromptV7(ctx context.Context, ref resource.SessionRef, input runtime.Input, expected *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	input, err := runtime.CopyInput(input)
	if err != nil {
		return runtime.InputReceipt{}, err
	}
	input = input.WithID()
	notSent := runtime.InputReceipt{InputID: input.InputID, Acceptance: runtime.Acceptance{Sent: new(false)}}
	if err := ctx.Err(); err != nil {
		return notSent, err
	}
	if ref.SessionID != "" {
		return notSent, runtime.InvalidArgument("internal Session ID is not a v7 reference")
	}
	if expected != nil && (!validNamespace(expected.Namespace) || !validName(expected.Name) ||
		!validName(expected.RuntimeRef) || resource.ValidateSessionID(expected.NativeID) != nil) {
		return notSent, runtime.InvalidArgument("invalid prompt precondition")
	}
	session, err := s.lookupSession(ref)
	if err != nil {
		return notSent, err
	}
	if expected != nil && (expected.Namespace != session.Metadata.Namespace || expected.Name != session.Metadata.Name ||
		expected.RuntimeRef != session.Spec.RuntimeRef || expected.NativeID != session.Status.NativeID) {
		return notSent, &runtime.OperationError{
			Code: "conflict", Reason: "prompt_precondition_failed", Message: "Session name or native target changed before prompt",
		}
	}
	receipt, err := s.sendPrompt(ctx, session, input, promptAttachment{v7: true})
	receipt.InputID = input.InputID
	if problem, ok := errors.AsType[*runtime.OperationError](err); ok && problem.Reason == "input_identity_conflict" {
		receipt.Acceptance.Sent = new(false)
	}
	return receipt, err
}
