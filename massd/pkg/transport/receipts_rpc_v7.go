package transport

import (
	"context"
	"encoding/json"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/promptwire"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func (c *rpcConnection) prepareInjectV7Call(raw *json.RawMessage) (rpcCall, error) {
	var params struct {
		sessionRefV7Params
		Content promptwire.Blocks `json:"content"`
	}
	if decodeFixedObject(raw, &params) != nil {
		return nil, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, err
	}
	input := runtime.Input{Content: params.Content}
	if runtime.ValidateInput(input) != nil {
		return nil, errInvalidRPCParams
	}
	return func(ctx context.Context) (any, error) {
		receipt, err := c.api.Inject(ctx, ref, input)
		evidence := rpcwire.NewDispatchEvidence(receipt.Acceptance)
		return rpcwire.InjectReceipt{Evidence: evidence}, oneShotV7Error(evidence, err)
	}, nil
}

func (c *rpcConnection) prepareAnswerV7Call(raw *json.RawMessage) (rpcCall, error) {
	var params struct {
		sessionRefV7Params
		Interaction json.RawMessage `json:"interaction"`
		Answer      json.RawMessage `json:"answer"`
	}
	if decodeFixedObject(raw, &params) != nil {
		return nil, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, err
	}
	interaction, err := decodeNonemptyString(params.Interaction)
	if err != nil {
		return nil, err
	}
	answer, err := decodeOpenJSON(params.Answer)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (any, error) {
		receipt, err := c.api.AnswerInteraction(ctx, ref, interaction, answer)
		evidence := rpcwire.NewDispatchEvidence(receipt.Evidence)
		return rpcwire.AnswerReceipt{Interaction: interaction, Evidence: evidence}, oneShotV7Error(evidence, err)
	}, nil
}

func (c *rpcConnection) prepareCancelV7Call(raw *json.RawMessage) (rpcCall, error) {
	var params sessionRefV7Params
	if decodeFixedObject(raw, &params) != nil {
		return nil, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (any, error) {
		receipt, err := c.api.Cancel(ctx, ref)
		evidence := rpcwire.NewDispatchEvidence(receipt.Acceptance)
		switch receipt.Result {
		case "controlAcknowledged", "noActiveWork":
		default:
			receipt.Result = ""
			if err == nil {
				err = dispatchV7Error(evidence)
			}
		}
		return rpcwire.CancelReceipt{Evidence: evidence, Result: receipt.Result}, receiptV7Error(evidence, err)
	}, nil
}

func (c *rpcConnection) prepareConfigV7Call(raw *json.RawMessage) (rpcCall, error) {
	var params struct {
		sessionRefV7Params
		Change json.RawMessage `json:"change"`
	}
	var wire sessionConfigChangeRPC
	if decodeFixedObject(raw, &params) != nil || decodeFixedObject(&params.Change, &wire) != nil {
		return nil, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, err
	}
	id, idErr := decodeConfigString(wire.ID)
	value, valueErr := decodeConfigString(wire.Value)
	change := runtime.ConfigChange{ID: agent.ConfigID(id), Value: value}
	if idErr != nil || valueErr != nil || runtime.ValidateConfigChange(change) != nil {
		return nil, errInvalidRPCParams
	}
	return func(ctx context.Context) (any, error) {
		result, err := c.api.SetSessionConfig(ctx, ref, change)
		evidence := rpcwire.NewDispatchEvidence(result.Receipt.Acceptance)
		return rpcwire.ConfigUpdatedV7{
			Session: rpcwire.NewSessionV7(result.Session),
			Receipt: rpcwire.ConfigReceipt{
				Change: change, Evidence: evidence,
				Persistence: result.Receipt.Persistence, Skipped: result.Receipt.Skipped,
			},
		}, receiptV7Error(evidence, err)
	}, nil
}

func oneShotV7Error(evidence rpcwire.DispatchEvidence, err error) error {
	if err != nil {
		return receiptV7Error(evidence, err)
	}
	if evidence.Accepted == rpcwire.EvidenceYes || evidence.Sent == rpcwire.EvidenceYes && evidence.Accepted != rpcwire.EvidenceNo {
		return nil
	}
	return dispatchV7Error(evidence)
}

func receiptV7Error(evidence rpcwire.DispatchEvidence, err error) error {
	if evidence.Sent != rpcwire.EvidenceNo && evidence.Accepted == rpcwire.EvidenceUnknown {
		if problem, ok := publicError(err); ok && problem.Code == "unavailable" {
			return &Error{Code: "outcome_unknown", Reason: problem.Reason, Message: "Operation result unconfirmed; inspect state before further action"}
		}
	}
	return err
}

func dispatchV7Error(evidence rpcwire.DispatchEvidence) error {
	switch {
	case evidence.Accepted == rpcwire.EvidenceNo:
		return &Error{Code: "native_rejected", Reason: "dispatch_rejected", Message: "Native operation was rejected"}
	case evidence.Sent == rpcwire.EvidenceNo:
		return &Error{Code: "conflict", Reason: "operation_not_sent", Message: "Operation was not sent"}
	default:
		return &Error{Code: "outcome_unknown", Reason: "operation_unconfirmed", Message: "Operation result unconfirmed; inspect state before further action"}
	}
}
