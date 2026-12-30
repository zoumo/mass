package componentintegration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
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
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestTicket14ExplicitInputDurableReopenAndNativeLoadNeverReplay(t *testing.T) {
	bin := filepath.Join(root, "ticket14-recovery-peer")
	linkFixture(t, bin, "ticket14-recovery-peer")
	binary, err := os.ReadFile(bin)
	require.NoError(t, err)
	t.Logf("owned recovery peer sha256=%x", sha256.Sum256(binary))
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			work, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			native := t.TempDir()
			config := t.TempDir()
			key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(work, "-")
			project := filepath.Join(config, "projects", key)
			require.NoError(t, os.MkdirAll(project, 0o700))
			var id, nativeID string
			var ref resource.SessionRef
			env := map[string]string{"PEER_KIND": kind, "PEER_DIR": native, "WORK_DIR": work, "CLAUDE_CONFIG_DIR": config, "SAVED_TRANSCRIPT_DIR": project}
			runtimeResource := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(env)}}}}
			// Close and reopen BOTH file authorities and the Service, not just a
			// driver in the same registry. Native saved history survives separately.
			open := func(dir string, create bool) (*service.Service, func()) {
				meta, e := backend.Open(dir, metastore.Config{Backend: "file"}, false)
				require.NoError(t, e)
				closeMeta := sync.OnceFunc(func() { assert.NoError(t, meta.Close(), "close metadata authority") })
				t.Cleanup(closeMeta)
				history, e := eventfile.Open(dir, false)
				require.NoError(t, e)
				closeHistory := sync.OnceFunc(func() { assert.NoError(t, history.Close(), "close event authority") })
				t.Cleanup(closeHistory)

				svc := service.NewWithOptions(
					meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": claude.Factory{}, "codex": codex.Factory{}}),
					service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
				)
				closeService := sync.OnceFunc(func() {
					cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					assert.NoError(t, svc.Shutdown(cleanup), "shutdown owned Service")
				})
				t.Cleanup(closeService)
				closeOwned := func() {
					closeService()
					closeHistory()
					closeMeta()
				}
				if create {
					_, e = svc.CreateRuntime(runtimeResource)
					require.NoError(t, e)
				}
				_, e = svc.StartRuntime(fixture.Context(t), "agent")
				require.NoError(t, e)
				return svc, closeOwned
			}
			waitHistory := func(svc *service.Service, n int) store.HistoryPage {
				var page store.HistoryPage
				var session resource.Session
				require.Eventually(t, func() bool {
					page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
					if err != nil || len(page.Events) != n {
						return false
					}
					session, err = svc.GetSession(ref)
					return err == nil && session.Status.State == events.Idle
				}, 5*time.Second, 10*time.Millisecond, "expected %d durable answers and idle", n)
				return page
			}
			input := func(text string) runtime.Input {
				return runtime.Input{Content: []events.ContentBlock{events.Text(text)}}
			}
			resumeWithInput := func(svc *service.Service, text string) error {
				if kind == "claude" {
					resumed, err := svc.ResumeSessionWithOptions(fixture.Context(t), ref, resource.SessionResume{InitialInput: new(input(text))})
					if err == nil {
						require.Nil(t, resumed.InputError())
					}
					return err
				}
				if _, err := svc.ResumeSession(fixture.Context(t), ref); err != nil {
					return err
				}
				_, err := svc.SendPrompt(fixture.Context(t), ref, input(text))
				return err
			}
			data := t.TempDir()
			svc, closeFirst := open(data, true)
			firstInput := input("first explicit input")
			created, err := svc.CreateSessionWithInput(fixture.Context(t), resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}, InitialInput: &firstInput})
			require.NoError(t, err)
			id, nativeID = created.Status.SessionID, created.Status.NativeID
			require.NotEqual(t, id, nativeID)
			ref = resource.SessionRef{SessionID: id}
			_, err = uuid.Parse(id)
			require.NoError(t, err)
			require.NotNil(t, created.InitialInputReceipt)
			first := waitHistory(svc, 1)
			require.Equal(t, events.Text("first explicit input"), first.Events[0].Payload().(events.AgentMessage).Content[0])
			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			require.NoError(t, resumeWithInput(svc, "after close resume"))
			beforeRestart := waitHistory(svc, 2)
			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			closeFirst()

			reopened, closeReopened := open(data, false)
			durable, err := reopened.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
			require.NoError(t, err)
			require.Equal(t, beforeRestart, durable, "durable facts survive actual authority reopen unchanged")
			require.NoError(t, resumeWithInput(reopened, "after durable restart"))
			restored, err := reopened.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, id, restored.Status.SessionID)
			restarted := waitHistory(reopened, 3)
			require.Equal(t, first.Events[0], restarted.Events[0], "original fact must not be rewritten or duplicated")
			_, err = reopened.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			closeReopened()

			// Import the history actually written by those three native inputs into
			// a fresh MASS authority; no preset transcript or metadata-only proof.
			loaded, closeLoaded := open(t.TempDir(), true)
			accepted, err := loaded.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "default", Name: "imported"}, RuntimeRef: "agent", Cwd: work, SessionID: nativeID})
			require.NoError(t, err)
			require.Equal(t, nativeID, accepted.Session.Status.NativeID)
			require.NotEqual(t, id, accepted.Session.Status.SessionID)
			ref = resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
			var state resource.Session
			require.Eventually(t, func() bool {
				state, err = loaded.GetSession(ref)
				return err == nil && (state.Status.HistoryLoad.Phase == "completed" || state.Status.HistoryLoad.Phase == "failed")
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, "completed", state.Status.HistoryLoad.Phase, "%+v", state.Status.HistoryLoad)
			require.True(t, state.Status.HistoryLoad.DeliveryCompleted)
			imported := awaitServiceHistory(t, loaded, ref, state.Status.HistoryLoad.LastCommittedEventID)
			require.Len(t, imported.Events, 6)
			for i, text := range []string{"first explicit input", "after close resume", "after durable restart"} {
				require.Equal(t, events.Text(text), imported.Events[2*i].Payload().(agent.DialogueUser).Content[0])
				require.Equal(t, events.Text(text), imported.Events[2*i+1].Payload().(events.AgentMessage).Content[0])
			}
			_, err = loaded.SendPrompt(fixture.Context(t), ref, input("after native load"))
			require.NoError(t, err)
			continued := waitHistory(loaded, 4)
			require.Equal(t, events.Text("after native load"), continued.Events[3].Payload().(events.AgentMessage).Content[0])
			_, err = loaded.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			closeLoaded()

			wire, err := os.ReadFile(filepath.Join(native, "wire.jsonl"))
			require.NoError(t, err)
			var texts []string
			opened, released := map[int]bool{}, map[int]bool{}
			starts, resumes, reads := 0, 0, 0
			for line := range strings.SplitSeq(strings.TrimSpace(string(wire)), "\n") {
				var call fixture.NativeCall
				require.NoError(t, json.Unmarshal([]byte(line), &call))
				switch call.Method {
				case "opened":
					opened[call.PID] = true
				case "released":
					released[call.PID] = true
				case "thread/start":
					starts++
				case "thread/resume":
					resumes++
				case "thread/read":
					reads++
				case "input":
					require.Equal(t, nativeID, call.Params["sessionId"])
					texts = append(texts, call.Params["text"].(string))
				}
			}
			require.Equal(t, []string{"first explicit input", "after close resume", "after durable restart", "after native load"}, texts, "no close/resume/restart/load may resubmit creation input")
			if kind == "codex" {
				require.Equal(t, 1, starts)
				require.Equal(t, 3, resumes)
				require.Positive(t, reads)
			}
			require.Equal(t, opened, released, "every owned peer observed stdin EOF")
			for pid := range opened {
				require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "peer %d remains", pid)
			}
			if kind != "claude" {
				return
			}
			transcript := filepath.Join(project, nativeID+".jsonl")
			saved, err := os.ReadFile(transcript)
			require.NoError(t, err)
			var edited bytes.Buffer
			for line := range strings.SplitSeq(strings.TrimSpace(string(saved)), "\n") {
				var row map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &row))
				if row["uuid"] == "answer-2" || row["uuid"] == "answer-4" {
					message := row["message"].(map[string]any)
					message["content"].([]any)[0].(map[string]any)["text"] = "retained revision"
				}
				require.NoError(t, json.NewEncoder(&edited).Encode(row))
			}
			require.NoError(t, os.WriteFile(transcript, edited.Bytes(), 0o600))
			ref = resource.SessionRef{SessionID: id}
			revised, closeRevised := open(data, false)
			sub, err := revised.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			_, err = revised.ResumeSession(fixture.Context(t), ref)
			require.NoError(t, err)
			_, err = revised.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			var delivered []events.SessionEvent
			for len(sub.Events()) > 0 {
				event := <-sub.Events()
				if event.Type() == "agent.message" {
					delivered = append(delivered, event)
				}
			}
			require.Len(t, delivered, 2, "unchanged overlapping answers are not republished")
			require.Equal(t, restarted.Events[1].ItemID, delivered[0].ItemID)
			require.NotEqual(t, restarted.Events[1].EventID, delivered[0].EventID)
			require.Equal(t, fixture.ScopedItemID(nativeID, "answer-4:0"), delivered[1].ItemID)
			require.NotEqual(t, delivered[0].EventID, delivered[1].EventID)
			for _, item := range delivered {
				require.Equal(t, []events.ContentBlock{events.Text("retained revision")}, item.Payload().(events.AgentMessage).Content)
			}
			closeRevised()
			verified, closeVerified := open(data, false)
			defer closeVerified()
			history, err := verified.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
			require.NoError(t, err)
			require.Equal(t, []events.SessionEvent{
				restarted.Events[0], delivered[0].WithoutNative(), restarted.Events[2], delivered[1].WithoutNative(),
			}, history.Events)
		})
	}
}
