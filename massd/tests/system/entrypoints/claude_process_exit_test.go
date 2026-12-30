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
			open := func(name string) resource.Session {
				var value resource.Session
				require.NoError(t, client.CreateSession(ctx, resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: name},
					Spec:     resource.SessionSpec{RuntimeRef: runtimeName, SessionSpec: runtime.SessionSpec{Cwd: cwd}},
				}, &value))
				return value
			}
			original := open("original")
			healthy := open("healthy")
			failedRef := resource.SessionRef{SessionID: original.Status.SessionID}
			healthyRef := resource.SessionRef{SessionID: healthy.Status.SessionID}
			require.NotEqual(t, failedRef, healthyRef)

			input := func(value string) runtime.Input {
				return runtime.Input{Content: []events.ContentBlock{events.Text(value)}}
			}
			waitSession := func(ref resource.SessionRef, state events.SessionState) resource.Session {
				var current resource.Session
				require.Eventually(t, func() bool {
					current = resource.Session{}
					return client.GetSession(ctx, ref, &current) == nil && current.Status.State == state
				}, 4*time.Second, 10*time.Millisecond, "expected %s, last status %+v", state, &current.Status)
				return current
			}
			readHistory := func(ref resource.SessionRef, count int) store.HistoryPage {
				var page store.HistoryPage
				require.Eventually(t, func() bool {
					return client.History(ctx, ref, store.HistoryQuery{Types: []string{"agent.message"}}, &page) == nil && len(page.Events) == count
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
			require.NoError(t, client.SendPrompt(ctx, failedRef, input("before exit").WithID(), nil))
			readHistory(failedRef, 1)
			waitSession(failedRef, events.Idle)
			var oldInteraction string
			if interrupted.state == events.RequiresAction {
				_, scan := daemon.observer(failedRef)
				require.NoError(t, client.SendPrompt(ctx, failedRef, input(interrupted.prompt).WithID(), nil))
				for oldInteraction == "" && scan.Scan() {
					var event events.SessionEvent
					require.NoError(t, json.Unmarshal(scan.Bytes(), &event))
					if request, ok := event.Payload().(events.InteractionRequested); ok {
						oldInteraction = string(request.Interaction)
					}
				}
				require.NotEmpty(t, oldInteraction)
			} else {
				require.NoError(t, client.SendPrompt(ctx, failedRef, input(interrupted.prompt).WithID(), nil))
			}
			waitSession(failedRef, interrupted.state)
			before := readHistory(failedRef, interrupted.facts)
			records := peerRecords()
			require.Len(t, records, 4)
			require.Equal(t, daemon.daemon.cmd.Process.Pid, records[0].ParentPID)
			require.Equal(t, original.Status.NativeID, records[0].SessionID)
			require.Equal(t, "start", records[0].Event)
			require.Positive(t, records[0].PID)
			require.NoError(t, syscall.Kill(records[0].PID, syscall.SIGKILL))

			require.NoError(t, client.SendPrompt(ctx, healthyRef, input("healthy during exit").WithID(), nil))
			healthyHistory := readHistory(healthyRef, 1)
			require.Equal(t, events.Text("healthy during exit"), healthyHistory.Events[0].Payload().(events.AgentMessage).Content[0])
			offline := waitSession(failedRef, "offline")
			require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)
			require.Zero(t, offline.Status.AppliedGeneration)
			require.Nil(t, offline.Status.Capabilities)
			afterExit := readHistory(failedRef, interrupted.facts)
			require.Equal(t, before.Events, afterExit.Events)
			var gaps store.HistoryPage
			require.NoError(t, client.History(ctx, failedRef, store.HistoryQuery{Types: []string{"session.history_coverage"}}, &gaps))
			require.Len(t, gaps.Events, 1)
			require.Equal(t, "observation_interrupted", gaps.Events[0].Payload().(events.HistoryCoverage).Reason)
			require.Equal(t, gaps.SyncedEventID, afterExit.SyncedEventID)
			waitSession(healthyRef, events.Idle)
			var running resource.Runtime
			require.NoError(t, client.GetRuntime(ctx, runtimeName, &running))
			require.Equal(t, "running", running.Status.State)
			var public *runtime.OperationError
			require.ErrorAs(t, client.SendPrompt(ctx, failedRef, input("must not send").WithID(), nil), &public)
			require.Equal(t, "session_resume_required", public.Reason)
			require.Len(t, peerRecords(), 5, "no peer started and no old input was sent again")

			require.NoError(t, client.StartRuntime(ctx, runtimeName, &running))
			require.Equal(t, "running", running.Status.State)
			require.Equal(t, offline, waitSession(failedRef, "offline"))
			require.Len(t, peerRecords(), 5, "runtime start does not reattach an offline Claude Session")
			require.ErrorAs(t, client.ResumeSessionWithOptions(ctx, failedRef, resource.SessionResume{InitialInput: new(input("missing material must not send").WithID())}, &resource.SessionResumed{}), &public)
			require.Equal(t, "conflict", public.Code)
			require.Equal(t, resource.SessionReasonRecoveryMissing, public.Reason)
			missing := waitSession(failedRef, "offline")
			require.Equal(t, resource.SessionReasonRecoveryMissing, missing.Status.Reason)
			require.Equal(t, failedRef.SessionID, missing.Status.SessionID)
			require.Equal(t, original.Metadata.UID, missing.Metadata.UID)
			require.Equal(t, afterExit, readHistory(failedRef, interrupted.facts))
			require.Len(t, peerRecords(), 5, "missing material must not start another Session")
			fixture.PrepareClaudeSavedSession(t, config, cwd, original.Status.NativeID)

			var resumed resource.SessionResumed
			if oldInteraction == "" {
				require.NoError(t, client.ResumeSession(ctx, failedRef, &resumed.Session))
				afterResume := readHistory(failedRef, interrupted.facts+1)
				require.Equal(t, before.Events, afterResume.Events[:interrupted.facts])
				require.Equal(t, fixture.ScopedItemID(original.Status.NativeID, "retained::last:0"), afterResume.Events[interrupted.facts].ItemID)
				require.Len(t, peerRecords(), 6, "resume without input must not send old work")
				require.NoError(t, client.SendPrompt(ctx, failedRef, input("fresh input").WithID(), nil))
			} else {
				require.NoError(t, client.ResumeSessionWithOptions(ctx, failedRef, resource.SessionResume{InitialInput: new(input("fresh input").WithID())}, &resumed))
				require.Nil(t, resumed.InitialInputError)
			}
			require.Equal(t, failedRef.SessionID, resumed.Status.SessionID)
			require.Equal(t, original.Metadata.UID, resumed.Metadata.UID)
			after := readHistory(failedRef, interrupted.facts+2)
			require.Equal(t, before.Events, after.Events[:interrupted.facts])
			require.Equal(t, fixture.ScopedItemID(original.Status.NativeID, "retained::last:0"), after.Events[interrupted.facts].ItemID)
			require.Equal(t, events.Text("fresh input"), after.Events[interrupted.facts+1].Payload().(events.AgentMessage).Content[0])
			if oldInteraction != "" {
				require.ErrorAs(t, client.Answer(ctx, failedRef, oldInteraction, map[string]any{"outcome": string(agent.PermissionCancelled)}, nil), &public)
				require.Equal(t, "operation_rejected", public.Reason)
			}
			records = peerRecords()
			require.Len(t, records, 7)
			require.Equal(t, "start", records[5].Event)
			require.Equal(t, original.Status.NativeID, records[5].SessionID)
			require.Equal(t, records[5].PID, records[6].PID)
			require.Equal(t, "fresh input", records[6].Text)
			require.NoError(t, client.CloseSession(ctx, failedRef, nil))
			require.NoError(t, client.CloseSession(ctx, healthyRef, nil))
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
