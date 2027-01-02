package service

import (
	"context"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (s *Service) SendPromptV7(ctx context.Context, ref resource.SessionRef, prompt runtime.PromptInput, expected *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	input, err := runtime.CopyInput(runtime.Input{
		InputID: prompt.InputID, Content: prompt.Content, Purpose: agent.UserInputPurposeUser,
	})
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
	if expected != nil && resource.ValidateSessionID(expected.NativeID) != nil {
		return notSent, runtime.InvalidArgument("invalid prompt precondition")
	}
	session, err := s.lookupSession(ref)
	if err != nil {
		return notSent, err
	}
	if expected != nil && expected.NativeID != session.Status.NativeID {
		return notSent, &runtime.OperationError{
			Code: "conflict", Reason: "prompt_precondition_failed", Message: "Session native target changed before prompt",
		}
	}
	receipt, err := s.sendPrompt(ctx, session, input)
	receipt.InputID = input.InputID
	return receipt, err
}
