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
	Replay      *ReplaySource       `json:"replay,omitempty"`
	EventID     string              `json:"eventId"`
	Namespace   string              `json:"namespace"`
	SessionName string              `json:"sessionName"`
	SessionID   string              `json:"sessionId"`
	Time        time.Time           `json:"time"`
	ItemID      string              `json:"itemId,omitempty"`
	Work        *agent.WorkEvidence `json:"work,omitempty"`
	Meta        map[string]any      `json:"_meta,omitempty"`
}

type ReplaySource struct {
	LoadID         string `json:"loadId"`
	NativeRecordID string `json:"nativeRecordId,omitempty"`
	NativeParentID string `json:"nativeParentId,omitempty"`
}

type UnsupportedNativeEvent = agent.UnsupportedNativeEventPayload

// Payload is the SDK content or live notification carried by a public event.
type Payload = agent.Payload

// SessionEvent is the only event model. Source stays private and unserialized.
//
//nolint:recvcheck // JSON unmarshaling mutates an event; reads and marshaling support event values.
type SessionEvent struct {
	EventBase
	payload Payload
	source  Source
}

func NewEvent(base EventBase, payload Payload, source Source) (SessionEvent, error) {
	e := SessionEvent{EventBase: base, payload: payload, source: source}
	return e, e.Validate()
}

func (e SessionEvent) Type() string {
	return string(agent.Event{Payload: e.payload}.Type())
}

func (e SessionEvent) Payload() Payload { return e.payload }
func (e SessionEvent) Source() Source   { return e.source }
func (e SessionEvent) Persistent() bool {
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
	if e.Replay != nil && e.Work != nil {
		return errors.New("replay cannot carry live work evidence")
	}
	if e.Replay != nil && e.Type() == string(agent.EventSessionUnsupportedNativeEvent) {
		return errors.New("unsupported native events are live only")
	}
	return (agent.Event{
		EventID:   e.EventID,
		SessionID: e.SessionID,
		Time:      e.Time,
		ItemID:    e.ItemID,
		Work:      e.Work,
		Payload:   e.payload,
		Meta:      e.Meta,
	}).Validate()
}

func (e SessionEvent) MarshalJSON() ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(agent.Event{
		EventID:   e.EventID,
		SessionID: e.SessionID,
		Time:      e.Time,
		ItemID:    e.ItemID,
		Work:      e.Work,
		Payload:   e.payload,
		Meta:      e.Meta,
	})
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		return nil, err
	}
	baseJSON, err := json.Marshal(e.EventBase)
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
	liveJSON, err := json.Marshal(struct {
		EventID   string          `json:"eventId"`
		SessionID string          `json:"sessionId"`
		Time      time.Time       `json:"time"`
		ItemID    string          `json:"itemId"`
		Type      agent.EventType `json:"type"`
		Payload   json.RawMessage `json:"payload"`
		Meta      map[string]any  `json:"_meta"`
	}{
		EventID:   raw.EventID,
		SessionID: raw.SessionID,
		Time:      raw.Time,
		ItemID:    raw.ItemID,
		Type:      agent.EventType(raw.Type),
		Payload:   raw.Payload,
		Meta:      raw.Meta,
	})
	if err != nil {
		return err
	}
	var live agent.Event
	if err := json.Unmarshal(liveJSON, &live); err != nil {
		return err
	}
	event := SessionEvent{EventBase: raw.EventBase, payload: live.Payload}
	if err := event.Validate(); err != nil {
		return err
	}
	*e = event
	return nil
}

// Clone detaches slices/maps without changing the source association.
func (e SessionEvent) Clone() (SessionEvent, error) {
	encoded, err := json.Marshal(e)
	if err != nil {
		return SessionEvent{}, err
	}
	var out SessionEvent
	err = json.Unmarshal(encoded, &out)
	out.source = e.source
	return out, err
}

// ValidType recognizes the public Session event union.
func ValidType(kind string) bool {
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
		agent.EventSessionUnsupportedNativeEvent,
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
