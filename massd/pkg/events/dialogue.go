package events

import "github.com/zoumo/agent-sdk-go/agent"

const (
	DialogueUserType    = "dialogue.user"
	HistoryCoverageType = "session.history_coverage"
	inputJournalType    = "input.intent"
)

type HistoryCoverage struct {
	Status agent.HistoryCoverageStatus `json:"status"`
	Reason string                      `json:"reason,omitempty"`
}

type InputJournal struct {
	Request            agent.UserSubmitRequest   `json:"request"`
	NativeID           string                    `json:"nativeId"`
	Generation         uint64                    `json:"generation"`
	WireDigest         string                    `json:"wireDigest,omitempty"`
	CodexHandoffDigest string                    `json:"codexHandoffDigest,omitempty"`
	Result             *agent.InputReceipt       `json:"result,omitempty"`
	Submitted          *agent.InputSubmittedFact `json:"submitted,omitempty"`
	ErrorCode          string                    `json:"errorCode,omitempty"`
	ErrorReason        string                    `json:"errorReason,omitempty"`
}

func (e SessionEvent) Private() bool { return e.Type() == inputJournalType }

func PublicType(kind string) bool {
	return kind != inputJournalType && kind != string(agent.EventUserMessage) && ValidType(kind)
}

func (e SessionEvent) NativeUser() *agent.Event { return e.user }

func NewUserObservation(base EventBase, source Source, native agent.Event) SessionEvent {
	return SessionEvent{EventBase: base, payload: native.Payload, source: source, user: &native}
}
