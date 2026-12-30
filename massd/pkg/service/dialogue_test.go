package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestNativeDialogueUsesOccurrenceNotTextOrClaimedClientID(t *testing.T) {
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	defer history.Close()
	svc := NewWithOptions(nil, history, nil, Options{})
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review", Generation: 1},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
		Recovery: resource.SessionRecovery{RuntimeUID: "runtime-owner"},
	}
	var writes []agent.UserSubmitRequest
	peer := dialogueSubmitter{sent: func(request agent.UserSubmitRequest) { writes = append(writes, request) }}
	active := &lane{session: session, binding: &sessionBinding{Session: peer}, queue: newDeliveryQueue(10)}
	nativeObservation := func(item, clientID, body, origin string) events.SessionEvent {
		base := dialogueBase(session, uuid.NewString(), nativeItemKey("native", item))
		native := agent.Event{
			EventID: base.EventID, SessionID: "native", ItemID: item, Time: base.Time,
			Payload: agent.UserMessage{MessageID: item, Content: []agent.ContentBlock{events.Text(body)}},
			Meta: map[string]any{"codex": map[string]any{
				"itemId": item, "turnId": "turn", "clientId": clientID, "method": origin,
			}},
		}
		return events.NewUserObservation(base, events.NewSource(), native)
	}

	remote, err := svc.observeUser(active, nativeObservation("remote", "", "same", "item/completed"))
	require.NoError(t, err)
	require.Equal(t, 0, len(writes))
	require.Equal(t, agent.DialogueUserKindUnverified, remote.Payload().(agent.DialogueUser).Kind)

	input := runtime.Input{InputID: "first", Purpose: agent.UserInputPurposeUser, Content: []agent.ContentBlock{events.Text("same")}}
	first, err := svc.submitDialogue(t.Context(), active, session, input)
	require.NoError(t, err)
	retry, err := svc.submitDialogue(t.Context(), active, session, input)
	require.NoError(t, err)
	require.Equal(t, first, retry)
	require.Len(t, writes, 1)
	projected, err := svc.deliverSubmitted(active, *active.queueEntryForTest(t).submitted)
	require.NoError(t, err)
	require.Equal(t, agent.DialogueUserSourceLocal, projected.Payload().(agent.DialogueUser).Source)

	claim, err := svc.observeUser(active, nativeObservation("native-claim", writes[0].AttemptID, "same", "item/completed"))
	require.NoError(t, err)
	row := claim.Payload().(agent.DialogueUser)
	require.Equal(t, agent.DialogueUserKindUnverified, row.Kind)
	require.Empty(t, row.AliasOf)
	require.Empty(t, row.InputID)
	require.NotEqual(t, remote.ItemID, claim.ItemID)
	require.NotEqual(t, projected.ItemID, claim.ItemID)

	replayed, err := svc.observeUser(active, nativeObservation("remote", "", "same", "thread/turns/list"))
	require.NoError(t, err)
	require.Nil(t, replayed)
	revised, err := svc.observeUser(active, nativeObservation("remote", "", "updated old page", "thread/turns/list"))
	require.NoError(t, err)
	require.Equal(t, remote.ItemID, revised.ItemID)
	require.True(t, revised.Payload().(agent.DialogueUser).Revision)

	input.InputID = "second"
	_, err = svc.submitDialogue(t.Context(), active, session, input)
	require.NoError(t, err)
	require.Len(t, writes, 2)
	require.NotEqual(t, writes[0].AttemptID, writes[1].AttemptID)
	second, err := svc.deliverSubmitted(active, *active.queueEntryForTest(t).submitted)
	require.NoError(t, err)
	require.NotEqual(t, projected.ItemID, second.ItemID)
	require.Eventually(t, func() bool {
		page, err := history.ListHistory(session.Status.SessionID, store.HistoryQuery{Order: store.HistoryOrderAsc})
		return err == nil && len(page.Events) == 4 && page.Events[0].EventID == revised.EventID
	}, 5*time.Second, 10*time.Millisecond)
}

func (lane *lane) queueEntryForTest(t *testing.T) delivery {
	t.Helper()
	select {
	case entry := <-lane.queue.items:
		return entry
	default:
		t.Fatal("SDK submission has no ordered projection")
		return delivery{}
	}
}

type retainedDialogueRecord []agent.ContentBlock

func (record retainedDialogueRecord) UserContent() []agent.ContentBlock { return record }

func TestClaudeRetainedDialogueProjectsRecordBeforeSerialization(t *testing.T) {
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	defer history.Close()
	svc := NewWithOptions(nil, history, nil, Options{})
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
		Recovery: resource.SessionRecovery{RuntimeUID: "runtime-owner"},
	}
	active := &lane{session: session}
	record := retainedDialogueRecord{events.Text("first block"), events.Text("second block")}
	for index, block := range record {
		base := dialogueBase(session, uuid.NewString(), uuid.NewString())
		source := events.NewSource()
		native := agent.Event{
			EventID: base.EventID, ItemID: base.ItemID, SessionID: "native", Time: base.Time,
			Payload: agent.UserMessage{MessageID: "native-record", Content: []agent.ContentBlock{block}},
			Meta:    map[string]any{"claude": map[string]any{"uuid": "native-record", "origin": "recovery", "userRecord": record}},
		}
		row, err := svc.observeUser(active, events.NewUserObservation(base, source, native))
		require.NoError(t, err)
		if index == 0 {
			require.NotNil(t, row)
			require.Equal(t, []agent.ContentBlock(record), row.Payload().(agent.DialogueUser).Content)
		} else {
			require.Nil(t, row)
		}
	}
}
