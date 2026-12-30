package service

import (
	"maps"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestClaudeReplayEchoRequiresOwnedAttempt(t *testing.T) {
	const nativeID, domain = "native-claude", "runtime-uid"
	attempt, inputID := uuid.NewString(), uuid.NewString()
	original := []agent.ContentBlock{events.Text("current request")}
	prefix := handoffHeader + "User: private background\nCurrent user request:\n"
	wire, err := agent.EncodeUserSubmitContent(original, prefix)
	require.NoError(t, err)
	session := resource.Session{
		Metadata: resource.Metadata{Generation: 4},
		Status:   resource.SessionStatus{NativeID: nativeID},
	}
	session.Recovery.RuntimeUID = domain
	history := &dialogueHistory{
		inputs: make(map[string]events.InputJournal), attempts: make(map[string]string), rows: make(map[string]agent.DialogueUser),
	}
	entry := events.InputJournal{
		Request:  agent.UserSubmitRequest{InputID: inputID, AttemptID: attempt, Purpose: agent.UserInputPurposeUser, Original: original},
		NativeID: nativeID, Generation: session.Metadata.Generation, WireDigest: dialogueContentDigest(wire),
	}
	history.recordInput(entry)
	meta := map[string]any{"uuid": attempt, "type": "user", "isReplay": true}
	project := func(native string, fields map[string]any, payload agent.UserMessage) *agent.DialogueUser {
		t.Helper()
		event := &agent.Event{SessionID: native, Meta: map[string]any{"claude": fields}, Payload: payload}
		row, err := agent.ProjectUser(agent.UserObservation{Event: event, NativeDomain: domain}, nil)
		require.NoError(t, err)
		row, err = projectClaudeUser(session, history, event, row)
		require.NoError(t, err)
		return row
	}
	echo := agent.UserMessage{MessageID: attempt, Content: wire}
	row := project(nativeID, meta, echo)
	require.NotNil(t, row, "a matching native echo is authoritative even before the receipt")
	require.Equal(t, agent.DialogueUserSourceNative, row.Source)
	require.Equal(t, inputID, row.InputID)
	require.Equal(t, "native", row.Evidence)
	require.Equal(t, original, row.Content, "the wrapped background is never public")

	for _, negative := range []struct {
		name, metadataKey string
		value             any
	}{
		{"same content, foreign UUID", "uuid", uuid.NewString()},
		{"conflicting correlation", "clientId", uuid.NewString()},
		{"synthetic", "isSynthetic", true},
		{"child", "parentToolUseId", "child"},
		{"command", "originKind", "local_command_run"},
	} {
		t.Run(negative.name, func(t *testing.T) {
			fields := maps.Clone(meta)
			fields[negative.metadataKey] = negative.value
			require.Nil(t, project(nativeID, fields, echo))
		})
	}
	require.Nil(t, project("foreign-root", meta, echo))
	require.Nil(t, project(nativeID, meta, agent.UserMessage{MessageID: attempt, Content: original}))
	require.Nil(t, project(nativeID, meta, agent.UserMessage{MessageID: uuid.NewString(), Content: wire}))
	session.Metadata.Generation++
	require.Nil(t, project(nativeID, meta, echo), "late echo from a previous route generation")

	retained := map[string]any{"uuid": attempt, "origin": "recovery"}
	require.Nil(t, project(nativeID, retained, echo), "a retained UUID alone must not expose handoff background")
	history.rows[row.Key] = *row
	reopened := project(nativeID, retained, echo)
	require.NotNil(t, reopened)
	require.Equal(t, row.Key, reopened.Key)
	require.Equal(t, row.InputID, reopened.InputID)
	require.Equal(t, original, reopened.Content)
}
