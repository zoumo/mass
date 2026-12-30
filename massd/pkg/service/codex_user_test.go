package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestCodexHandoffPrivacyProvenance(t *testing.T) {
	const root, domain = "native-session", "runtime-uid"
	attempt := uuid.NewString()
	original := []agent.ContentBlock{events.Text("current request"), events.Text("additional detail")}
	prefix := handoffHeader + codexHandoffMarker + attempt + "\nprivate context\nCurrent user request:\n"
	wire, err := agent.EncodeUserSubmitContent(original, prefix)
	require.NoError(t, err)
	entry := events.InputJournal{
		Request:  agent.UserSubmitRequest{InputID: "request", AttemptID: attempt, Original: original, Purpose: agent.UserInputPurposeUser},
		NativeID: root, Generation: 1, CodexHandoffDigest: codexHandoffDigest(wire),
	}
	session := resource.Session{Metadata: resource.Metadata{Generation: 1}}
	session.Status.NativeID, session.Recovery.RuntimeUID = root, domain
	row := agent.DialogueUser{
		Key: "native-key", Root: root, NativeDomain: domain, Origin: "live",
		Source: agent.DialogueUserSourceNative, Kind: agent.DialogueUserKindUnverified, Content: wire,
	}
	history := &dialogueHistory{
		inputs: map[string]events.InputJournal{}, attempts: map[string]string{}, rows: map[string]agent.DialogueUser{},
	}
	history.recordInput(entry)
	first := events.EventBase{EventID: uuid.NewString()}
	safe := projectCodexUser(session, history, &first, &row)
	require.NotNil(t, safe)
	require.Equal(t, original, safe.Content)
	require.Equal(t, row.Key, safe.Key)
	require.Empty(t, safe.InputID)
	require.Empty(t, safe.Link)

	for _, test := range []struct {
		name   string
		change func(*agent.DialogueUser)
	}{
		{"wrong native root", func(row *agent.DialogueUser) { row.Root = "other-root" }},
		{"wrong runtime", func(row *agent.DialogueUser) { row.NativeDomain = "other-runtime" }},
		{"conflicting link", func(row *agent.DialogueUser) { row.Link = uuid.NewString() }},
		{"wrong first block", func(row *agent.DialogueUser) {
			row.Content = []agent.ContentBlock{events.Text(prefix + "changed"), wire[1]}
		}},
		{"wrong trailing block", func(row *agent.DialogueUser) {
			row.Content = []agent.ContentBlock{wire[0], events.Text("changed trailing text")}
		}},
		{"misplaced wrapper", func(row *agent.DialogueUser) {
			row.Content = []agent.ContentBlock{events.Text("prefix"), wire[0], wire[1]}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			event, observed := events.EventBase{EventID: uuid.NewString()}, row
			test.change(&observed)
			require.Nil(t, projectCodexUser(session, history, &event, &observed))
		})
	}

	session.Metadata.Generation++
	recovered := events.EventBase{EventID: uuid.NewString()}
	require.Nil(t, projectCodexUser(session, history, &recovered, &row), "old live events cannot claim the restored lane")
	row.Origin, row.Key = "recovery", "legacy-native-key"
	safe = projectCodexUser(session, history, &recovered, &row)
	require.NotNil(t, safe)
	require.Equal(t, original, safe.Content)
	require.Equal(t, first.EventID, recovered.EventID, "rekeyed retained echo cannot add a second public fact")

	unrelated := row
	unrelated.Content = []agent.ContentBlock{events.Text(handoffHeader + codexHandoffMarker + uuid.NewString() + "\nan independent quotation")}
	require.Equal(t, &unrelated, projectCodexUser(session, history, &recovered, &unrelated))
}
