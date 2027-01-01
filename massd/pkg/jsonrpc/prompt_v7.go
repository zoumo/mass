package jsonrpc

type PromptPrecondition struct {
	Namespace string         `json:"namespace"`
	Name      string         `json:"name"`
	Agent     SessionAgentV7 `json:"agent"`
}

type EvidenceValue string

const (
	EvidenceYes     EvidenceValue = "yes"
	EvidenceNo      EvidenceValue = "no"
	EvidenceUnknown EvidenceValue = "unknown"
)

type DispatchEvidence struct {
	Sent     EvidenceValue `json:"sent"`
	Accepted EvidenceValue `json:"accepted"`
}

type PromptReceipt struct {
	PromptID   string           `json:"promptId"`
	Evidence   DispatchEvidence `json:"evidence"`
	Submission string           `json:"submission,omitempty"`
}
