package jsonrpc

import (
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type SessionV7 struct {
	Metadata SessionMetadataV7 `json:"metadata"`
	Spec     SessionSpecV7     `json:"spec"`
	Status   SessionStatusV7   `json:"status"`
}

type SessionPageV7 struct {
	Items []SessionV7 `json:"items"`
	Next  string      `json:"next,omitempty"`
}

type SessionHandoffV7 struct {
	Session  SessionV7                 `json:"session"`
	Warnings []resource.SessionWarning `json:"warnings,omitempty"`
}

type SessionMetadataV7 struct {
	Namespace       string            `json:"namespace"`
	Name            string            `json:"name"`
	CreatedAt       time.Time         `json:"createdAt"`
	Generation      uint64            `json:"generation"`
	ResourceVersion string            `json:"resourceVersion"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

type SessionSpecV7 struct {
	runtime.SessionSpec
	Archived   bool       `json:"archived"`
	RuntimeRef RuntimeRef `json:"runtimeRef"`
}

type SessionAgentV7 struct {
	RuntimeRef RuntimeRef `json:"runtimeRef"`
	SessionID  string     `json:"sessionId,omitempty"`
}

type SessionStatusV7 struct {
	Agent             SessionAgentV7         `json:"agent"`
	State             events.SessionState    `json:"state"`
	LastWorkState     events.SessionState    `json:"lastWorkState,omitempty"`
	Reason            string                 `json:"reason,omitempty"`
	AppliedGeneration uint64                 `json:"appliedGeneration,omitempty"`
	RuntimeGeneration uint64                 `json:"runtimeGeneration,omitempty"`
	Capabilities      *agent.Capabilities    `json:"capabilities,omitempty"`
	EffectiveTools    *SessionToolsV7        `json:"effectiveTools,omitempty"`
	ContextUsage      *resource.ContextUsage `json:"contextUsage,omitempty"`
	TokenUsage        *resource.TokenUsage   `json:"tokenUsage,omitempty"`
}

type SessionToolsV7 struct {
	Elicitation   bool `json:"elicitation"`
	RestrictLocal bool `json:"restrictLocal"`
}

func NewSessionV7(session resource.Session) SessionV7 {
	metadata := session.Metadata
	status := session.Status
	runtimeRef := RuntimeRef{Name: session.Spec.RuntimeRef}
	snapshot := SessionV7{
		Metadata: SessionMetadataV7{
			Namespace: metadata.Namespace, Name: metadata.Name, CreatedAt: metadata.CreatedAt,
			Generation: metadata.Generation, ResourceVersion: metadata.ResourceVersion,
			Annotations: metadata.Annotations, Labels: metadata.Labels,
		},
		Spec: SessionSpecV7{SessionSpec: session.Spec.SessionSpec, Archived: session.Spec.Archived, RuntimeRef: runtimeRef},
		Status: SessionStatusV7{
			Agent: SessionAgentV7{RuntimeRef: runtimeRef, SessionID: status.NativeID},
			State: status.State, LastWorkState: status.LastWorkState, Reason: status.Reason,
			AppliedGeneration: status.AppliedGeneration, RuntimeGeneration: status.RuntimeGeneration,
			Capabilities: status.Capabilities, ContextUsage: status.ContextUsage, TokenUsage: status.TokenUsage,
		},
	}
	if status.EffectiveTools != nil {
		snapshot.Status.EffectiveTools = &SessionToolsV7{
			Elicitation: status.EffectiveTools.Elicitation, RestrictLocal: status.EffectiveTools.RestrictLocal,
		}
	}
	return snapshot
}

type ObservedEvent struct{ events.SessionEvent }

func (event ObservedEvent) MarshalJSON() ([]byte, error) {
	if err := ValidateLossless(event.Payload()); err != nil {
		return nil, err
	}
	encoded, err := event.SessionEvent.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	delete(fields, "sessionId")
	delete(fields, "replay")
	if event.Agent != nil {
		fields["agent"], err = json.Marshal(SessionAgentV7{
			RuntimeRef: RuntimeRef{Name: event.Agent.RuntimeName},
			SessionID:  event.Agent.SessionID,
		})
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(fields)
}

func (event *ObservedEvent) UnmarshalJSON(raw []byte) error {
	if err := events.CheckLegacyEventSchema(raw); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	var identity struct {
		Namespace   string `json:"namespace"`
		SessionName string `json:"sessionName"`
	}
	if json.Unmarshal(raw, &identity) != nil || !validIdentitySegment(identity.Namespace) || !validIdentitySegment(identity.SessionName) ||
		fields["sessionId"] != nil || fields["replay"] != nil {
		return errors.New("invalid v7 Session event identity")
	}
	encodedID, err := json.Marshal(identity.Namespace + "/" + identity.SessionName)
	if err != nil {
		return err
	}
	fields["sessionId"] = encodedID
	if target := fields["agent"]; target != nil {
		var origin SessionAgentV7
		if err := DecodeFixed(target, &origin); err != nil {
			return err
		}
		fields["agent"], err = json.Marshal(events.AgentOrigin{RuntimeName: origin.RuntimeRef.Name, SessionID: origin.SessionID})
		if err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, &event.SessionEvent)
}

func validIdentitySegment(value string) bool {
	return value != "" && value != "." && value != ".." && utf8.ValidString(value)
}
