package server

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

func TestDialogueObserverOnlyKeepsSourceIdentity(t *testing.T) {
	base := events.EventBase{
		EventID: uuid.NewString(), Namespace: "test", SessionName: "chat", SessionID: "session",
		Time: time.Now(), ItemID: "prompt",
		Meta: map[string]any{
			"codex":      map[string]any{"sourceThreadId": "child", "parentThreadId": "root", "clientId": "private"},
			"claude":     map[string]any{"agentId": "unsafe\nidentifier", "parentToolUseId": 12},
			"userRecord": map[string]any{"attemptId": "private"},
		},
	}
	event, err := events.NewEvent(base, agent.DialogueUser{
		Root: "root", Key: "prompt", Kind: agent.DialogueUserKindUnverified,
		Content: []events.ContentBlock{events.Text("child question")},
	}, events.NewSource())
	require.NoError(t, err)
	require.Equal(t, sessionPreviewFrame{Kind: "history_changed", Event: &sessionPreviewEvent{
		ID: base.EventID, At: base.Time, Type: events.DialogueUserType, ItemID: base.ItemID, MessageID: base.ItemID,
		SessionRef: observedSessionRef{Namespace: base.Namespace, Name: base.SessionName},
		Meta:       map[string]map[string]string{"codex": {"sourceThreadId": "child", "parentThreadId": "root"}},
	}}, previewFrame(event))
	projected := projectPreviewEvent(event)
	require.Equal(t, "归属待核 · child question", projected.Text)
	require.Equal(t, previewFrame(event).Event.Meta, projected.Meta)
}

func TestPreviewFrameIdentifiesAnswerWithoutStreamingText(t *testing.T) {
	base := events.EventBase{
		EventID: uuid.NewString(), Namespace: "test", SessionName: "chat", SessionID: "session",
		Time: time.Now(), ItemID: "answer",
		Agent: &events.AgentOrigin{RuntimeName: "prior-runtime", SessionID: "original-native"},
	}
	message := events.AgentMessage{MessageID: "42", Content: []events.ContentBlock{events.Text("Hello")}}
	answer, err := events.NewEvent(base, message, events.NewSource())
	require.NoError(t, err)
	frame := previewFrame(answer)
	require.Equal(t, "history_changed", frame.Kind)
	require.Equal(t, &sessionPreviewEvent{
		ID: base.EventID, At: base.Time, Type: "agent.message", ItemID: "answer",
		MessageID: "42", SessionRef: observedSessionRef{Namespace: "test", Name: "chat"}, Agent: base.Agent,
	}, frame.Event)
	row := projectPreviewEvent(answer)
	require.Equal(t, "Hello", row.Text)
	row.Text = ""
	require.Equal(t, *frame.Event, row)

	base.EventID, base.ItemID = uuid.NewString(), "delta"
	chunk, err := events.NewEvent(base, events.MessageChunk{MessageID: "42", Content: []events.ContentBlock{events.Text("He")}}, events.NewSource())
	require.NoError(t, err)
	live := previewFrame(chunk)
	require.Equal(t, "preview", live.Kind)
	require.Equal(t, &sessionPreviewEvent{
		ID: base.EventID, At: base.Time, Type: "agent.message_chunk", ItemID: "delta",
		MessageID: "42", Text: "He", SessionRef: observedSessionRef{Namespace: "test", Name: "chat"}, Agent: base.Agent,
	}, live.Event)

	base.EventID, base.ItemID = uuid.NewString(), "prompt-item"
	base.Agent = nil
	prompt, err := events.NewEvent(base, events.UserMessage{
		MessageID: "user-msg-7", Content: []events.ContentBlock{events.Text("Prompt text")},
	}, events.NewSource())
	require.NoError(t, err)
	promptFrame := previewFrame(prompt)
	require.Equal(t, "history_changed", promptFrame.Kind)
	require.Equal(t, &sessionPreviewEvent{
		ID: base.EventID, At: base.Time, Type: "user.message", ItemID: "prompt-item",
		MessageID: "user-msg-7", SessionRef: observedSessionRef{Namespace: "test", Name: "chat"},
	}, promptFrame.Event)
	promptRow := projectPreviewEvent(prompt)
	require.Equal(t, "Prompt text", promptRow.Text)
	promptRow.Text = ""
	require.Equal(t, *promptFrame.Event, promptRow)
}
