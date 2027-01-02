// Package events defines the MASS session envelope around the SDK's live event
// and payload model.
package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"
)

type EventBase struct {
	Native      *agent.NativeEvent `json:"native,omitempty"`
	Replay      *ReplaySource      `json:"replay,omitempty"`
	Agent       *AgentOrigin       `json:"agent,omitempty"`
	EventID     string             `json:"eventId"`
	Namespace   string             `json:"namespace"`
	SessionName string             `json:"sessionName"`
	SessionID   string             `json:"sessionId"`
	Time        time.Time          `json:"time"`
	ItemID      string             `json:"itemId,omitempty"`
	Meta        map[string]any     `json:"_meta,omitempty"`
}

type AgentOrigin struct {
	RuntimeName string `json:"runtimeName"`
	SessionID   string `json:"sessionId"`
}

type ReplaySource struct {
	LoadID         string `json:"loadId"`
	NativeRecordID string `json:"nativeRecordId,omitempty"`
	NativeParentID string `json:"nativeParentId,omitempty"`
}

type NativeEventPayload = agent.NativeEventPayload

// Payload is the SDK content or live notification carried by a public event.
type Payload = any

// SessionEvent is the only event model. Source stays private and unserialized.
//
//nolint:recvcheck // JSON unmarshaling mutates an event; reads and marshaling support event values.
type SessionEvent struct {
	EventBase
	payload Payload
	source  Source
	user    *agent.Event
}

func NewEvent(base EventBase, payload Payload, source Source) (SessionEvent, error) {
	e := SessionEvent{EventBase: base, payload: payload, source: source}
	return e, e.Validate()
}

func (e SessionEvent) Type() string {
	switch payload := e.payload.(type) {
	case agent.Payload:
		return string(agent.Event{Payload: payload}.Type())
	case agent.DialogueUser:
		return DialogueUserType
	case HistoryCoverage:
		return HistoryCoverageType
	case InputJournal:
		return inputJournalType
	case UserCorrelation:
		return userCorrelationType
	case UserSubmission:
		return userSubmissionType
	case HandoffUser:
		return handoffUserType
	default:
		return ""
	}
}

func (e SessionEvent) Payload() Payload { return e.payload }
func (e SessionEvent) Source() Source   { return e.source }
func (e SessionEvent) Persistent() bool {
	if e.Type() == DialogueUserType || e.Type() == HistoryCoverageType || e.Private() {
		return true
	}
	switch agent.EventType(e.Type()) {
	case agent.EventUserMessage,
		agent.EventAgentMessage,
		agent.EventAgentThinking,
		agent.EventAgentToolCall,
		agent.EventAgentToolResult:
		return true
	default:
		return false
	}
}

func (e SessionEvent) Validate() error {
	if len(e.EventID) != 36 ||
		uuid.Validate(e.EventID) != nil ||
		e.Namespace == "" ||
		e.SessionName == "" ||
		e.SessionID == "" ||
		e.Time.IsZero() ||
		e.payload == nil ||
		!ValidType(e.Type()) {
		return errors.New("invalid event envelope")
	}
	if e.Replay != nil && e.Replay.LoadID == "" {
		return errors.New("missing replay loadId")
	}
	if e.Replay != nil && e.Native != nil {
		return errors.New("replay cannot carry live native evidence")
	}
	if e.Agent != nil && (e.Agent.RuntimeName == "" || e.Agent.SessionID == "") {
		return errors.New("invalid event Agent origin")
	}
	switch payload := e.payload.(type) {
	case agent.DialogueUser:
		if payload.Key == "" || payload.Root == "" || payload.Kind == "" || e.ItemID == "" || e.Native != nil {
			return errors.New("invalid user message projection")
		}
		return nil
	case InputJournal:
		if payload.Request.Validate() != nil || payload.NativeID == "" || payload.Generation == 0 || e.ItemID == "" || e.Native != nil || e.Replay != nil {
			return errors.New("invalid input journal record")
		}
		return nil
	case UserCorrelation:
		if payload.Request.Validate() != nil || payload.NativeID == "" || payload.Generation == 0 ||
			payload.WireDigest == "" && payload.CodexHandoffDigest == "" || e.ItemID != payload.Request.AttemptID ||
			e.Native != nil || e.Replay != nil {
			return errors.New("invalid user correlation record")
		}
		return nil
	case UserSubmission:
		if uuid.Validate(payload.EventID) != nil || payload.Row.Key == "" || payload.Row.Root == "" || payload.Row.Kind == "" ||
			e.Agent == nil || e.Agent.SessionID != payload.Row.Root || e.Native != nil || e.Replay != nil {
			return errors.New("invalid staged user projection")
		}
		return nil
	case HandoffUser:
		if (agent.Input{Content: payload.Content}).Validate() != nil || e.Agent == nil || uuid.Validate(e.ItemID) != nil ||
			e.Native != nil || e.Replay != nil {
			return errors.New("invalid handoff user record")
		}
		return nil
	case HistoryCoverage:
		if payload.Status != agent.HistoryCoverageGap && payload.Status != agent.HistoryCoverageComplete ||
			e.ItemID == "" || e.Native != nil || e.Replay != nil {
			return errors.New("invalid history coverage event")
		}
		return nil
	default:
		return e.sdkEvent().Validate()
	}
}

func (e SessionEvent) sdkEvent() agent.Event {
	return agent.Event{
		EventID:   e.EventID,
		SessionID: e.SessionID,
		Time:      e.Time,
		ItemID:    e.ItemID,
		Payload:   e.payload.(agent.Payload),
		Meta:      e.Meta,
		Native:    e.Native,
	}
}

func (e SessionEvent) MarshalJSON() ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	if e.user != nil {
		return nil, errors.New("SDK observation must be projected before serialization")
	}
	if e.Type() == DialogueUserType || e.Type() == HistoryCoverageType || e.Private() {
		return json.Marshal(struct {
			EventBase
			Type    string  `json:"type"`
			Payload Payload `json:"payload"`
		}{e.EventBase, e.Type(), e.payload})
	}
	encoded, err := json.Marshal(e.sdkEvent())
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		return nil, err
	}
	baseJSON, err := json.Marshal(struct {
		Namespace   string        `json:"namespace"`
		SessionName string        `json:"sessionName"`
		Replay      *ReplaySource `json:"replay,omitempty"`
		Agent       *AgentOrigin  `json:"agent,omitempty"`
	}{e.Namespace, e.SessionName, e.Replay, e.Agent})
	if err != nil {
		return nil, err
	}
	var base map[string]json.RawMessage
	if err := json.Unmarshal(baseJSON, &base); err != nil {
		return nil, err
	}
	maps.Copy(object, base)
	return json.Marshal(object)
}

func (e *SessionEvent) UnmarshalJSON(data []byte) error {
	if err := CheckLegacyEventSchema(data); err != nil {
		return err
	}
	var raw struct {
		EventBase
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
		Native  json.RawMessage `json:"native"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	if len(raw.Payload) == 0 || bytes.Equal(bytes.TrimSpace(raw.Payload), []byte("null")) {
		return errors.New("missing event payload")
	}
	var local Payload
	switch raw.Type {
	case DialogueUserType:
		var payload agent.DialogueUser
		if err := json.Unmarshal(raw.Payload, &payload); err != nil {
			return err
		}
		local = payload
	case inputJournalType:
		var payload InputJournal
		if err := json.Unmarshal(raw.Payload, &payload); err != nil {
			return err
		}
		local = payload
	case userCorrelationType:
		var payload UserCorrelation
		if err := json.Unmarshal(raw.Payload, &payload); err != nil {
			return err
		}
		local = payload
	case userSubmissionType:
		var payload UserSubmission
		if err := json.Unmarshal(raw.Payload, &payload); err != nil {
			return err
		}
		local = payload
	case handoffUserType:
		var payload HandoffUser
		if err := json.Unmarshal(raw.Payload, &payload); err != nil {
			return err
		}
		local = payload
	case HistoryCoverageType:
		var payload HistoryCoverage
		if err := json.Unmarshal(raw.Payload, &payload); err != nil {
			return err
		}
		local = payload
	}
	if local != nil {
		event, err := NewEvent(raw.EventBase, local, Source{})
		if err != nil {
			return err
		}
		*e = event
		return nil
	}
	liveJSON, err := json.Marshal(struct {
		EventID   string          `json:"eventId"`
		SessionID string          `json:"sessionId"`
		Time      time.Time       `json:"time"`
		ItemID    string          `json:"itemId"`
		Type      agent.EventType `json:"type"`
		Payload   json.RawMessage `json:"payload"`
		Meta      map[string]any  `json:"_meta"`
		Native    json.RawMessage `json:"native,omitempty"`
	}{
		EventID:   raw.EventID,
		SessionID: raw.SessionID,
		Time:      raw.Time,
		ItemID:    raw.ItemID,
		Type:      agent.EventType(raw.Type),
		Payload:   raw.Payload,
		Meta:      raw.Meta,
		Native:    raw.Native,
	})
	if err != nil {
		return err
	}
	var live agent.Event
	if err := json.Unmarshal(liveJSON, &live); err != nil {
		return err
	}
	raw.EventBase.Native = live.Native
	event := SessionEvent{EventBase: raw.EventBase, payload: live.Payload}
	if err := event.Validate(); err != nil {
		return err
	}
	*e = event
	return nil
}

// WithoutNative returns a value copy for history and its byte budgets.
// The live delivery retains its original envelope.
func (e SessionEvent) WithoutNative() SessionEvent {
	e.Native = nil
	return e
}

// Clone detaches slices/maps without changing the source association.
func (e SessionEvent) Clone() (SessionEvent, error) {
	if e.user != nil {
		return e, nil
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return SessionEvent{}, err
	}
	var out SessionEvent
	err = json.Unmarshal(encoded, &out)
	out.source = e.source
	return out, err
}

// ValidType recognizes public and internal Session event types.
func ValidType(kind string) bool {
	if kind == DialogueUserType || kind == HistoryCoverageType || privateType(kind) {
		return true
	}
	switch agent.EventType(kind) {
	case agent.EventUserMessage,
		agent.EventAgentMessage,
		agent.EventAgentThinking,
		agent.EventAgentToolCall,
		agent.EventAgentToolResult,
		agent.EventAgentMessageChunk,
		agent.EventAgentThinkingChunk,
		agent.EventAgentToolCallChunk,
		agent.EventSessionStateUpdate,
		agent.EventSessionError,
		agent.EventSessionNativeEvent,
		agent.EventSessionInfoUpdate,
		agent.EventSessionConfigOptionUpdate,
		agent.EventSessionCommandsUpdate,
		agent.EventSessionUsageUpdate,
		agent.EventInteractionRequested,
		agent.EventInteractionClosed:
		return true
	}
	return false
}
