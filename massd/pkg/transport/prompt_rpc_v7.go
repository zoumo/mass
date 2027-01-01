package transport

import (
	"context"
	"encoding/json"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/promptwire"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (c *rpcConnection) preparePromptV7Call(raw *json.RawMessage) (rpcCall, error) {
	var params struct {
		sessionRefV7Params
		PromptID     json.RawMessage   `json:"promptId"`
		Purpose      json.RawMessage   `json:"purpose"`
		Content      promptwire.Blocks `json:"content"`
		Precondition json.RawMessage   `json:"precondition"`
	}
	if decodeFixedObject(raw, &params) != nil {
		return nil, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, err
	}
	input := runtime.Input{Content: params.Content, Purpose: agent.UserInputPurposeUser}
	if len(params.PromptID) != 0 {
		id, err := decodeNonemptyString(params.PromptID)
		if err != nil || !runtime.ValidInputID(id) {
			return nil, errInvalidRPCParams
		}
		input.InputID = id
	}
	if len(params.Purpose) != 0 {
		purpose, err := decodeNonemptyString(params.Purpose)
		if err != nil {
			return nil, errInvalidRPCParams
		}
		input.Purpose = agent.UserInputPurpose(purpose)
	}
	if runtime.ValidateInput(input) != nil {
		return nil, errInvalidRPCParams
	}
	var expected *resource.SessionPromptPrecondition
	if len(params.Precondition) != 0 {
		expected, err = decodePromptV7Precondition(&params.Precondition)
		if err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context) (any, error) {
		receipt, err := c.api.SendPromptV7(ctx, ref, input, expected)
		return rpcwire.PromptReceipt{
			PromptID: receipt.InputID, Submission: receipt.Submission,
			Evidence: rpcwire.DispatchEvidence{
				Sent: evidenceValue(receipt.Acceptance.Sent), Accepted: evidenceValue(receipt.Acceptance.NativeAccepted),
			},
		}, promptV7Error(receipt, err)
	}, nil
}

func decodePromptV7Precondition(raw *json.RawMessage) (*resource.SessionPromptPrecondition, error) {
	var fields struct {
		Namespace string          `json:"namespace"`
		Name      string          `json:"name"`
		Agent     json.RawMessage `json:"agent"`
	}
	var target struct {
		RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
		SessionID  string             `json:"sessionId"`
	}
	if decodeFixedObject(raw, &fields) != nil || decodeFixedObject(&fields.Agent, &target) != nil ||
		fields.Namespace == "" || fields.Name == "" || target.RuntimeRef.Name == "" ||
		resource.ValidateSessionID(target.SessionID) != nil {
		return nil, errInvalidRPCParams
	}
	return &resource.SessionPromptPrecondition{
		Namespace: fields.Namespace, Name: fields.Name, RuntimeRef: target.RuntimeRef.Name, NativeID: target.SessionID,
	}, nil
}

func evidenceValue(value *bool) rpcwire.EvidenceValue {
	switch {
	case value == nil:
		return rpcwire.EvidenceUnknown
	case *value:
		return rpcwire.EvidenceYes
	default:
		return rpcwire.EvidenceNo
	}
}

func promptV7Error(receipt runtime.InputReceipt, err error) error {
	if err == nil && receipt.Result == agent.InputApplied {
		return nil
	}
	if problem, ok := publicError(err); ok && (problem.Code != "outcome_unknown" || problem.Reason != "input_unverified" ||
		receipt.Result != agent.InputNotApplied) {
		return problem
	}
	if receipt.Result == agent.InputNotApplied {
		return &Error{Code: "conflict", Reason: "input_not_applied", Message: "Prompt was not applied"}
	}
	return &Error{Code: "outcome_unknown", Reason: "input_unverified", Message: "Prompt result could not be confirmed"}
}
