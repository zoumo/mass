package core

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

func TestPreviewFrameIdentifiesAnswerWithoutStreamingText(t *testing.T) {
	base := events.EventBase{
		EventID: uuid.NewString(), Namespace: "test", SessionName: "chat", SessionID: "session",
		Time: time.Now(), ItemID: "answer", Work: &agent.WorkEvidence{ID: "turn", Child: true},
	}
	message := events.AgentMessage{MessageID: "42", Content: []events.ContentBlock{events.Text("Hello")}}
	answer, err := events.NewEvent(base, message, events.NewSource())
	require.NoError(t, err)
	frame := previewFrame(answer)
	require.Equal(t, "history_changed", frame.Kind)
	require.Equal(t, &sessionPreviewEvent{
		ID: base.EventID, At: base.Time, Type: "agent.message", ItemID: "answer",
		MessageID: "42", WorkID: "turn", ChildWork: true,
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
		MessageID: "42", WorkID: "turn", ChildWork: true, Text: "He",
	}, live.Event)

	base.EventID, base.ItemID = uuid.NewString(), "prompt-item"
	prompt, err := events.NewEvent(base, events.UserMessage{
		MessageID: "user-msg-7", Content: []events.ContentBlock{events.Text("Prompt text")},
	}, events.NewSource())
	require.NoError(t, err)
	promptFrame := previewFrame(prompt)
	require.Equal(t, "history_changed", promptFrame.Kind)
	require.Equal(t, &sessionPreviewEvent{
		ID: base.EventID, At: base.Time, Type: "user.message", ItemID: "prompt-item",
		MessageID: "user-msg-7", WorkID: "turn", ChildWork: true,
	}, promptFrame.Event)
	promptRow := projectPreviewEvent(prompt)
	require.Equal(t, "Prompt text", promptRow.Text)
	promptRow.Text = ""
	require.Equal(t, *promptFrame.Event, promptRow)
}
