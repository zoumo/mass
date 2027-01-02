package entrypoints_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestClaudeProcessExitSettlesOnlyOriginalSession(t *testing.T) {
	for _, interrupted := range []struct {
		prompt string
		state  events.SessionState
		facts  int
	}{
		{prompt: "generating", state: events.Running, facts: 2},
		{prompt: "resume-unlinked", state: events.RequiresAction, facts: 1},
	} {
		t.Run(string(interrupted.state), func(t *testing.T) {
			daemon := new(entrypointSuite)
			daemon.SetT(t)
			daemon.prepareDaemon("listen: 127.0.0.1:0\nsessionIdleTimeout: 0s\n", 60*time.Second)
			daemon.startDaemon("", "OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none")
			peer := fixtureBinary(t, "claude-continuity")
			ctx := fixture.Context(t)
			client := fixture.NewRPCClient(t, daemon.url, "")
			config, evidence := t.TempDir(), filepath.Join(t.TempDir(), "peer.jsonl")
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			const runtimeName = "claude-exit"
			require.NoError(t, client.CreateRuntime(ctx, resource.Runtime{
				Metadata: resource.Metadata{Name: runtimeName},
				Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{
					"executable": peer,
					"env": testpeer.RuntimeEnv(map[string]string{
						"PEER_EVIDENCE": evidence, "PEER_RECORD_STARTS": "1", "CLAUDE_CONFIG_DIR": config,
					}),
				}}},
			}, nil))
			require.NoError(t, client.StartRuntime(ctx, runtimeName, nil))
			open := func(name string) rpcwire.SessionV7 {
				var value rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&value)(client.CreateSessionV7(ctx, resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: name},
					Spec:     resource.SessionSpec{RuntimeRef: runtimeName, SessionSpec: runtime.SessionSpec{Cwd: cwd}},
				})))
				return value
			}
			original := open("original")
			healthy := open("healthy")
			failedRef := resource.SessionRef{NativeID: original.Status.Agent.SessionID}
			healthyRef := resource.SessionRef{NativeID: healthy.Status.Agent.SessionID}
			require.NotEqual(t, failedRef, healthyRef)

			input := func(value string) runtime.PromptInput {
				return runtime.PromptInput{Content: []events.ContentBlock{events.Text(value)}}
			}
			waitSession := func(ref resource.SessionRef, state events.SessionState) rpcwire.SessionV7 {
				var current rpcwire.SessionV7
				require.Eventually(t, func() bool {
					current = rpcwire.SessionV7{}
					return fixture.SaveResult(&current)(client.GetSessionV7(ctx, ref)) == nil && current.Status.State == state
				}, 4*time.Second, 10*time.Millisecond, "expected %s, last status %+v", state, &current.Status)
				return current
			}
			readHistory := func(ref resource.SessionRef, count int) store.HistoryPage {
				var page store.HistoryPage
				require.Eventually(t, func() bool {
					return fixture.SaveResult(&page)(client.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{"agent.message"}})) == nil && len(page.Events) == count
				}, 4*time.Second, 10*time.Millisecond)
				return page
			}
			peerRecords := func() []claudeExitPeerRecord {
				content, err := os.ReadFile(evidence)
				require.NoError(t, err)
				decoder := json.NewDecoder(bytes.NewReader(content))
				var records []claudeExitPeerRecord
				for {
					var record claudeExitPeerRecord
					err := decoder.Decode(&record)
					if errors.Is(err, io.EOF) {
						return records
					}
					require.NoError(t, err)
					records = append(records, record)
				}
			}
			waitSession(failedRef, events.Idle)
			require.NoError(t, fixture.DiscardResult(client.SendPromptV7(ctx, failedRef, input("before exit").WithID(), nil)))
			readHistory(failedRef, 1)
			waitSession(failedRef, events.Idle)
			var oldInteraction string
			if interrupted.state == events.RequiresAction {
				_, scan := daemon.observer(failedRef)
				require.NoError(t, fixture.DiscardResult(client.SendPromptV7(ctx, failedRef, input(interrupted.prompt).WithID(), nil)))
				for oldInteraction == "" && scan.Scan() {
					var eventEnvelope rpcwire.ObservedEvent
					require.NoError(t, json.Unmarshal(scan.Bytes(), &eventEnvelope))
					event := eventEnvelope.SessionEvent
					if request, ok := event.Payload().(events.InteractionRequested); ok {
						oldInteraction = string(request.Interaction)
					}
				}
				require.NotEmpty(t, oldInteraction)
			} else {
				require.NoError(t, fixture.DiscardResult(client.SendPromptV7(ctx, failedRef, input(interrupted.prompt).WithID(), nil)))
			}
			waitSession(failedRef, interrupted.state)
			before := readHistory(failedRef, interrupted.facts)
			records := peerRecords()
			require.Len(t, records, 4)
			require.Equal(t, daemon.daemon.cmd.Process.Pid, records[0].ParentPID)
			require.Equal(t, original.Status.Agent.SessionID, records[0].SessionID)
			require.Equal(t, "start", records[0].Event)
			require.Positive(t, records[0].PID)
			require.NoError(t, syscall.Kill(records[0].PID, syscall.SIGKILL))

			require.NoError(t, fixture.DiscardResult(client.SendPromptV7(ctx, healthyRef, input("healthy during exit").WithID(), nil)))
			healthyHistory := readHistory(healthyRef, 1)
			require.Equal(t, events.Text("healthy during exit"), healthyHistory.Events[0].Payload().(events.AgentMessage).Content[0])
			offline := waitSession(failedRef, "offline")
			require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)
			require.Zero(t, offline.Status.AppliedGeneration)
			require.Nil(t, offline.Status.Capabilities)
			afterExit := readHistory(failedRef, interrupted.facts)
			require.Equal(t, before.Events, afterExit.Events)
			var gaps store.HistoryPage
			require.NoError(t, fixture.SaveResult(&gaps)(client.HistoryV7(ctx, failedRef, store.HistoryQuery{Types: []string{"session.history_coverage"}})))
			require.Len(t, gaps.Events, 1)
			require.Equal(t, "observation_interrupted", gaps.Events[0].Payload().(events.HistoryCoverage).Reason)
			require.Equal(t, gaps.SyncedEventID, afterExit.SyncedEventID)
			waitSession(healthyRef, events.Idle)
			var running resource.Runtime
			require.NoError(t, client.GetRuntime(ctx, runtimeName, &running))
			require.Equal(t, "running", running.Status.State)
			var public *runtime.OperationError
			require.ErrorAs(t, fixture.DiscardResult(client.SendPromptV7(ctx, failedRef, input("must not send").WithID(), nil)), &public)
			require.Equal(t, "session_resume_required", public.Reason)
			require.Len(t, peerRecords(), 5, "no peer started and no old input was sent again")

			require.NoError(t, client.StartRuntime(ctx, runtimeName, &running))
			require.Equal(t, "running", running.Status.State)
			require.Equal(t, offline, waitSession(failedRef, "offline"))
			require.Len(t, peerRecords(), 5, "runtime start does not reattach an offline Claude Session")
			require.ErrorAs(t, fixture.DiscardResult(client.ResumeSessionV7(ctx, failedRef, resource.SessionResumeV7{})), &public)
			require.Equal(t, "conflict", public.Code)
			require.Equal(t, resource.SessionReasonRecoveryMissing, public.Reason)
			missing := waitSession(failedRef, "offline")
			require.Equal(t, resource.SessionReasonRecoveryMissing, missing.Status.Reason)
			require.Equal(t, failedRef.NativeID, missing.Status.Agent.SessionID)
			require.Equal(t, original.Metadata.CreatedAt, missing.Metadata.CreatedAt)
			require.Equal(t, afterExit, readHistory(failedRef, interrupted.facts))
			require.Len(t, peerRecords(), 5, "missing material must not start another Session")
			fixture.PrepareClaudeSavedSession(t, config, cwd, original.Status.Agent.SessionID)

			var resumed rpcwire.SessionV7
			if oldInteraction == "" {
				require.NoError(t, fixture.SaveResult(&resumed)(client.ResumeSessionV7(ctx, failedRef, resource.SessionResumeV7{})))
				afterResume := readHistory(failedRef, interrupted.facts+1)
				require.Equal(t, before.Events, afterResume.Events[:interrupted.facts])
				require.Equal(t, fixture.ScopedItemID(original.Status.Agent.SessionID, "retained::last:0"), afterResume.Events[interrupted.facts].ItemID)
				require.Len(t, peerRecords(), 6, "resume without input must not send old work")
				require.NoError(t, fixture.DiscardResult(client.SendPromptV7(ctx, failedRef, input("fresh input").WithID(), nil)))
			} else {
				require.NoError(t, fixture.SaveResult(&resumed)(client.ResumeSessionV7(ctx, failedRef, resource.SessionResumeV7{})))
				require.NoError(t, fixture.DiscardResult(client.SendPromptV7(ctx, failedRef, input("fresh input").WithID(), nil)))
			}
			require.Equal(t, failedRef.NativeID, resumed.Status.Agent.SessionID)
			require.Equal(t, original.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
			after := readHistory(failedRef, interrupted.facts+2)
			require.Equal(t, before.Events, after.Events[:interrupted.facts])
			require.Equal(t, fixture.ScopedItemID(original.Status.Agent.SessionID, "retained::last:0"), after.Events[interrupted.facts].ItemID)
			require.Equal(t, events.Text("fresh input"), after.Events[interrupted.facts+1].Payload().(events.AgentMessage).Content[0])
			if oldInteraction != "" {
				require.ErrorAs(t, client.AnswerV7(ctx, fixture.RefV7(failedRef), oldInteraction, map[string]any{"outcome": string(agent.PermissionCancelled)}, nil), &public)
				require.Equal(t, "operation_rejected", public.Reason)
			}
			records = peerRecords()
			require.Len(t, records, 7)
			require.Equal(t, "start", records[5].Event)
			require.Equal(t, original.Status.Agent.SessionID, records[5].SessionID)
			require.Equal(t, records[5].PID, records[6].PID)
			require.Equal(t, "fresh input", records[6].Text)
			require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(ctx, failedRef, nil)))
			require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(ctx, healthyRef, nil)))
			require.NoError(t, client.StopRuntime(ctx, runtimeName, nil))
		})
	}
}

type claudeExitPeerRecord struct {
	Event     string `json:"event"`
	PID       int    `json:"pid"`
	ParentPID int    `json:"ppid"`
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
}
