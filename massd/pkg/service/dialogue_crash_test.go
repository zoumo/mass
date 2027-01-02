package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

const (
	dialogueCrashID = "5ce8eab0-32eb-4ffe-8f41-47a96c1d66d2"
	dialogueFactID  = "88de3f31-b546-49ea-8b00-623ddeb394f4"
)

type dialogueSubmitter struct {
	runtime.Session
	factID string
	sent   func(agent.UserSubmitRequest)
}

func (peer dialogueSubmitter) SubmitUserInput(_ context.Context, request agent.UserSubmitRequest) (agent.UserSubmitResult, error) {
	peer.sent(request)
	factID := peer.factID
	if factID == "" {
		factID = uuid.NewString()
	}
	return agent.UserSubmitResult{
		Receipt: agent.InputReceipt{Result: agent.InputApplied, Acceptance: agent.Acceptance{Sent: new(true)}},
		Submitted: &agent.InputSubmittedFact{
			Type: "input.submitted", Source: "local", EventID: factID, Root: "native",
			InputID: request.InputID, AttemptID: request.AttemptID, Purpose: request.Purpose,
			Evidence: agent.UserSubmitEvidenceWritten,
		},
	}, nil
}

func TestDialogueSurvivesControlledProcessKill(t *testing.T) {
	const childEnv = "MASS_TEST_USER_HISTORY_KILL_DIR"
	if dir := os.Getenv(childEnv); dir != "" {
		runDialogueKillChild(t, dir, os.Getenv("MASS_TEST_USER_HISTORY_BACKEND"), os.Getenv("MASS_TEST_USER_HISTORY_BOUNDARY"))
		t.Fatal("child must be interrupted")
	}
	for _, backendName := range []string{"file", "sqlite"} {
		for _, boundary := range []string{"before_write", "after_write", "after_history_stage", "after_history_commit", "after_publish"} {
			t.Run(backendName+"/"+boundary, func(t *testing.T) {
				dir := t.TempDir()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				binary, err := os.Executable()
				require.NoError(t, err)
				child := exec.CommandContext(ctx, binary, "-test.run=^TestDialogueSurvivesControlledProcessKill$")
				child.Env = append(os.Environ(), childEnv+"="+dir, "MASS_TEST_USER_HISTORY_BACKEND="+backendName, "MASS_TEST_USER_HISTORY_BOUNDARY="+boundary)
				var output strings.Builder
				child.Stdout, child.Stderr = &output, &output
				require.NoError(t, child.Start())
				t.Cleanup(func() {
					if child.ProcessState == nil {
						_ = child.Process.Kill()
						_ = child.Wait()
					}
				})
				reached := false
				for ctx.Err() == nil {
					marker, readErr := os.ReadFile(filepath.Join(dir, "boundary"))
					if readErr == nil && string(marker) == boundary {
						reached = true
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !reached {
					_ = child.Process.Kill()
					_ = child.Wait()
					t.Fatalf("child did not reach %s: %s", boundary, output.String())
				}
				require.NoError(t, child.Process.Kill())
				var killed *exec.ExitError
				require.ErrorAs(t, child.Wait(), &killed)

				meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
				require.NoError(t, err)
				defer meta.Close()
				history, err := eventfile.Open(dir, false)
				require.NoError(t, err)
				defer history.Close()
				svc := NewWithOptions(meta, history, nil, Options{})
				require.NoError(t, svc.Prepare(t.Context()))
				require.NoError(t, svc.Prepare(t.Context()))
				session, err := svc.GetSession(resource.SessionRef{Namespace: "demo", Name: "review"})
				require.NoError(t, err)
				require.Equal(t, dialogueCrashID, session.Metadata.UID)
				require.Equal(t, dialogueCrashID, session.Status.SessionID)
				require.Equal(t, "native", session.Status.NativeID)
				seen, err := svc.readDialogue(session)
				require.NoError(t, err)
				require.Empty(t, seen.inputs, "new Prompts must not write a deduplication ledger")
				require.Empty(t, session.Recovery.InputJournalHead)
				sent, sentErr := os.ReadFile(filepath.Join(dir, "native-write"))
				if boundary == "before_write" {
					require.ErrorIs(t, sentErr, os.ErrNotExist)
				} else {
					require.NoError(t, sentErr)
					require.Equal(t, "question", string(sent))
				}
				ref := resource.SessionRef{SessionID: session.Status.SessionID}
				input := runtime.Input{InputID: "question", Content: []agent.ContentBlock{events.Text("the original")}}
				receipt, err := svc.SendPrompt(t.Context(), ref, input)
				byNative := resource.SessionRef{NativeID: session.Status.NativeID}
				v7Receipt, v7Err := svc.SendPromptV7(t.Context(), byNative, runtime.PromptInput{InputID: input.InputID, Content: input.Content}, nil)
				require.Equal(t, receipt, v7Receipt)
				for _, denied := range []error{err, v7Err} {
					var problem *runtime.OperationError
					require.ErrorAs(t, denied, &problem)
					require.Equal(t, "session_resume_required", problem.Reason)
				}
				require.Equal(t, "question", receipt.InputID)
				require.Equal(t, new(false), receipt.Acceptance.Sent)
				if boundary == "after_history_stage" || boundary == "after_history_commit" || boundary == "after_publish" {
					require.Len(t, seen.rows, 1)
					require.Eventually(t, func() bool {
						page, readErr := svc.ListHistoryEvents(ref, store.HistoryQuery{Order: store.HistoryOrderAsc})
						return readErr == nil && len(page.Events) == 1 && page.Events[0].EventID == dialogueFactID &&
							page.Events[0].Type() == events.DialogueUserType && page.SyncedEventID != nil && *page.SyncedEventID == dialogueFactID
					}, 5*time.Second, 10*time.Millisecond)
				} else {
					require.Empty(t, seen.rows)
				}
				input.Content = []agent.ContentBlock{events.Text("not the original")}
				_, err = svc.SendPrompt(t.Context(), ref, input)
				require.ErrorContains(t, err, "input_identity_conflict")
				_, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"input.intent"}})
				require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			})
		}
	}
}

func runDialogueKillChild(t *testing.T, dir, backendName, boundary string) {
	meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
	require.NoError(t, err)
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	session, err := meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native", State: "offline"},
		Recovery: resource.SessionRecovery{RuntimeUID: uuid.NewString()},
	})
	require.NoError(t, err)
	stop := make(chan struct{})
	checkpoint := func(point string) {
		if point == boundary {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "boundary"), []byte(point), 0o600))
			<-stop
		}
	}
	wrapped := retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
		last, err := history.Append(id, batch)
		switch batch[0].Payload().(type) {
		case events.UserSubmission:
			require.NoError(t, err)
			checkpoint("after_history_stage")
		case agent.DialogueUser:
			require.NoError(t, err)
			checkpoint("after_history_commit")
		default:
			require.False(t, batch[0].Private(), "plain no-echo Prompt must not write intent or receipt records")
		}
		return last, err
	}}
	peer := dialogueSubmitter{factID: dialogueFactID, sent: func(request agent.UserSubmitRequest) {
		checkpoint("before_write")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "native-write"), []byte(request.InputID), 0o600))
		checkpoint("after_write")
	}}
	svc := NewWithOptions(meta, wrapped, nil, Options{})
	lane := &lane{session: session, ledger: &dialogueState{}, binding: &sessionBinding{Session: peer}, queue: newDeliveryQueue(4), done: make(chan struct{})}
	run := &runBinding{}
	subscription, err := svc.SubscribeEvents(resource.SessionRef{SessionID: dialogueCrashID})
	require.NoError(t, err)
	go svc.process(t.Context(), run, lane)
	_, err = svc.submitDialogue(t.Context(), lane, session, runtime.Input{
		InputID: "question", Purpose: agent.UserInputPurposeUser, Content: []agent.ContentBlock{events.Text("the original")},
	})
	require.NoError(t, err)
	observed := <-subscription.Events()
	require.Equal(t, dialogueFactID, observed.EventID)
	checkpoint("after_publish")
}
