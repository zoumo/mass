package recordingtest

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

func TestBehaviorClaudeHistoryRejectsMissingOrMisattributedTurns(t *testing.T) {
	const nativeID = "native-thread"
	first := behaviorInput("first question").WithID()
	second := behaviorInput("second question").WithID()
	inputs := []behaviorClaudeInput{{input: first, local: true}, {input: second, local: true}}
	replies := []string{"first answer", "second answer"}
	user := func(index int) agent.DialogueUser {
		input := inputs[index].input
		return agent.DialogueUser{
			Key: input.InputID, Root: nativeID, Source: agent.DialogueUserSourceLocal, Kind: agent.DialogueUserKindHuman,
			Evidence: string(agent.UserSubmitEvidenceWritten), Content: input.Content, InputID: input.InputID,
		}
	}
	firstUser, secondUser := user(0), user(1)
	firstReply := events.AgentMessage{MessageID: "reply-1", Content: []agent.ContentBlock{events.Text(replies[0])}}
	secondReply := events.AgentMessage{MessageID: "reply-2", Content: []agent.ContentBlock{events.Text(replies[1])}}
	wrongSource, wrongInput, wrongContent := secondUser, secondUser, secondUser
	wrongSource.Source = agent.DialogueUserSourceNative
	wrongInput.InputID = first.InputID
	wrongContent.Content = first.Content
	unattributed := secondUser
	unattributed.Source, unattributed.Kind, unattributed.Origin = agent.DialogueUserSourceNative, agent.DialogueUserKindUnverified, "live"
	for _, test := range []struct {
		name    string
		payload []events.Payload
		fails   bool
	}{
		{"complete", []events.Payload{firstUser, firstReply, secondUser, secondReply}, false},
		{"missing first", []events.Payload{firstReply, secondUser, secondReply}, true},
		{"missing last", []events.Payload{firstUser, firstReply, secondReply}, true},
		{"missing all", []events.Payload{firstReply, secondReply}, true},
		{"duplicate", []events.Payload{firstUser, firstReply, secondUser, secondUser, secondReply}, true},
		{"wrong user order", []events.Payload{secondUser, firstReply, firstUser, secondReply}, true},
		{"reply before its user", []events.Payload{firstUser, firstReply, secondReply, secondUser}, true},
		{"wrong source", []events.Payload{firstUser, firstReply, wrongSource, secondReply}, true},
		{"wrong input id", []events.Payload{firstUser, firstReply, wrongInput, secondReply}, true},
		{"wrong content", []events.Payload{firstUser, firstReply, wrongContent, secondReply}, true},
		{"extra unattributed echo", []events.Payload{firstUser, firstReply, unattributed, secondUser, secondReply}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sessionID := uuid.NewString()
			var history []events.SessionEvent
			for _, payload := range test.payload {
				event, err := events.NewEvent(events.EventBase{
					EventID: uuid.NewString(), ItemID: uuid.NewString(), Time: time.Now(),
					Namespace: "default", SessionName: "behavior", SessionID: sessionID,
				}, payload, events.Source{})
				require.NoError(t, err)
				history = append(history, event)
			}
			messages, err := compareBehaviorClaudeHistory(history, nativeID, inputs, replies)
			if test.fails {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []behaviorMessage{{Role: "assistant", Text: replies[0]}, {Role: "assistant", Text: replies[1]}}, messages)
		})
	}
}
