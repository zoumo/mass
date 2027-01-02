package service

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

func (s *Service) writeInputJournal(session resource.Session, entry events.InputJournal) (string, error) {
	base := dialogueBase(session, uuid.NewString(), entry.Request.InputID)
	if entry.Submitted != nil {
		base.Agent = &events.AgentOrigin{RuntimeName: session.Spec.RuntimeRef, SessionID: entry.NativeID}
	}
	return base.EventID, s.commitDialogueFact(base, entry)
}

func TestPromptV7RetainsObservedEvidenceWhenHistoryCannotCommit(t *testing.T) {
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, history.Close()) })
	meta, session := storedDialogueSession(t, resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
	})
	resultFailure := errors.New("fixture result commit failure")
	svc := NewWithOptions(meta, retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
		if _, ok := batch[0].Payload().(events.HandoffUser); ok {
			return nil, resultFailure
		}
		return history.Append(id, batch)
	}}, nil, Options{})
	var dispatches int
	active := &lane{
		session: session, ledger: &dialogueState{}, queue: newDeliveryQueue(4),
		binding: &sessionBinding{Session: dialogueOverloadSubmitter{dialogueSubmitter: dialogueSubmitter{sent: func(agent.UserSubmitRequest) { dispatches++ }}, withoutFact: true}},
	}
	input := runtime.Input{InputID: "observed", Purpose: agent.UserInputPurposeUser, Content: []agent.ContentBlock{events.Text("review")}}
	key, pending, _, err := svc.prompts.begin(session, input, time.Now())
	require.NoError(t, err)
	require.True(t, pending)
	receipt, err := svc.submitDialogue(t.Context(), active, session, input)
	require.ErrorContains(t, err, "input_history_not_committed")
	svc.prompts.finish(key, receipt, err, time.Now())
	require.Equal(t, "observed", receipt.InputID)
	require.Equal(t, new(true), receipt.Acceptance.Sent)

	replay, err := svc.SendPromptV7(t.Context(), resource.SessionRef{NativeID: "native"}, runtime.PromptInput{InputID: input.InputID, Content: input.Content}, nil)
	require.ErrorContains(t, err, "input_history_not_committed")
	require.Equal(t, "observed", replay.InputID)
	require.Equal(t, new(true), replay.Acceptance.Sent, "history failure must not erase the observed result")
	require.Equal(t, 1, dispatches)
}

func TestPromptRetryIgnoresLegacyIntentAndDoesNotOpenNativeSession(t *testing.T) {
	release := make(chan struct{})
	close(release)
	driver := &plainResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		release:            release,
		failure:            runtime.ErrResourcesReleased,
	}
	svc, ctx := newProcessService(t, driver, nil)
	session, err := svc.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "unresolved"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native", State: "offline"},
		Recovery: serviceTestRecovery(t, svc),
	})
	require.NoError(t, err)
	input := runtime.Input{InputID: "unconfirmed", Content: []agent.ContentBlock{events.Text("original")}}
	head, err := svc.writeInputJournal(session, events.InputJournal{
		Request: agent.UserSubmitRequest{
			InputID: input.InputID, AttemptID: uuid.NewString(),
			Purpose: agent.UserInputPurposeUser, Original: input.Content,
		},
		NativeID: session.Status.NativeID, Generation: session.Metadata.Generation,
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: session.Status.SessionID}
	_, err = svc.sessionStatus(ref, func(current *resource.Session) { current.Recovery.InputJournalHead = head })
	require.NoError(t, err)

	result, err := svc.SendPrompt(ctx, ref, input)
	require.Zero(t, driver.opens.Load())
	var problem *runtime.OperationError
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "session_resume_required", problem.Reason)
	require.Equal(t, input.InputID, result.InputID)
	_, err = svc.ResumeSession(ctx, ref)
	require.Error(t, err)
	require.EqualValues(t, 1, driver.opens.Load(), "resume must not consult a previous prompt receipt")
}

func TestPromptDoesNotTreatOldEventPrefixAsDeduplicationLedger(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, snapshot := range []string{"empty", "short", "unused"} {
			t.Run(backendName+"/"+snapshot, func(t *testing.T) {
				dir := t.TempDir()
				meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
				require.NoError(t, err)
				defer meta.Close()
				before, err := eventfile.Open(filepath.Join(dir, "before"), false)
				require.NoError(t, err)
				defer before.Close()
				after, err := eventfile.Open(filepath.Join(dir, "after"), false)
				require.NoError(t, err)
				defer after.Close()
				session, err := meta.CreateSession(resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
					Spec:     resource.SessionSpec{RuntimeRef: "agent"},
					Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native", State: "offline"},
					Recovery: resource.SessionRecovery{RuntimeUID: uuid.NewString()},
				})
				require.NoError(t, err)
				if snapshot == "short" {
					event, err := events.NewEvent(dialogueBase(session, uuid.NewString(), "first"), events.AgentMessage{
						MessageID: "first", Content: []events.ContentBlock{events.Text("before input")},
					}, events.NewSource())
					require.NoError(t, err)
					for _, history := range []*eventfile.Store{before, after} {
						_, err := history.Append(session.Status.SessionID, []events.SessionEvent{event})
						require.NoError(t, err)
					}
				}
				var writes int
				attach := func(r resource.Session) *lane {
					return &lane{session: r, ledger: &dialogueState{}, queue: newDeliveryQueue(4), binding: &sessionBinding{Session: dialogueSubmitter{
						sent: func(agent.UserSubmitRequest) { writes++ },
					}}}
				}
				input := runtime.Input{InputID: "same-request", Purpose: agent.UserInputPurposeUser, Content: []agent.ContentBlock{events.Text("same")}}
				if snapshot != "unused" {
					original := NewWithOptions(meta, after, nil, Options{})
					_, err := original.submitDialogue(t.Context(), attach(session), session, input)
					require.NoError(t, err)
					require.Equal(t, 1, writes)
				}
				restarted := NewWithOptions(meta, before, nil, Options{})
				session, err = restarted.GetSession(resource.SessionRef{SessionID: dialogueCrashID})
				require.NoError(t, err)
				_, err = restarted.submitDialogue(t.Context(), attach(session), session, input)
				require.NoError(t, err)
				require.NoError(t, restarted.Prepare(t.Context()))
				if snapshot == "unused" {
					require.Equal(t, 1, writes)
				} else {
					require.Equal(t, 2, writes)
				}
			})
		}
	}
}

func TestNativeDialogueUsesOccurrenceNotTextOrClaimedClientID(t *testing.T) {
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	defer history.Close()
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review", Generation: 1},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Recovery: resource.SessionRecovery{RuntimeUID: "runtime-owner"},
	}
	meta, session := storedDialogueSession(t, session)
	svc := NewWithOptions(meta, history, nil, Options{})
	var writes []agent.UserSubmitRequest
	peer := dialogueSubmitter{sent: func(request agent.UserSubmitRequest) { writes = append(writes, request) }}
	active := &lane{session: session, ledger: &dialogueState{}, binding: &sessionBinding{Session: peer}, queue: newDeliveryQueue(10)}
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

	remote, err := commitTestObservation(svc, active, nativeObservation("remote", "", "same", "item/completed"))
	require.NoError(t, err)
	require.Empty(t, writes)
	require.Equal(t, agent.DialogueUserKindUnverified, remote.Payload().(agent.DialogueUser).Kind)

	input := runtime.Input{InputID: "first", Purpose: agent.UserInputPurposeUser, Content: []agent.ContentBlock{events.Text("same")}}
	_, err = svc.submitDialogue(t.Context(), active, session, input)
	require.NoError(t, err)
	require.Len(t, writes, 1)
	projected, err := commitTestSubmission(svc, active, *dequeueDialogueForTest(t, active).submitted)
	require.NoError(t, err)
	require.Equal(t, agent.DialogueUserSourceLocal, projected.Payload().(agent.DialogueUser).Source)

	claim, err := commitTestObservation(svc, active, nativeObservation("native-claim", writes[0].AttemptID, "same", "item/completed"))
	require.NoError(t, err)
	row := claim.Payload().(agent.DialogueUser)
	require.Equal(t, agent.DialogueUserKindUnverified, row.Kind)
	require.Empty(t, row.AliasOf)
	require.Empty(t, row.InputID)
	require.NotEqual(t, remote.ItemID, claim.ItemID)
	require.NotEqual(t, projected.ItemID, claim.ItemID)

	replayed, err := commitTestObservation(svc, active, nativeObservation("remote", "", "same", "thread/turns/list"))
	require.NoError(t, err)
	require.Nil(t, replayed)
	revised, err := commitTestObservation(svc, active, nativeObservation("remote", "", "updated old page", "thread/turns/list"))
	require.NoError(t, err)
	require.Equal(t, remote.ItemID, revised.ItemID)
	require.True(t, revised.Payload().(agent.DialogueUser).Revision)

	input.InputID = "second"
	_, err = svc.submitDialogue(t.Context(), active, session, input)
	require.NoError(t, err)
	require.Len(t, writes, 2)
	require.NotEqual(t, writes[0].AttemptID, writes[1].AttemptID)
	second, err := commitTestSubmission(svc, active, *dequeueDialogueForTest(t, active).submitted)
	require.NoError(t, err)
	require.NotEqual(t, projected.ItemID, second.ItemID)
	require.Eventually(t, func() bool {
		page, err := history.ListHistory(session.Status.SessionID, store.HistoryQuery{Order: store.HistoryOrderAsc})
		return err == nil && len(page.Events) == 4 && page.Events[0].EventID == revised.EventID
	}, 5*time.Second, 10*time.Millisecond)
}

func storedDialogueSession(t *testing.T, session resource.Session) (metastore.MetaStore, resource.Session) {
	t.Helper()
	meta, err := backend.Open(t.TempDir(), metastore.Config{}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	session.Metadata.Generation = 0
	session.Status.State = "offline"
	saved, err := meta.CreateSession(session)
	require.NoError(t, err)
	return meta, saved
}

func commitTestObservation(svc *Service, active *lane, observed events.SessionEvent) (*events.SessionEvent, error) {
	event, history, err := svc.prepareUserObservation(active, observed, "")
	return commitTestProjection(svc, event, history, err)
}

func commitTestSubmission(svc *Service, active *lane, entry events.InputJournal) (*events.SessionEvent, error) {
	event, history, err := svc.prepareSubmitted(active, entry)
	return commitTestProjection(svc, event, history, err)
}

func commitTestProjection(svc *Service, event *events.SessionEvent, history *dialogueHistory, err error) (*events.SessionEvent, error) {
	if err != nil || event == nil {
		return event, err
	}
	if err := svc.commitHistory(*event); err != nil {
		return nil, err
	}
	row := event.Payload().(agent.DialogueUser)
	history.rows[row.Key] = row
	return event, nil
}

func dequeueDialogueForTest(t *testing.T, active *lane) delivery {
	t.Helper()
	select {
	case entry := <-active.queue.items:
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
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
		Recovery: resource.SessionRecovery{RuntimeUID: "runtime-owner"},
	}
	active := &lane{session: session, ledger: &dialogueState{}}
	record := retainedDialogueRecord{events.Text("first block"), events.Text("second block")}
	for index, block := range record {
		base := dialogueBase(session, uuid.NewString(), uuid.NewString())
		source := events.NewSource()
		native := agent.Event{
			EventID: base.EventID, ItemID: base.ItemID, SessionID: "native", Time: base.Time,
			Payload: agent.UserMessage{MessageID: "native-record", Content: []agent.ContentBlock{block}},
			Meta:    map[string]any{"claude": map[string]any{"uuid": "native-record", "origin": "recovery", "userRecord": record}},
		}
		row, err := commitTestObservation(svc, active, events.NewUserObservation(base, source, native))
		require.NoError(t, err)
		if index == 0 {
			require.NotNil(t, row)
			require.Equal(t, []agent.ContentBlock(record), row.Payload().(agent.DialogueUser).Content)
			require.Equal(t, &events.AgentOrigin{RuntimeName: "agent", SessionID: "native"}, row.Agent)
		} else {
			require.Nil(t, row)
		}
	}
}

func TestRecoveredDialoguePreservesObservationOrigin(t *testing.T) {
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, history.Close()) })
	svc := NewWithOptions(nil, history, nil, Options{})
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "work", Generation: 1},
		Spec:     resource.SessionSpec{RuntimeRef: "first"},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
		Recovery: resource.SessionRecovery{RuntimeUID: "first-owner"},
	}
	var wantIDs []string
	for _, inputID := range []string{"old-format", "with-origin"} {
		request := agent.UserSubmitRequest{
			InputID: inputID, AttemptID: uuid.NewString(), Purpose: agent.UserInputPurposeUser,
			Original: []agent.ContentBlock{events.Text(inputID)},
		}
		result, err := (dialogueSubmitter{sent: func(agent.UserSubmitRequest) {}}).SubmitUserInput(t.Context(), request)
		require.NoError(t, err)
		entry := events.InputJournal{
			Request: request, NativeID: session.Status.NativeID, Generation: session.Metadata.Generation,
			Result: &result.Receipt, Submitted: result.Submitted,
		}
		wantIDs = append(wantIDs, result.Submitted.EventID)
		if inputID == "old-format" {
			event, err := events.NewEvent(dialogueBase(session, uuid.NewString(), inputID), entry, events.Source{})
			require.NoError(t, err)
			_, err = history.Append(session.Status.SessionID, []events.SessionEvent{event})
			require.NoError(t, err)
			continue
		}
		_, err = svc.writeInputJournal(session, entry)
		require.NoError(t, err)
	}
	session.Recovery.Previous = map[string]resource.SessionTarget{
		"first": {NativeID: session.Status.NativeID, RuntimeUID: session.Recovery.RuntimeUID},
	}
	session.Spec.RuntimeRef = "second"
	session.Status.NativeID = "new-native"
	session.Recovery.RuntimeUID = "second-owner"
	require.NoError(t, svc.recoverDialogue(session))
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		page, err := history.ListHistory(session.Status.SessionID, store.HistoryQuery{})
		assert.NoError(check, err)
		if assert.Len(check, page.Events, 2) {
			assert.Equal(check, wantIDs[0], page.Events[0].EventID)
			assert.Nil(check, page.Events[0].Agent)
			assert.Equal(check, wantIDs[1], page.Events[1].EventID)
			assert.Equal(check, &events.AgentOrigin{RuntimeName: "first", SessionID: "native"}, page.Events[1].Agent)
		}
	}, 3*time.Second, 10*time.Millisecond)
}

func TestUnverifiedDialogueReceiptRacesKeepSeparateOccurrences(t *testing.T) {
	for _, echoFirst := range []bool{true, false} {
		name := "receipt-before-native"
		if echoFirst {
			name = "native-before-receipt"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			history, err := eventfile.Open(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, history.Close()) })
			session := resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "review", Generation: 1},
				Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent"},
				Recovery: resource.SessionRecovery{RuntimeUID: "runtime-owner"},
			}
			meta, session := storedDialogueSession(t, session)
			svc := NewWithOptions(meta, history, nil, Options{})
			input := runtime.Input{InputID: "same-question", Purpose: agent.UserInputPurposeUser, Content: []agent.ContentBlock{events.Text("same")}}
			active := &lane{session: session, ledger: &dialogueState{}, queue: newDeliveryQueue(2)}
			var nativeEvent *events.SessionEvent
			observe := func(request agent.UserSubmitRequest, item, mode, method string) *events.SessionEvent {
				base := dialogueBase(session, uuid.NewString(), "")
				native := agent.Event{
					EventID: base.EventID, SessionID: session.Status.NativeID, ItemID: item, Time: base.Time,
					Payload: agent.UserMessage{MessageID: item, Content: input.Content},
					Meta: map[string]any{"codex": map[string]any{
						"clientId": request.AttemptID, "turnId": "same-turn", "historyMode": mode, "method": method,
					}},
				}
				result, err := commitTestObservation(svc, active, events.NewUserObservation(base, events.NewSource(), native))
				require.NoError(t, err)
				return result
			}
			var dispatched agent.UserSubmitRequest
			active.binding = &sessionBinding{Session: dialogueSubmitter{sent: func(request agent.UserSubmitRequest) {
				dispatched = request
				if echoFirst {
					nativeEvent = observe(request, "live-id", "legacy", "item/completed")
				}
			}}}
			receipt, err := svc.submitDialogue(t.Context(), active, session, input)
			require.NoError(t, err)
			require.Equal(t, input.InputID, receipt.InputID)
			local, err := commitTestSubmission(svc, active, *dequeueDialogueForTest(t, active).submitted)
			require.NoError(t, err)
			require.NotNil(t, local)
			if !echoFirst {
				nativeEvent = observe(dispatched, "live-id", "legacy", "item/completed")
			}
			recompiled := observe(dispatched, "item-1", "legacy", "thread/read")
			for _, observation := range []*events.SessionEvent{nativeEvent, recompiled} {
				require.NotNil(t, observation)
				row := observation.Payload().(agent.DialogueUser)
				require.Equal(t, input.Content, row.Content)
				require.Equal(t, agent.DialogueUserKindUnverified, row.Kind)
				require.Empty(t, row.AliasOf)
				require.Empty(t, row.InputID)
				require.NotEqual(t, local.ItemID, observation.ItemID)
			}
			require.NotEqual(t, nativeEvent.ItemID, recompiled.ItemID)
			require.Nil(t, observe(dispatched, "item-1", "legacy", "thread/read"), "the same retained occurrence is not a new row")
			require.NoError(t, history.Close())
			reopened, err := eventfile.Open(dir, false)
			require.NoError(t, err)
			defer reopened.Close()
			restarted := NewWithOptions(nil, reopened, nil, Options{})
			require.NoError(t, restarted.recoverDialogue(session))
			want := []string{local.EventID, nativeEvent.EventID, recompiled.EventID}
			if echoFirst {
				want[0], want[1] = want[1], want[0]
			}
			require.Eventually(t, func() bool {
				page, err := reopened.ListHistory(session.Status.SessionID, store.HistoryQuery{Order: store.HistoryOrderAsc})
				return err == nil && len(page.Events) == len(want) &&
					page.Events[0].EventID == want[0] && page.Events[1].EventID == want[1] && page.Events[2].EventID == want[2]
			}, 3*time.Second, 10*time.Millisecond)
		})
	}
}
