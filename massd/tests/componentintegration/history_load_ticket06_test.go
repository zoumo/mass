package componentintegration_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nativecodex "github.com/zoumo/agent-sdk-go/client/codex"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func ticket06Service(t *testing.T, mode string, extraEnv ...map[string]string) (*service.Service, string) {
	t.Helper()
	return ticket06ServiceWithPeer(t, fixtureBinary(t, "history-load-peer"), mode, extraEnv...)
}

func lostAttachmentOutput(mode string) bool {
	return mode == "resume-drift" || mode == "conflicting-resume-cwd" || strings.Contains(mode, ":resume:") || strings.HasPrefix(mode, "cold-materialized:pre:") || strings.HasPrefix(mode, "cold-materialized-direct:pre:") && !strings.HasSuffix(mode, "directString") && !strings.HasSuffix(mode, "directNumber") || mode == "cold:pre:directTrue"
}

func requireLoadRelease(t *testing.T, svc *service.Service, mode string) {
	t.Helper()
	_, err := svc.StopRuntime(fixture.Context(t), "agent")
	if lostAttachmentOutput(mode) {
		require.ErrorIs(t, err, nativecodex.ErrAttachmentOutputLost)
		return
	}
	require.NoError(t, err)
}

func ticket06ServiceWithPeer(t *testing.T, bin, mode string, extraEnv ...map[string]string) (*service.Service, string) {
	t.Helper()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := svc.Shutdown(c)
		if lostAttachmentOutput(mode) {
			assert.ErrorIs(t, shutdownErr, nativecodex.ErrAttachmentOutputLost)
			current, err := svc.GetRuntime("agent")
			assert.NoError(t, err)
			assert.Equal(t, "stopping", current.Status.State)
			return
		}
		assert.NoError(t, shutdownErr)
	})
	env := map[string]string{"LOAD_CWD": cwd, "LOAD_MODE": mode}
	for _, extra := range extraEnv {
		maps.Copy(env, extra)
	}
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(env)}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	return svc, cwd
}

func TestTicket06CodexPagedLoadAndSameConnectionInput(t *testing.T) {
	svc, cwd := ticket06Service(t, "")
	receipt, err := svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread"})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: receipt.Session.Status.SessionID}
	var loaded resource.Session
	require.Eventually(t, func() bool {
		var err error
		loaded, err = svc.GetSession(ref)
		return err == nil && loaded.Status.HistoryLoad.Phase == "completed"
	}, 5*time.Second, time.Millisecond, "load %s never completed", receipt.LoadID)
	page := awaitServiceHistory(t, svc, ref, loaded.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 3)
	require.Equal(t, []string{"first", "answer", "last"}, []string{page.Events[0].Replay.NativeRecordID, page.Events[1].Replay.NativeRecordID, page.Events[2].Replay.NativeRecordID})
	require.Equal(t, "turn-z", page.Events[0].Replay.NativeParentID)
	require.Equal(t, "item/+:next", page.Events[1].Meta["pagination"].(map[string]any)["itemCursor"])
	require.Equal(t, "turn/+:next", page.Events[2].Meta["pagination"].(map[string]any)["turnCursor"])
	require.Equal(t, "asc", page.Events[2].Meta["pagination"].(map[string]any)["direction"])
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		p, e := svc.ListHistoryEvents(ref, store.HistoryQuery{})
		return e == nil && len(p.Events) == 4
	}, time.Second, time.Millisecond)
	_, err = svc.CancelHistoryLoad(fixture.Context(t), ref, receipt.LoadID)
	require.Error(t, err, "stale cancellation must not close continued work")
}

func TestCodexHistoryLoadCwdAlias(t *testing.T) {
	for _, example := range []struct {
		name, mode string
		wrongDir   bool
		resumes    int
		phase      string
	}{
		{name: "same-directory", mode: "echo-resume-cwd", resumes: 1, phase: "completed"},
		{name: "different-directory", mode: "echo-resume-cwd", wrongDir: true, phase: "failed"},
		{name: "different-response-cwd", mode: "conflicting-resume-cwd", resumes: 1, phase: "failed"},
	} {
		t.Run(example.name, func(t *testing.T) {
			evidence := filepath.Join(t.TempDir(), "peer.jsonl")
			svc, cwd := ticket06Service(t, example.mode, map[string]string{"LOAD_EVIDENCE": evidence})
			requested := filepath.Join(t.TempDir(), "workspace")
			dir := cwd
			if example.wrongDir {
				dir = t.TempDir()
			}
			require.NoError(t, os.Symlink(dir, requested))
			ctx := fixture.Context(t)
			accepted, err := svc.LoadSession(ctx, resource.SessionLoad{
				Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: requested, SessionID: "native-thread",
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
			var current resource.Session
			require.Eventually(t, func() bool {
				var err error
				current, err = svc.GetSession(ref)
				if err != nil {
					return false
				}
				load := current.Status.HistoryLoad
				return load.Phase == "completed" || load.Phase == "failed" && load.CleanupCompleted
			}, 5*time.Second, time.Millisecond)
			require.Equal(t, requested, current.Spec.Cwd)
			require.Equal(t, example.phase, current.Status.HistoryLoad.Phase)
			if example.phase == "completed" {
				require.Equal(t, "native-thread", current.Status.NativeID)
				require.NotEqual(t, current.Status.NativeID, ref.SessionID)
				require.True(t, current.Status.HistoryLoad.DeliveryCompleted)
				page := awaitServiceHistory(t, svc, ref, current.Status.HistoryLoad.LastCommittedEventID)
				require.Len(t, page.Events, 3)
				require.Equal(t, events.Text("saved answer"), page.Events[1].Payload().(events.AgentMessage).Content[0])
			} else {
				require.False(t, current.Status.HistoryLoad.NativeCompleted)
				require.False(t, current.Status.HistoryLoad.DeliveryCompleted)
				requireLoadHistory(t, svc, ref, current.Status.HistoryLoad, 0)
			}
			var resumes int
			for _, call := range fixture.ReadNativeCalls(t, evidence) {
				require.NotEqual(t, "turn/start", call.Method)
				if call.Method == "thread/resume" {
					resumes++
					require.Equal(t, cwd, call.Params["cwd"])
					require.Equal(t, "native-thread", call.Params["threadId"])
				}
			}
			require.Equal(t, example.resumes, resumes)
		})
	}
}

func TestTicket06CodexLoadPassesEffectiveMCPToSDK(t *testing.T) {
	evidence := filepath.Join(t.TempDir(), "mcp-peer.jsonl")
	svc, cwd := ticket06Service(t, "", map[string]string{"LOAD_EVIDENCE": evidence})
	defaults := []runtime.MCPServer{
		{Name: "local", Type: runtime.MCPTransportStdio, Command: "/mcp-server"},
		{Name: "remote", Type: runtime.MCPTransportHTTP, URL: "https://example.invalid/runtime"},
	}
	override := []runtime.MCPServer{{Name: "remote", Type: runtime.MCPTransportHTTP, URL: "https://example.invalid/session", Headers: []mcp.NamedValue{mcp.Literal("X-Scope", "session")}}}
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: current.Spec.Type, Config: current.Spec.Config, MCPServers: &defaults})
	require.NoError(t, err)
	accepted, err := svc.LoadSession(fixture.Context(t), resource.SessionLoad{
		Metadata: resource.Metadata{Namespace: "one", Name: "mcp"}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread", MCPServers: &override,
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	require.Eventually(t, func() bool {
		r, getErr := svc.GetSession(ref)
		return getErr == nil && r.Status.HistoryLoad != nil && r.Status.HistoryLoad.Phase == "completed"
	}, 5*time.Second, time.Millisecond)
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		page, listErr := svc.ListHistoryEvents(ref, store.HistoryQuery{})
		return listErr == nil && len(page.Events) == 4
	}, time.Second, time.Millisecond)
	resumePID, inputPID := 0, 0
	for _, call := range fixture.ReadNativeCalls(t, evidence) {
		switch call.Method {
		case "thread/resume":
			resumePID = call.PID
			require.Equal(t, map[string]any{
				"mcp_servers.local":  map[string]any{"command": "/mcp-server"},
				"mcp_servers.remote": map[string]any{"url": "https://example.invalid/session", "http_headers": map[string]any{"X-Scope": "session"}},
			}, call.Params["config"], "Runtime defaults and Session overrides reach SDK/native resume as the final list")
		case "turn/start":
			inputPID = call.PID
		}
	}
	require.Positive(t, resumePID)
	require.Equal(t, resumePID, inputPID, "continued input uses the native connection resumed for MCP load")
}

func TestTicket06RetainsFiveContentKindsAndToolOutputPresence(t *testing.T) {
	svc, cwd := ticket06Service(t, "rich")
	accepted, err := svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "rich"}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread"})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	var loaded resource.Session
	require.Eventually(t, func() bool {
		var err error
		loaded, err = svc.GetSession(ref)
		return err == nil && loaded.Status.HistoryLoad.Phase == "completed"
	}, 5*time.Second, time.Millisecond)
	page := awaitServiceHistory(t, svc, ref, loaded.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 16)
	kinds := map[string]bool{}
	calls := map[string]events.ToolCall{}
	results := map[string]events.ToolResult{}
	thoughts := map[string]events.SessionEvent{}
	for _, e := range page.Events {
		kinds[e.Type()] = true
		switch p := e.Payload().(type) {
		case events.ToolCall:
			calls[p.ToolCallID] = p
		case events.ToolResult:
			results[p.ToolCallID] = p
		case events.AgentThinking:
			thoughts[e.Replay.NativeRecordID] = e
		}
	}
	require.Len(t, kinds, 5)
	require.Contains(t, calls, "shell")
	require.Equal(t, "ok", *results["shell"].RawOutput)
	require.Nil(t, calls["no-output"].RawOutput)
	require.NotContains(t, results, "no-output")
	require.NotNil(t, calls["null-output"].RawOutput)
	require.Nil(t, *calls["null-output"].RawOutput)
	require.Empty(t, *results["empty-output"].RawOutput)
	require.Equal(t, "truncated", results["truncated-output"].Output.Completeness)
	require.Equal(t, "partial", *results["truncated-output"].RawOutput)
	require.Contains(t, results, "mcp")
	require.Equal(t, json.Number("9007199254740993"), calls["mcp"].RawInput.(map[string]any)["number"])
	for _, event := range page.Events {
		if event.Replay.NativeRecordID == "mcp" {
			native := event.Meta["native"].(map[string]any)["item"].(map[string]any)
			require.Equal(t, json.Number("9007199254740993"), native["arguments"].(map[string]any)["number"])
		}
	}
	require.Contains(t, results, "dynamic")
	require.Len(t, thoughts, 2)
	require.Contains(t, thoughts, "thought")
	withSummary := thoughts["thought"]
	require.Equal(t, []events.ContentBlock{events.Text("separate summary")}, withSummary.Payload().(events.AgentThinking).Content)
	require.Equal(t, "summary", withSummary.Meta["reasoningRepresentation"])
	native := withSummary.Meta["native"].(map[string]any)["item"].(map[string]any)
	require.Equal(t, []any{"retained thought"}, native["content"])
	require.Equal(t, []any{"separate summary"}, native["summary"])

	require.Contains(t, thoughts, "thought-content-only")
	contentOnly := thoughts["thought-content-only"]
	require.Equal(t, []events.ContentBlock{events.Text("content-only thought")}, contentOnly.Payload().(events.AgentThinking).Content)
	require.Equal(t, "content", contentOnly.Meta["reasoningRepresentation"])
}

func requireLoadHistory(t *testing.T, svc *service.Service, ref resource.SessionRef, load *resource.HistoryLoadStatus, count int) store.HistoryPage {
	t.Helper()
	var page store.HistoryPage
	if count == 0 {
		require.Empty(t, load.LastCommittedEventID)
		var err error
		page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
		require.NoError(t, err)
		require.Nil(t, page.SyncedEventID)
	} else {
		page = awaitServiceHistory(t, svc, ref, load.LastCommittedEventID)
	}
	require.Len(t, page.Events, count)
	require.Empty(t, page.Next)
	return page
}

func TestTicket06HistoryFaultsNeverAuthorizeInputOrRetry(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		retained int
	}{{"identity", 0}, {"resume-drift", 0}, {"summary", 0}, {"valid-unsupported", 2}, {"unsupported", 2}, {"parent", 2}, {"drift", 3}, {"omitted", 3}, {"loop", 3}, {"cursor-missing-boundary", 1}} {
		t.Run(tc.mode, func(t *testing.T) {
			svc, cwd := ticket06Service(t, tc.mode)
			input := resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "failed"}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread"}
			accepted, err := svc.LoadSession(fixture.Context(t), input)
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
			require.Eventually(t, func() bool {
				r, e := svc.GetSession(ref)
				return e == nil && r.Status.HistoryLoad.Phase == "failed" && r.Status.HistoryLoad.CleanupCompleted
			}, 5*time.Second, time.Millisecond)
			r, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			require.NotNil(t, r.Status.HistoryLoad.Error)
			requireLoadHistory(t, svc, ref, r.Status.HistoryLoad, tc.retained)
			_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("must reject")}})
			require.Error(t, err)
			input.Metadata.Name = "replacement"
			_, err = svc.LoadSession(fixture.Context(t), input)
			require.Error(t, err, "failed load retains its global native ID reservation")
		})
	}
}

func TestTicket06PreservesRepeatedNativeIDsInSourceOrder(t *testing.T) {
	svc, cwd := ticket06Service(t, "repeat")
	accepted, err := svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "repeated"}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread"})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	var loaded resource.Session
	require.Eventually(t, func() bool {
		var err error
		loaded, err = svc.GetSession(ref)
		return err == nil && loaded.Status.HistoryLoad.Phase == "completed"
	}, 5*time.Second, time.Millisecond)
	page := awaitServiceHistory(t, svc, ref, loaded.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 3)
	require.Equal(t, []string{"first", "answer", "first"}, []string{page.Events[0].Replay.NativeRecordID, page.Events[1].Replay.NativeRecordID, page.Events[2].Replay.NativeRecordID})
	require.NotEqual(t, page.Events[0].EventID, page.Events[2].EventID)
	require.NotEqual(t, page.Events[0].ItemID, page.Events[2].ItemID)
	require.Equal(t, "turn-a", page.Events[2].Replay.NativeParentID)
}

func TestTicket06CodexResumeCursorBoundsHistory(t *testing.T) {
	for _, mode := range []string{"cursor-bounded", "cursor-empty"} {
		t.Run(mode, func(t *testing.T) {
			svc, cwd := ticket06Service(t, mode)
			receipt, err := svc.LoadSession(fixture.Context(t), resource.SessionLoad{
				Metadata: resource.Metadata{Namespace: "one", Name: mode}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread",
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: receipt.Session.Status.SessionID}
			var loaded resource.Session
			require.Eventually(t, func() bool {
				var err error
				loaded, err = svc.GetSession(ref)
				return err == nil && loaded.Status.HistoryLoad != nil && loaded.Status.HistoryLoad.DeliveryCompleted
			}, 5*time.Second, time.Millisecond)
			load := loaded.Status.HistoryLoad
			require.Equal(t, receipt.LoadID, load.LoadID)
			if mode == "cursor-bounded" {
				page := requireLoadHistory(t, svc, ref, load, 2)
				require.Equal(t, "first", page.Events[0].Replay.NativeRecordID)
				last := page.Events[1]
				require.Equal(t, load.LastCommittedEventID, last.EventID)
				require.Equal(t, "last", last.Replay.NativeRecordID)
				require.Equal(t, &events.ReplaySource{LoadID: receipt.LoadID, NativeRecordID: "last", NativeParentID: "turn-a"}, last.Replay)
				require.Equal(t, "resume/+:boundary", last.Meta["pagination"].(map[string]any)["itemsBackwardsCursor"])
				require.Equal(t, "completedAtMs", last.Meta["timeSource"])
				require.True(t, time.UnixMilli(17).Equal(last.Time))
			} else {
				requireLoadHistory(t, svc, ref, load, 0)
			}
			_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continue")}})
			require.NoError(t, err)
		})
	}
}

func TestCodexLoadOrdersEarlyNativeLiveAfterReplay(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		want       []string
	}{
		{name: "success", mode: "cursor-early-live", want: []string{"first", "last", "early-live"}},
		{name: "native-read-failure", mode: "cursor-early-live-failure", want: []string{"first"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := filepath.Join(t.TempDir(), "release-history")
			svc, cwd := ticket06Service(t, tc.mode, map[string]string{"LOAD_HISTORY_GATE": gate})
			ctx := fixture.Context(t)
			var once sync.Once
			release := func() { once.Do(func() { assert.NoError(t, os.WriteFile(gate, nil, 0o600)) }) }
			t.Cleanup(release)
			accepted, err := svc.LoadSession(ctx, resource.SessionLoad{
				Metadata: resource.Metadata{Namespace: "one", Name: "ordered"}, RuntimeRef: "agent", Cwd: cwd, SessionID: "native-thread",
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
			public, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer public.Close()
			require.Eventually(t, func() bool {
				_, err := os.Stat(gate + ".ready")
				return err == nil
			}, 5*time.Second, time.Millisecond, "the peer must send live before releasing any history response")
			prompt := runtime.Input{Content: []events.ContentBlock{events.Text("continue")}}
			_, err = svc.SendPrompt(ctx, ref, prompt)
			require.Error(t, err, "input remains gated during the native read")
			release()

			published := make([]events.SessionEvent, 0, len(tc.want))
			for len(published) < len(tc.want) {
				event, err := nextSubscription(public, ctx)
				require.NoError(t, err)
				require.True(t, events.ValidType(event.Type()))
				if len(published) == 0 {
					require.NotNil(t, event.Replay, "no live notification may overtake history")
				}
				if event.Persistent() {
					published = append(published, event)
				}
			}
			if tc.name == "success" {
				loaded, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.True(t, loaded.Status.HistoryLoad.DeliveryCompleted, "live publication follows durable load completion")
			} else {
				require.Eventually(t, func() bool {
					loaded, err := svc.GetSession(ref)
					return err == nil && loaded.Status.HistoryLoad.Phase == "failed" && loaded.Status.HistoryLoad.CleanupCompleted
				}, 5*time.Second, time.Millisecond)
				loaded, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.False(t, loaded.Status.HistoryLoad.NativeCompleted)
				require.False(t, loaded.Status.HistoryLoad.DeliveryCompleted)
				_, err = svc.SendPrompt(ctx, ref, prompt)
				require.Error(t, err, "a failed history read cannot open input")
				select {
				case event := <-public.Events():
					t.Fatalf("unexpected event after failed replay: %s %s", event.Type(), event.ItemID)
				default:
				}
			}
			page := awaitServiceHistory(t, svc, ref, published[len(published)-1].EventID)
			require.Len(t, page.Events, len(tc.want))
			for i, item := range tc.want {
				require.Equal(t, published[i].ItemID, page.Events[i].ItemID)
				if published[i].Replay != nil {
					require.Equal(t, item, published[i].Replay.NativeRecordID)
				} else {
					require.Equal(t, item, published[i].Payload().(events.AgentMessage).MessageID)
				}
				require.Equal(t, published[i].EventID, page.Events[i].EventID)
				if item == "early-live" {
					require.Nil(t, published[i].Replay)
					require.True(t, time.UnixMilli(23).Equal(published[i].Time))
				} else {
					require.NotNil(t, published[i].Replay)
					require.Equal(t, accepted.LoadID, published[i].Replay.LoadID)
				}
			}
			if tc.name == "success" {
				_, err := svc.SendPrompt(ctx, ref, prompt)
				require.NoError(t, err, "ending the load context must preserve the resumed Session")
			}
		})
	}
}
