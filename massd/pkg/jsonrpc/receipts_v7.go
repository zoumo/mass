package jsonrpc

import "github.com/zoumo/mass/massd/pkg/runtime"

type SessionRefV7 struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

func NewDispatchEvidence(acceptance runtime.Acceptance) DispatchEvidence {
	return DispatchEvidence{
		Sent: evidenceValue(acceptance.Sent), Accepted: evidenceValue(acceptance.NativeAccepted),
	}
}

func evidenceValue(value *bool) EvidenceValue {
	switch {
	case value == nil:
		return EvidenceUnknown
	case *value:
		return EvidenceYes
	default:
		return EvidenceNo
	}
}

type InjectReceipt struct {
	Evidence DispatchEvidence `json:"evidence"`
}

type AnswerReceipt struct {
	Interaction string           `json:"interaction"`
	Evidence    DispatchEvidence `json:"evidence"`
}

type CancelReceipt struct {
	Evidence DispatchEvidence `json:"evidence"`
	Result   string           `json:"result,omitempty"`
}

type ConfigReceipt struct {
	Change      runtime.ConfigChange      `json:"change"`
	Evidence    DispatchEvidence          `json:"evidence"`
	Persistence runtime.ConfigPersistence `json:"persistence"`
	Skipped     string                    `json:"skipped,omitempty"`
}

type ConfigUpdatedV7 struct {
	Session SessionV7     `json:"session"`
	Receipt ConfigReceipt `json:"receipt"`
}
