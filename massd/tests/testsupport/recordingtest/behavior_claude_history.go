package recordingtest

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type behaviorClaudeInput struct {
	input  runtime.PromptInput
	local  bool
	native bool
}

type behaviorClaudeProfile string

const (
	claudeCapturedInit   behaviorClaudeProfile = "captured-init"
	claudeVerifiedNoEcho behaviorClaudeProfile = "verified-no-echo"
	claudeUnknownNoEcho  behaviorClaudeProfile = "unverified-no-echo"
	claudeNativeEcho     behaviorClaudeProfile = "verified-native-echo"
)

func compareBehaviorClaudeHistory(history []events.SessionEvent, nativeID string, inputs []behaviorClaudeInput, replies []string) ([]behaviorMessage, error) {
	var expected []behaviorClaudeInput
	for _, input := range inputs {
		if input.local || input.native {
			expected = append(expected, input)
		}
	}
	var assistants, timeline []behaviorMessage
	matched := 0
	for _, event := range history {
		switch row := event.Payload().(type) {
		case agent.DialogueUser:
			if row.Source != agent.DialogueUserSourceLocal && !row.CountsAsMainlineHuman() {
				if replies != nil && row.Origin == "live" {
					return nil, errors.New("unexpected unattributed live user fact")
				}
				continue
			}
			if matched == len(expected) {
				return nil, fmt.Errorf("unexpected user fact at position %d", matched+1)
			}
			want := expected[matched]
			source, evidence := agent.DialogueUserSourceLocal, string(agent.UserSubmitEvidenceWritten)
			if want.native {
				source, evidence = agent.DialogueUserSourceNative, "native"
			}
			if row.Source != source || !row.CountsAsMainlineHuman() || row.AliasOf != "" ||
				row.Root != nativeID || row.InputID != want.input.InputID || row.Evidence != evidence ||
				!reflect.DeepEqual(row.Content, want.input.Content) {
				return nil, fmt.Errorf("user fact %d does not match the expected input, provenance and content", matched+1)
			}
			matched++
			timeline = append(timeline, behaviorMessage{Role: "user", Text: want.input.InputID})
		case events.AgentMessage:
			if value := contentText(row.Content); value != "" {
				message := behaviorMessage{Role: "assistant", Text: value}
				assistants = append(assistants, message)
				timeline = append(timeline, message)
			}
		}
	}
	if matched != len(expected) {
		return nil, fmt.Errorf("found %d of %d expected user facts", matched, len(expected))
	}
	if replies != nil {
		if len(inputs) != len(replies) {
			return nil, errors.New("follow-up expectations must pair each input with its reply")
		}
		var want []behaviorMessage
		for index, reply := range replies {
			if inputs[index].local || inputs[index].native {
				want = append(want, behaviorMessage{Role: "user", Text: inputs[index].input.InputID})
			}
			want = append(want, behaviorMessage{Role: "assistant", Text: reply})
		}
		if !slices.Equal(want, timeline) {
			return nil, errors.New("public user facts and assistant replies are out of turn order")
		}
	}
	return assistants, nil
}

func (d *behaviorDriver) checkClaudeWAL(ref resource.SessionRef, public []events.SessionEvent, wire []behaviorClaudeWireInput, externalIDs ...string) {
	t := d.t
	t.Helper()
	data := filepath.Join(d.root, "original", "data")
	meta, err := backend.Open(data, metastore.Config{}, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, meta.Close()) }()
	session, err := meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, d.facts.SessionID, session.Status.NativeID)
	uid := session.Metadata.UID
	require.NotEmpty(t, uid)
	history, err := eventfile.Open(data, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, history.Close()) }()
	_, tail, err := history.CommittedBounds(uid, "")
	require.NoError(t, err)
	rows := make(map[string][]events.SessionEvent)
	var written []events.HandoffUser
	var external []events.SessionEvent
	for position := uint64(1); position <= tail; position++ {
		event, err := history.ReadCommitted(uid, position)
		require.NoError(t, err)
		switch payload := event.Payload().(type) {
		case events.InputJournal:
			t.Fatal("new Prompt wrote a deprecated input journal record")
		case events.HandoffUser:
			require.NotNil(t, event.Agent)
			require.Equal(t, d.facts.SessionID, event.Agent.SessionID)
			written = append(written, payload)
		case agent.DialogueUser:
			rows[payload.InputID] = append(rows[payload.InputID], event)
			if slices.Contains(externalIDs, payload.NativeItemID) {
				external = append(external, event)
			}
		}
	}
	checkIndependentClaudeUsers(t, external, d.facts.SessionID, externalIDs)
	for _, event := range external {
		require.True(t, slices.ContainsFunc(public, func(item events.SessionEvent) bool {
			return item.EventID == event.EventID && reflect.DeepEqual(item.Payload(), event.Payload())
		}), "committed independent human fact is missing from public history")
	}
	require.Empty(t, session.Recovery.InputJournalHead)
	var attempts []string
	writtenIndex := 0
	for index, expected := range d.claudeInputs {
		if expected.local {
			require.Len(t, rows[expected.input.InputID], 1)
		} else {
			require.Less(t, writtenIndex, len(written))
			require.Equal(t, expected.input.Content, written[writtenIndex].Content)
			writtenIndex++
		}
		if !expected.local && !expected.native {
			require.Empty(t, rows[expected.input.InputID], "unverified echo must not synthesize a public user row")
			if wire != nil {
				require.NotEmpty(t, wire[index].ID)
				require.NotContains(t, attempts, wire[index].ID)
				attempts = append(attempts, wire[index].ID)
			}
			continue
		}
		require.Len(t, rows[expected.input.InputID], 1)
		event := rows[expected.input.InputID][0]
		row := event.Payload().(agent.DialogueUser)
		require.Equal(t, expected.input.Content, row.Content)
		require.Equal(t, d.facts.SessionID, row.Root)
		require.True(t, row.CountsAsMainlineHuman())
		require.NotEmpty(t, row.Link)
		require.NotContains(t, attempts, row.Link)
		attempts = append(attempts, row.Link)
		if wire != nil {
			require.Equal(t, wire[index].ID, row.Link)
		}
		if expected.local {
			require.Equal(t, agent.DialogueUserSourceLocal, row.Source)
			require.Equal(t, "written", row.Evidence)
		} else {
			require.Equal(t, agent.DialogueUserSourceNative, row.Source)
			require.Equal(t, row.Link, row.NativeItemID)
		}
		require.True(t, slices.ContainsFunc(public, func(projected events.SessionEvent) bool {
			return projected.EventID == event.EventID && reflect.DeepEqual(projected.Payload(), event.Payload())
		}), "committed user event %d is missing from the public projection", index+1)
	}
	require.Len(t, written, writtenIndex)
}
