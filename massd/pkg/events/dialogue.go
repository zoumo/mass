package events

import "github.com/zoumo/agent-sdk-go/agent"

const (
	DialogueUserType    = "dialogue.user"
	HistoryCoverageType = "session.history_coverage"
	inputJournalType    = "input.intent"
	userCorrelationType = "dialogue.correlation"
	userSubmissionType  = "dialogue.submission"
	handoffUserType     = "handoff.user"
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

type UserCorrelation struct {
	Request            agent.UserSubmitRequest `json:"request"`
	NativeID           string                  `json:"nativeId"`
	Generation         uint64                  `json:"generation"`
	WireDigest         string                  `json:"wireDigest,omitempty"`
	CodexHandoffDigest string                  `json:"codexHandoffDigest,omitempty"`
}

type HandoffUser struct {
	Content []agent.ContentBlock `json:"content"`
}

type UserSubmission struct {
	EventID string             `json:"eventId"`
	Row     agent.DialogueUser `json:"row"`
}

func (e SessionEvent) Private() bool { return privateType(e.Type()) }

func privateType(kind string) bool {
	return kind == inputJournalType || kind == userCorrelationType || kind == userSubmissionType || kind == handoffUserType
}

func PublicType(kind string) bool {
	return !privateType(kind) && kind != string(agent.EventUserMessage) && ValidType(kind)
}

func (e SessionEvent) NativeUser() *agent.Event { return e.user }

func NewUserObservation(base EventBase, source Source, native agent.Event) SessionEvent {
	return SessionEvent{EventBase: base, payload: native.Payload, source: source, user: &native}
}
