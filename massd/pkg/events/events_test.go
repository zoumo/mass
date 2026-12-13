package events_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

type EventsSuite struct{ suite.Suite }

func (eventsSuite *EventsSuite) TestEventWireContract() {
	t := eventsSuite.T()
	base := events.EventBase{EventID: uuid.NewString(), Namespace: "default", SessionName: "demo", SessionID: "native", Time: time.Now().UTC(), ItemID: "tool"}
	call, err := events.NewEvent(base, events.ToolCall{
		ToolCallID: "tool",
		Kind:       events.ToolKindExecute,
		ToolName:   "Bash",
		Provider:   events.ToolProviderAgent,
		RawInput:   nil,
	}, events.NewSource())
	require.NoError(t, err)
	wire, err := json.Marshal(call)
	require.NoError(t, err)
	var value map[string]any
	require.NoError(t, json.Unmarshal(wire, &value))
	payload := value["payload"].(map[string]any)
	delete(payload, "rawInput")
	missing, err := json.Marshal(value)
	require.NoError(t, err)
	var decoded events.SessionEvent
	require.Error(t, json.Unmarshal(missing, &decoded), "missing rawInput cannot become explicit null")
	payload["rawInput"] = nil
	valid, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(valid, &decoded))
	require.IsType(t, events.ToolCall{}, decoded.Payload())
	value["type"] = "agent.message"
	wrong, err := json.Marshal(value)
	require.NoError(t, err)
	require.Error(t, json.Unmarshal(wrong, &decoded), "wire type and payload cannot be mixed")
	value["type"] = "session.state_update"
	value["payload"] = map[string]any{"state": nil}
	missing, err = json.Marshal(value)
	require.NoError(t, err)
	require.Error(t, json.Unmarshal(missing, &decoded), "unknown state still requires previousState member")
	base.Meta = map[string]any{"bad": make(chan int)}
	_, err = events.NewEvent(base, events.AgentMessage{MessageID: "message", Content: []events.ContentBlock{events.Text("full")}}, events.NewSource())
	require.Error(t, err)
}

func TestSDKReplayCompletionIsNotPublic(t *testing.T) {
	base := events.EventBase{EventID: uuid.NewString(), Namespace: "default", SessionName: "demo", SessionID: "native", Time: time.Now().UTC()}
	payload := agent.ReplayCompletedPayload{Verification: "fixture"}
	wire, err := json.Marshal(agent.Event{EventID: base.EventID, SessionID: base.SessionID, Time: base.Time, Payload: payload})
	require.NoError(t, err)
	var object map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wire, &object))
	object["namespace"] = json.RawMessage(`"default"`)
	object["sessionName"] = json.RawMessage(`"demo"`)
	wire, err = json.Marshal(object)
	require.NoError(t, err)
	var public events.SessionEvent
	require.Error(t, json.Unmarshal(wire, &public))
	public, err = events.NewEvent(base, payload, events.NewSource())
	require.Error(t, err)
	_, err = json.Marshal(public)
	require.Error(t, err)
	require.False(t, events.ValidType(string(agent.EventReplayCompleted)))
}

func TestEventsSuite(t *testing.T) { suite.Run(t, new(EventsSuite)) }

func TestStateUpdateRoundTripsBackgroundAndReadsLegacyPayload(t *testing.T) {
	base := events.EventBase{
		EventID: uuid.NewString(), Namespace: "default", SessionName: "demo",
		SessionID: "native", Time: time.Now().UTC(),
	}
	cancel, err := agent.NewBackgroundCancel(json.RawMessage(`{"taskId":"job"}`))
	require.NoError(t, err)
	update := events.StateUpdate{
		PreviousState: agent.StateIdle,
		State:         agent.StateIdle,
		Background: []agent.BackgroundWork{
			{Type: agent.BackgroundToolCall, ToolCallID: "job", Title: "CI", Cancel: cancel},
		},
	}
	event, err := events.NewEvent(base, update, events.NewSource())
	require.NoError(t, err)
	wire, err := json.Marshal(event)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wire, &fields))
	require.JSONEq(t, `{"previousState":"idle","state":"idle","background":[{"type":"tool_call","toolCallId":"job","title":"CI","cancel":{"taskId":"job"}}]}`, string(fields["payload"]))
	var decoded events.SessionEvent
	require.NoError(t, json.Unmarshal(wire, &decoded))
	require.Equal(t, update, decoded.Payload())

	for _, legacyState := range []struct {
		wire string
		want agent.SessionState
	}{{`null`, agent.StateUnknown}, {`"idle"`, agent.StateIdle}} {
		fields["payload"] = json.RawMessage(`{"previousState":"running","state":` + legacyState.wire + `}`)
		legacy, err := json.Marshal(fields)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(legacy, &decoded))
		require.Equal(t, events.StateUpdate{
			PreviousState: agent.StateRunning,
			State:         legacyState.want, Background: []agent.BackgroundWork{},
		}, decoded.Payload())
	}
}
