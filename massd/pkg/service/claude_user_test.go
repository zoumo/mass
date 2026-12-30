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
	for _, field := range []string{"clientId", "userMessageUuid"} {
		fields := maps.Clone(retained)
		fields[field] = uuid.NewString()
		require.Nil(t, project(nativeID, fields, echo), "conflicting retained link must not revise the original question")
		fields["originKind"] = "human"
		require.Nil(t, project(nativeID, fields, agent.UserMessage{MessageID: attempt, Content: original}),
			"a human classification must not let a conflicting claim replace verified ownership")
	}

	entry.Result = &agent.InputReceipt{Acceptance: agent.Acceptance{Sent: new(true)}}
	history.recordInput(entry)
	session.Metadata.Generation = entry.Generation
	late := project(nativeID, meta, echo)
	require.NotNil(t, late)
	require.Equal(t, row.Key, late.Key)
	require.Equal(t, original, late.Content)
	meta["originKind"] = "human"
	session.Metadata.Generation++
	require.Nil(t, project(nativeID, meta, echo), "a retired claim cannot pass as independent")
	session.Metadata.Generation = entry.Generation
	entry.Result.Acceptance.Sent = new(false)
	history.recordInput(entry)
	require.Nil(t, project(nativeID, meta, echo), "explicit not-sent evidence rules out the claim")
	entry.Result = nil
	entry.Request.Purpose = ""
	history.recordInput(entry)
	require.Nil(t, project(nativeID, meta, echo), "SDK projection without verified ownership cannot publish the wrapper")
}

func TestClaudeIndependentNativeReplay(t *testing.T) {
	const nativeID, domain = "native-claude", "runtime-uid"
	id, localAttempt := uuid.NewString(), uuid.NewString()
	session := resource.Session{Status: resource.SessionStatus{NativeID: nativeID}}
	session.Recovery.RuntimeUID = domain
	history := &dialogueHistory{
		inputs: map[string]events.InputJournal{}, attempts: map[string]string{}, rows: map[string]agent.DialogueUser{},
	}
	meta := map[string]any{"uuid": id, "type": "user", "isReplay": true, "originKind": "human"}
	content := []agent.ContentBlock{events.Text("independent human review")}
	project := func(root, nativeDomain, messageID string, fields map[string]any, blocks []agent.ContentBlock) *agent.DialogueUser {
		t.Helper()
		event := &agent.Event{
			SessionID: root, Meta: map[string]any{"claude": fields},
			Payload: agent.UserMessage{MessageID: messageID, Content: blocks},
		}
		observed, err := agent.ProjectUser(agent.UserObservation{Event: event, NativeDomain: nativeDomain}, nil)
		require.NoError(t, err)
		projected, err := projectClaudeUser(session, history, event, observed)
		require.NoError(t, err)
		return projected
	}
	independent := project(nativeID, domain, id, meta, content)
	require.NotNil(t, independent, "native truth does not depend on any local input")
	require.Equal(t, "unknown", independent.Author)
	require.Empty(t, independent.InputID)
	require.Empty(t, independent.Link)
	require.Nil(t, project("foreign-root", domain, id, meta, content))
	require.Nil(t, project(nativeID, "foreign-domain", id, meta, content))
	require.Nil(t, project(nativeID, domain, uuid.NewString(), meta, content))
	require.Nil(t, project(nativeID, domain, id, meta, []agent.ContentBlock{events.Text(handoffHeader + "private")}))
	for _, control := range []struct {
		field string
		value any
	}{
		{"originKind", ""},
		{"uuid", ""},
		{"clientId", uuid.NewString()},
		{"isSynthetic", true},
		{"parentToolUseId", "child"},
	} {
		fields := maps.Clone(meta)
		fields[control.field] = control.value
		require.Nil(t, project(nativeID, domain, id, fields, content), control.field)
	}
	history.recordInput(events.InputJournal{
		Request:  agent.UserSubmitRequest{InputID: "local", AttemptID: localAttempt, Original: content},
		NativeID: nativeID, WireDigest: dialogueContentDigest(content),
	})
	fields := maps.Clone(meta)
	fields["userMessageUuid"] = localAttempt
	require.Nil(t, project(nativeID, domain, id, fields, content), "a different native UUID cannot claim a local attempt")
	require.Equal(t, independent, project(nativeID, domain, id, meta, content), "an unrelated same-text local input does not own the native fact")
}
