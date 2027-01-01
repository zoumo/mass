package componentintegration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type ticket07Setup struct {
	path, config string
	env          map[string]string
	history      func(service.EventStore) service.EventStore
	factory      func(runtime.CoreFactory) runtime.CoreFactory
	fileStoreDir string
}

func ticket07HTTP(t *testing.T, mode string, rows []map[string]any, options ...func(*ticket07Setup)) (*service.Service, string, string, string) {
	t.Helper()
	bin := fixtureBinary(t, "claude-load-peer")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	config := t.TempDir()
	key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
	dir := filepath.Join(config, "projects", key)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, fixture.ClaudeLoadID+".jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	for _, row := range rows {
		row["sessionId"] = fixture.ClaudeLoadID
		row["cwd"] = cwd
		require.NoError(t, json.NewEncoder(f).Encode(row))
	}
	require.NoError(t, f.Close())
	evidence := filepath.Join(t.TempDir(), "peer.jsonl")
	setup := &ticket07Setup{path: path, config: config, env: map[string]string{"CLAUDE_CONFIG_DIR": config, "LOAD_ID": fixture.ClaudeLoadID, "LOAD_MODE": mode, "LOAD_EVIDENCE": evidence}}
	for _, o := range options {
		o(setup)
	}
	var meta metastore.MetaStore
	var history service.EventStore
	if setup.fileStoreDir != "" {
		// Use the product's independent stores, retaining file authority for both.
		metadata, err := backend.Open(setup.fileStoreDir, metastore.Config{Backend: "file"}, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, metadata.Close()) })
		records, err := eventfile.Open(setup.fileStoreDir, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, records.Close()) })
		meta, history = metadata, records
	} else {
		st, err := massdtest.OpenFileStores(t.TempDir(), false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, st.Close()) })
		meta, history = st.Meta, st.Events
	}
	if setup.history != nil {
		history = setup.history(history)
	}
	var factory runtime.CoreFactory = claude.Factory{}
	if setup.factory != nil {
		factory = setup.factory(factory)
	}
	svc := service.NewWithOptions(
		meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(setup.env)}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	server := httptest.NewServer(h)
	t.Cleanup(func() {
		server.Close()
		h.Shutdown()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(c))
	})
	return svc, server.URL, cwd, evidence
}

func TestTicket07ClaudeLoadHTTPAndTwoRetainedProcessWrites(t *testing.T) {
	svc, url, cwd, evidence := ticket07HTTP(t, "no-startup-idle", fixture.ClaudeLoadRows())
	c := fixture.NewRPCClient(t, url, "")
	var accepted resource.SessionLoadAccepted
	require.NoError(t, fixture.SaveResult(&accepted)(svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: cwd, SessionID: fixture.ClaudeLoadID})))
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	require.Eventually(t, func() bool {
		var r resource.Session
		return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad.Phase == "completed"
	}, 5*time.Second, time.Millisecond)
	var r resource.Session
	require.NoError(t, fixture.SaveResult(&r)(svc.GetSession(ref)))
	require.Equal(t, events.Unknown, r.Status.State, "saved history is not current idle evidence")
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{Limit: 1}, r.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 1)
	requireReplayUser(t, page.Events[0], "first", "first retained")
	require.Equal(t, "first", page.Events[0].Replay.NativeRecordID)
	require.Empty(t, page.Events[0].Replay.NativeParentID, "root null parent must not be invented")
	var tail store.HistoryPage
	require.NoError(t, fixture.SaveResult(&tail)(svc.ListHistoryEvents(ref, store.HistoryQuery{After: page.Next})))
	require.Len(t, tail.Events, 1)
	require.Equal(t, "last", tail.Events[0].Replay.NativeRecordID)
	require.NotEqual(t, page.Events[0].ItemID, tail.Events[0].ItemID)
	observer, err := c.Subscribe(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID})
	require.NoError(t, err)
	defer observer.Close()
	var submissions []string
	for _, text := range []string{"one", "two"} {
		var receipt rpcwire.PromptReceipt
		require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID}, (runtime.Input{Content: []events.ContentBlock{events.Text(text)}}).WithID(), nil)))
		require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
		require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
		submissions = append(submissions, receipt.Submission)
		messageObserved := false
		for {
			e, nextErr := observer.Next(fixture.Context(t))
			require.NoError(t, nextErr)
			if e.Type() == "agent.message" {
				messageObserved = true
			}
			if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && messageObserved {
				break
			}
		}
	}
	data, err := os.ReadFile(evidence)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 3, "one resume process plus exactly two native writes")
	var records [3]map[string]any
	for i, line := range lines {
		require.NoError(t, json.Unmarshal([]byte(line), &records[i]))
	}
	require.Equal(t, records[0]["pid"], records[1]["pid"])
	require.Equal(t, records[1]["pid"], records[2]["pid"])
	require.Equal(t, "input", records[1]["event"])
	require.InDelta(t, 1, records[1]["input"], 0)
	require.Equal(t, "input", records[2]["event"])
	require.InDelta(t, 2, records[2]["input"], 0)
	require.NotEqual(t, submissions[0], submissions[1])
	require.Contains(t, records[0]["args"], "--resume="+fixture.ClaudeLoadID)
	var canceled resource.HistoryLoadStatus
	require.Error(t, fixture.SaveResult(&canceled)(svc.CancelHistoryLoad(fixture.Context(t), ref, accepted.LoadID)))
}

func TestTicket07ClaudeOrderedFiveKindsAndOutputPresence(t *testing.T) {
	rows := fixture.ClaudeLoadRows()
	rows[0]["timestamp"] = "2026-10-01T01:02:03Z"
	rows[1]["message"] = map[string]any{"role": "assistant", "id": "same-message", "content": []any{
		map[string]any{"type": "thinking", "thinking": "retained summary", "signature": "raw signature"},
		map[string]any{"type": "text", "text": "before tools"},
		map[string]any{"type": "tool_use", "id": "absent", "name": "Read", "input": map[string]any{"value": 123}},
		map[string]any{"type": "text", "text": "between tools"},
		map[string]any{"type": "tool_use", "id": "null", "name": "Read", "input": nil},
		map[string]any{"type": "tool_use", "id": "empty", "name": "Read", "input": map[string]any{}},
		map[string]any{"type": "tool_use", "id": "truncated", "name": "Read", "input": map[string]any{}},
		map[string]any{"type": "tool_use", "id": "no-result", "name": "Read", "input": map[string]any{}},
	}}
	rows = append(rows, map[string]any{"type": "user", "uuid": "results", "parentUuid": "last", "message": map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "absent"},
		map[string]any{"type": "tool_result", "tool_use_id": "null", "content": nil},
		map[string]any{"type": "tool_result", "tool_use_id": "empty", "content": ""},
		map[string]any{"type": "tool_result", "tool_use_id": "truncated", "content": "partial", "truncated": true},
	}}})
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	var accepted resource.SessionLoadAccepted
	require.NoError(t, fixture.SaveResult(&accepted)(svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "rich"}, RuntimeRef: "agent", Cwd: cwd, SessionID: fixture.ClaudeLoadID})))
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	var r resource.Session
	require.Eventually(t, func() bool {
		return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad.Phase == "completed"
	}, 5*time.Second, time.Millisecond)
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{}, r.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 13)
	require.Equal(t, "2026-10-01T01:02:03Z", page.Events[0].Time.Format(time.RFC3339))
	require.Equal(t, "native_record", page.Events[0].Meta["timeSource"])
	require.Equal(t, []string{events.DialogueUserType, "agent.thinking", "agent.message", "agent.tool_call", "agent.message", "agent.tool_call", "agent.tool_call", "agent.tool_call", "agent.tool_call", "agent.tool_result", "agent.tool_result", "agent.tool_result", "agent.tool_result"}, eventKinds(page.Events))
	require.NotEqual(t, page.Events[1].ItemID, page.Events[4].ItemID)
	require.Equal(t, page.Events[3].ItemID, page.Events[9].ItemID)
	for _, event := range page.Events[1:9] {
		require.Equal(t, "last", event.Replay.NativeRecordID)
	}
	for _, event := range page.Events[9:] {
		require.Equal(t, "results", event.Replay.NativeRecordID)
	}
	results := map[string]events.ToolResult{}
	require.NotContains(t, page.Events[0].Meta, "nativeRaw", "projected user rows must not leak raw SDK output")
	for _, e := range page.Events[1:] {
		require.NotEmpty(t, e.Meta["nativeRaw"])
		if p, ok := e.Payload().(events.ToolResult); ok {
			results[p.ToolCallID] = p
		}
	}
	require.Nil(t, results["absent"].RawOutput)
	require.NotNil(t, results["null"].RawOutput)
	require.Nil(t, *results["null"].RawOutput)
	require.Empty(t, *results["empty"].RawOutput)
	require.Equal(t, "truncated", results["truncated"].Output.Completeness)
	require.EqualValues(t, 7, results["truncated"].Output.Truncation.RetainedBytes)
	require.NotContains(t, results, "no-result")
}

func ticket07History(t *testing.T, svc *service.Service, cwd string) store.HistoryPage {
	t.Helper()
	_, ref := ticket07Load(t, svc, cwd)
	r := ticket07Status(t, svc, ref, "completed")
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{}, r.Status.HistoryLoad.LastCommittedEventID)
	return page
}

func requireReplayUser(t *testing.T, event events.SessionEvent, record string, texts ...string) {
	t.Helper()
	row, ok := event.Payload().(agent.DialogueUser)
	require.True(t, ok)
	require.Equal(t, fixture.ClaudeLoadID, row.Root)
	require.Equal(t, record, event.Replay.NativeRecordID)
	require.Equal(t, fixture.ScopedItemID(row.Root, row.Key), event.ItemID)
	var content []events.ContentBlock
	for _, value := range texts {
		content = append(content, events.Text(value))
	}
	require.Equal(t, content, row.Content)
	require.Nil(t, event.Native)
	require.NotContains(t, event.Meta, "nativeRaw")
}

func TestClaudeHistoryUsesNativeBlockCoordinatesAndSeparateReplay(t *testing.T) {
	rows := []map[string]any{
		{"type": "user", "uuid": "user-record", "parentUuid": nil, "message": map[string]any{"role": "user", "content": "question"}},
		{"type": "assistant", "uuid": "assistant-record", "parentUuid": "user-record", "apiBlockIndex": 3, "message": map[string]any{"id": "response-1", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "answer"}}}},
	}
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	page := ticket07History(t, svc, cwd)

	require.Len(t, page.Events, 2)
	requireReplayUser(t, page.Events[0], "user-record", "question")
	require.Equal(t, "user-record", page.Events[0].Replay.NativeRecordID)
	require.Empty(t, page.Events[0].Replay.NativeParentID)
	require.Equal(t, fixture.ScopedItemID(fixture.ClaudeLoadID, "response-1:3"), page.Events[1].ItemID)
	require.Equal(t, "assistant-record", page.Events[1].Replay.NativeRecordID)
	require.Equal(t, "user-record", page.Events[1].Replay.NativeParentID)
	require.Equal(t, "response-1:3", page.Events[1].Payload().(events.AgentMessage).MessageID)
	claudeMeta := decodeClaudeMeta(t, page.Events[1])
	require.Equal(t, "response-1", claudeMeta.ResponseID)
	require.Equal(t, 3, claudeMeta.BlockIndex)
	require.Nil(t, claudeMeta.ParentToolUseID)
}

func TestClaudeHistorySplitsOneRecordByBlockAndPreservesCoordinates(t *testing.T) {
	rows := []map[string]any{
		{"type": "user", "uuid": "user-record", "parentUuid": nil, "message": map[string]any{"role": "user", "content": "question"}},
		{"type": "assistant", "uuid": "assistant-record", "parentUuid": "user-record", "apiBlockIndex": 2, "message": map[string]any{"id": "response-1", "role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "reason"},
			map[string]any{"type": "thinking", "signature": "signature-only"},
			map[string]any{"type": "redacted_thinking", "data": "redacted"},
			map[string]any{"type": "text", "text": "\n\n"},
			map[string]any{"type": "text", "text": ""},
			map[string]any{"type": "tool_use", "id": "tool-shared", "name": "Read", "input": map[string]any{"path": "README.md"}},
			map[string]any{"type": "text", "text": "after tool"},
		}}},
		{"type": "user", "uuid": "result-record", "parentUuid": "assistant-record", "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tool-shared", "content": "retained"},
		}}},
	}
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	page := ticket07History(t, svc, cwd)

	require.Len(t, page.Events, 6)
	requireReplayUser(t, page.Events[0], "user-record", "question")
	var items []string
	for _, key := range []string{"response-1:2", "response-1:5", "tool-shared", "response-1:8", "tool-shared"} {
		items = append(items, fixture.ScopedItemID(fixture.ClaudeLoadID, key))
	}
	require.Equal(t, items, eventItems(page.Events[1:]))
	require.Equal(t, []string{events.DialogueUserType, "agent.thinking", "agent.message", "agent.tool_call", "agent.message", "agent.tool_result"}, eventKinds(page.Events))
	require.Equal(t, "user-record", page.Events[0].Replay.NativeRecordID)
	for _, index := range []int{1, 2, 3, 4} {
		require.Equal(t, "assistant-record", page.Events[index].Replay.NativeRecordID)
	}
	require.Equal(t, "result-record", page.Events[5].Replay.NativeRecordID)
	require.Equal(t, []events.ContentBlock{events.Text("\n\n")}, page.Events[2].Payload().(events.AgentMessage).Content)
	require.Equal(t, []events.ContentBlock{events.Text("after tool")}, page.Events[4].Payload().(events.AgentMessage).Content)
	require.NotEqual(t, page.Events[3].EventID, page.Events[5].EventID)
	require.Empty(t, page.Events[0].Replay.NativeParentID)
	for _, index := range []int{1, 2, 3, 4} {
		require.Equal(t, "user-record", page.Events[index].Replay.NativeParentID)
	}
	require.Equal(t, "assistant-record", page.Events[5].Replay.NativeParentID)
}

func TestClaudeHistorySkipsMissingAndNullSignatureOnlyThinking(t *testing.T) {
	rows := []map[string]any{
		{"type": "assistant", "uuid": "assistant-record", "parentUuid": nil, "apiBlockIndex": 4, "message": map[string]any{"id": "response-signature", "role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "signature": "missing-thinking"},
			map[string]any{"type": "thinking", "thinking": nil, "signature": "null-thinking"},
			map[string]any{"type": "text", "text": "visible answer"},
		}}},
	}
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	page := ticket07History(t, svc, cwd)

	require.Len(t, page.Events, 1)
	require.Equal(t, fixture.ScopedItemID(fixture.ClaudeLoadID, "response-signature:6"), page.Events[0].ItemID)
	require.Equal(t, []events.ContentBlock{events.Text("visible answer")}, page.Events[0].Payload().(events.AgentMessage).Content)
}

func TestClaudeHistoryFallsBackToRecordAndContentOrdinalWithoutBlockCoordinate(t *testing.T) {
	rows := []map[string]any{
		{"type": "user", "uuid": "user-record", "parentUuid": nil, "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "first question"},
			map[string]any{"type": "text", "text": "second question"},
		}}},
		{"type": "assistant", "uuid": "assistant-record", "parentUuid": "user-record", "message": map[string]any{"id": "response-without-block", "role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": ""},
			map[string]any{"type": "text", "text": "first answer"},
			map[string]any{"type": "thinking", "thinking": "reason"},
			map[string]any{"type": "text", "text": ""},
		}}},
	}
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	page := ticket07History(t, svc, cwd)

	require.Len(t, page.Events, 3)
	requireReplayUser(t, page.Events[0], "user-record", "first question", "second question")
	seen := map[string]bool{}
	for _, item := range eventItems(page.Events) {
		require.NotEmpty(t, item)
		require.False(t, seen[item])
		seen[item] = true
	}
	for _, event := range page.Events[:1] {
		require.Equal(t, "user-record", event.Replay.NativeRecordID)
		require.Empty(t, event.Replay.NativeParentID)
	}
	for _, event := range page.Events[1:] {
		require.Equal(t, "assistant-record", event.Replay.NativeRecordID)
		require.Equal(t, "user-record", event.Replay.NativeParentID)
	}
	require.Equal(t, []events.ContentBlock{events.Text("first answer")}, page.Events[1].Payload().(events.AgentMessage).Content)
	require.Equal(t, []events.ContentBlock{events.Text("reason")}, page.Events[2].Payload().(events.AgentThinking).Content)
}

func TestClaudeHistoryRejectsInvalidNativeBlockCoordinate(t *testing.T) {
	rows := fixture.ClaudeLoadRows()
	rows[1]["apiBlockIndex"] = -1
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	_, ref := ticket07Load(t, svc, cwd)
	status := ticket07Status(t, svc, ref, "failed")

	require.False(t, status.Status.HistoryLoad.DeliveryCompleted)
	require.Eventually(t, func() bool {
		return fixture.SaveResult(&status)(svc.GetSession(ref)) == nil && status.Status.HistoryLoad.CleanupCompleted
	}, 5*time.Second, time.Millisecond)
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{}, status.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 1)
	require.Equal(t, "first", page.Events[0].Replay.NativeRecordID)
	for _, event := range page.Events {
		require.NotEqual(t, "agent.message", event.Type())
	}
}

func TestClaudeHistoryMatchesLiveNativeBlockItemIdentity(t *testing.T) {
	liveService, _ := setup(t, approveFixtureToolCall)
	live := openNative(t, liveService, "claude", "basic", "live")
	liveRef := resource.SessionRef{SessionID: live.Status.SessionID}
	subscription, err := liveService.SubscribeEvents(liveRef)
	require.NoError(t, err)
	defer subscription.Close()
	_, err = liveService.SendPrompt(fixture.Context(t), liveRef, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)

	liveItems := map[string]bool{}
	for {
		event, err := nextSubscription(subscription, fixture.Context(t))
		require.NoError(t, err)
		switch payload := event.Payload().(type) {
		case events.AgentThinking:
			require.Equal(t, fixture.ScopedItemID(live.Status.NativeID, payload.MessageID), event.ItemID)
			liveItems[payload.MessageID] = true
		case events.AgentMessage:
			require.Equal(t, fixture.ScopedItemID(live.Status.NativeID, payload.MessageID), event.ItemID)
			liveItems[payload.MessageID] = true
		case events.StateUpdate:
			state := event.Payload().(events.StateUpdate)
			if state.State == events.Idle && len(liveItems) > 0 {
				goto liveObserved
			}
		}
	}

liveObserved:
	require.Equal(t, map[string]bool{"msg-8:0": true, "msg-8:2": true, "msg-8:4": true}, liveItems)
	rows := []map[string]any{
		{"type": "user", "uuid": "history-user", "parentUuid": nil, "message": map[string]any{"role": "user", "content": "hello"}},
		{"type": "assistant", "uuid": "history-thinking", "parentUuid": "history-user", "apiBlockIndex": 0, "message": map[string]any{"id": "msg-8", "role": "assistant", "content": []any{map[string]any{"type": "thinking", "thinking": "reason one"}}}},
		{"type": "assistant", "uuid": "history-answer", "parentUuid": "history-thinking", "apiBlockIndex": 2, "message": map[string]any{"id": "msg-8", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "new answer"}}}},
		{"type": "assistant", "uuid": "history-second", "parentUuid": "history-answer", "apiBlockIndex": 4, "message": map[string]any{"id": "msg-8", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "second block"}}}},
	}
	svc, _, cwd, _ := ticket07HTTP(t, "", rows)
	page := ticket07History(t, svc, cwd)

	historyItems := map[string]bool{}
	for _, event := range page.Events {
		switch payload := event.Payload().(type) {
		case events.AgentThinking:
			require.Equal(t, fixture.ScopedItemID(fixture.ClaudeLoadID, payload.MessageID), event.ItemID)
			historyItems[payload.MessageID] = true
		case events.AgentMessage:
			require.Equal(t, fixture.ScopedItemID(fixture.ClaudeLoadID, payload.MessageID), event.ItemID)
			historyItems[payload.MessageID] = true
		}
	}
	require.Equal(t, liveItems, historyItems)
}

func eventKinds(records []events.SessionEvent) []string {
	kinds := make([]string, len(records))
	for i, e := range records {
		kinds[i] = e.Type()
	}
	return kinds
}

func eventItems(records []events.SessionEvent) []string {
	items := make([]string, len(records))
	for i, event := range records {
		items[i] = event.ItemID
	}
	return items
}

func ticket07Load(t *testing.T, svc *service.Service, cwd string) (*resource.SessionLoadAccepted, resource.SessionRef) {
	t.Helper()
	var a resource.SessionLoadAccepted
	require.NoError(t, fixture.SaveResult(&a)(svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: cwd, SessionID: fixture.ClaudeLoadID})))
	return &a, resource.SessionRef{SessionID: a.Session.Status.SessionID}
}

func ticket07Status(t *testing.T, svc *service.Service, ref resource.SessionRef, phase string) resource.Session {
	t.Helper()
	return ticket07StatusWithin(t, svc, ref, phase, 5*time.Second)
}

func ticket07StatusWithin(t *testing.T, svc *service.Service, ref resource.SessionRef, phase string, budget time.Duration) resource.Session {
	t.Helper()
	var r resource.Session
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var current resource.Session
		if err := fixture.SaveResult(&current)(svc.GetSession(ref)); !assert.NoError(collect, err, "last public load status: %+v", r.Status.HistoryLoad) {
			return
		}
		r = current
		if assert.NotNil(collect, r.Status.HistoryLoad, "public load status missing") {
			assert.Contains(collect, []string{phase, "failed", "canceled"}, r.Status.HistoryLoad.Phase, "last public load status: %+v", r.Status.HistoryLoad)
		}
	}, budget, time.Millisecond)
	require.Equal(t, phase, r.Status.HistoryLoad.Phase, "load status: %+v", r.Status.HistoryLoad)
	return r
}

func TestTicket07ClaudeUnlinkedNativeResultUsesSDKState(t *testing.T) {
	gate := ticket07NewGate(t)
	svc, url, cwd, _ := ticket07HTTP(t, "unlinked", fixture.ClaudeLoadRows(), func(setup *ticket07Setup) {
		setup.factory = func(factory runtime.CoreFactory) runtime.CoreFactory {
			return ticket07Factory{CoreFactory: factory, streamGate: gate}
		}
	})
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	_, ref := ticket07Load(t, svc, cwd)
	ticket07Entered(t, gate)
	c := fixture.NewRPCClient(t, url, "")
	observer, err := c.Subscribe(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID})
	require.NoError(t, err)
	defer observer.Close()
	release()
	for {
		event, err := observer.Next(fixture.Context(t))
		require.NoError(t, err)
		if state, ok := event.Payload().(events.StateUpdate); ok {
			require.Equal(t, events.Unknown, state.PreviousState)
			require.Equal(t, events.Idle, state.State)
			require.NotNil(t, event.Native)
			require.Contains(t, string(event.Native.Raw), `"session_state_changed"`)
			break
		}
	}
	ticket07Status(t, svc, ref, "completed")
	var receipt rpcwire.PromptReceipt
	for _, want := range []string{"live-1:0", "live-2:0"} {
		require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID}, (runtime.Input{Content: []events.ContentBlock{events.Text("ordinary unlinked response")}}).WithID(), nil)))
		sawMessage := false
		for {
			e, err := observer.Next(fixture.Context(t))
			require.NoError(t, err)
			if e.Type() == "agent.message" {
				require.False(t, sawMessage)
				require.Equal(t, fixture.ScopedItemID(fixture.ClaudeLoadID, want), e.ItemID)
				sawMessage = true
				meta := e.Meta["claude"].(map[string]any)
				require.NotContains(t, meta, "submission")
				require.NotContains(t, meta, "attribution")
				require.NotContains(t, meta, "raw")
				require.NotNil(t, e.Native)
				require.NotContains(t, string(e.Native.Raw), "user_message_uuid")
			}
			if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle {
				require.True(t, sawMessage, "SDK must preserve the native message before settlement")
				require.NotEqual(t, "work_attribution_unknown", p.StopReason, "MASS must not recreate its removed attribution state machine")
				break
			}
		}
	}
	var r resource.Session
	require.NoError(t, fixture.SaveResult(&r)(svc.GetSession(ref)))
	require.Equal(t, events.Idle, r.Status.State)
}

func TestTicket07ClaudeInvalidSourcesAndPartialUnsupportedHistory(t *testing.T) {
	for _, kind := range []string{"duplicate", "missing-parent", "cycle", "partial-line", "cwd", "session", "unsupported", "orphan-tool", "identity", "no-config"} {
		t.Run(kind, func(t *testing.T) {
			rows := fixture.ClaudeLoadRows()
			mode := ""
			switch kind {
			case "duplicate":
				rows[1]["uuid"] = "first"
			case "missing-parent":
				rows[1]["parentUuid"] = "not-retained"
			case "cycle":
				rows[0]["parentUuid"] = "last"
			case "unsupported":
				rows[1]["message"] = map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "image", "source": map[string]any{}}}}
			case "orphan-tool":
				rows[1]["type"] = "user"
				rows[1]["message"] = map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "no-call", "content": "bad"}}}
			case "identity":
				mode = "identity"
			}
			svc, url, cwd, _ := ticket07HTTP(t, mode, rows, func(s *ticket07Setup) {
				if kind == "no-config" {
					delete(s.env, "CLAUDE_CONFIG_DIR")
				}
				if kind == "partial-line" {
					f, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0)
					require.NoError(t, err)
					_, err = f.WriteString(`{"type":`)
					require.NoError(t, err)
					require.NoError(t, f.Close())
				}
				if kind == "cwd" || kind == "session" {
					b, err := os.ReadFile(s.path)
					require.NoError(t, err)
					old, newValue := cwdPlaceholder(s, kind)
					b = []byte(strings.ReplaceAll(string(b), old, newValue))
					require.NoError(t, os.WriteFile(s.path, b, 0o600))
				}
			})
			_, ref := ticket07Load(t, svc, cwd)
			r := ticket07Status(t, svc, ref, "failed")
			c := fixture.NewRPCClient(t, url, "")
			require.Eventually(t, func() bool {
				return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad.CleanupCompleted
			}, 5*time.Second, time.Millisecond)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			require.NotNil(t, r.Status.HistoryLoad.Error)
			var page store.HistoryPage
			if kind == "unsupported" || kind == "orphan-tool" {
				page = awaitLegacyHistory(t, svc, ref, store.HistoryQuery{}, r.Status.HistoryLoad.LastCommittedEventID)
				require.Len(t, page.Events, 1)
				require.Equal(t, "first", page.Events[0].Replay.NativeRecordID)
			} else {
				require.Empty(t, r.Status.HistoryLoad.LastCommittedEventID)
				require.NoError(t, fixture.SaveResult(&page)(svc.ListHistoryEvents(ref, store.HistoryQuery{})))
				require.Empty(t, page.Events)
				require.Nil(t, page.SyncedEventID)
				require.Empty(t, page.Next)
			}
			var input rpcwire.PromptReceipt
			require.Error(t, fixture.SaveResult(&input)(c.SendPromptV7(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID}, (runtime.Input{Content: []events.ContentBlock{events.Text("fenced")}}).WithID(), nil)))
			var a resource.SessionLoadAccepted
			require.Error(t, fixture.SaveResult(&a)(svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "replacement"}, RuntimeRef: "agent", Cwd: cwd, SessionID: fixture.ClaudeLoadID})))
		})
	}
}

func cwdPlaceholder(s *ticket07Setup, kind string) (string, string) {
	if kind == "session" {
		return fixture.ClaudeLoadID, "22222222-2222-4222-8222-222222222222"
	}
	b, _ := os.ReadFile(s.path)
	line, _, _ := strings.Cut(string(b), "\n")
	var row map[string]any
	_ = json.Unmarshal([]byte(line), &row)
	return row["cwd"].(string), "/synthetic-wrong-project"
}

func ticket07Many(n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := range n {
		var parent any
		if i > 0 {
			parent = fmt.Sprintf("row-%03d", i-1)
		}
		rows = append(rows, map[string]any{"type": "assistant", "uuid": fmt.Sprintf("row-%03d", i), "parentUuid": parent, "message": map[string]any{"id": "legitimately-repeated-message-id", "role": "assistant", "content": fmt.Sprintf("retained-%03d", i)}})
	}
	return rows
}

func TestTicket07ClaudeSingleRetainedQueryPreservesFirstLastAndHiddenParent(t *testing.T) {
	rows := ticket07Many(105)
	rows = append([]map[string]any{{"type": "system", "uuid": "hidden", "parentUuid": nil, "subtype": "compact_boundary"}}, rows...)
	rows[1]["parentUuid"] = "hidden"
	data := t.TempDir()
	svc, _, cwd, _ := ticket07HTTP(t, "", rows, func(s *ticket07Setup) { s.fileStoreDir = data })
	_, ref := ticket07Load(t, svc, cwd)
	// Scenario-local observation budget for 105 durable records, not a product SLA.
	r := ticket07StatusWithin(t, svc, ref, "completed", 30*time.Second)
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{Limit: 1000}, r.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 105)
	require.Equal(t, "row-000", page.Events[0].Replay.NativeRecordID)
	require.Equal(t, "hidden", page.Events[0].Replay.NativeParentID)
	require.Equal(t, "row-104", page.Events[104].Replay.NativeRecordID)
	for _, e := range page.Events {
		require.NotContains(t, e.Meta, "pagination", "SDK retains the main chain in one bounded query")
	}

	// Reopen through public file-store constructors to verify durable authority.
	metadata, err := backend.Open(data, metastore.Config{Backend: "file"}, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, metadata.Close()) }()
	saved, err := metadata.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "completed", saved.Status.HistoryLoad.Phase)
	records, err := eventfile.Open(data, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, records.Close()) }()
	persisted, err := records.ListHistory(ref.SessionID, store.HistoryQuery{Limit: 1000})
	require.NoError(t, err)
	require.Equal(t, page.Events, persisted.Events)
}

type ticket07Gate struct {
	entered, release chan struct{}
	once             sync.Once
}

func (g *ticket07Gate) wait(ctx context.Context) error {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type ticket07Factory struct {
	runtime.CoreFactory
	streamGate  *ticket07Gate
	cleanupGate *ticket07Gate
	finished    chan error
}

func (f ticket07Factory) New(name string, c runtime.Config) (runtime.Core, error) {
	d, err := f.CoreFactory.New(name, c)
	if err != nil {
		return nil, err
	}
	return &ticket07Core{Core: d, gate: f.streamGate, cleanupGate: f.cleanupGate, finished: f.finished}, nil
}

type ticket07Core struct {
	runtime.Core
	gate        *ticket07Gate
	cleanupGate *ticket07Gate
	finished    chan error
}

func (d *ticket07Core) NewSession(address runtime.Address) runtime.Session {
	return &ticket07Session{d.Core.NewSession(address), d}
}

type ticket07Session struct {
	runtime.Session
	owner *ticket07Core
}

func (session *ticket07Session) Events() events.Stream {
	d := session.owner
	stream := session.Session.Events()
	return &ticket07Stream{Stream: stream, gate: d.gate}
}

func (session *ticket07Session) Open(ctx context.Context, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	d := session.owner
	info, err := session.Session.Open(ctx, request)
	if d.finished != nil {
		d.finished <- err
	}
	return info, err
}

func (session *ticket07Session) CancelHistoryLoad(ctx context.Context) error {
	err := session.Session.CancelHistoryLoad(ctx)
	if err == nil && session.owner.cleanupGate != nil {
		return session.owner.cleanupGate.wait(ctx)
	}
	return err
}

type ticket07Stream struct {
	events.Stream
	gate *ticket07Gate
}

func (s *ticket07Stream) Next(ctx context.Context) (events.StreamItem, error) {
	e, err := s.Stream.Next(ctx)
	if err == nil && s.gate != nil && e.Event.Replay != nil && e.Event.Persistent() {
		if gateErr := s.gate.wait(ctx); gateErr != nil {
			return events.StreamItem{}, gateErr
		}
	}
	return e, err
}

type ticket07AppendGate struct {
	service.EventStore
	gate   *ticket07Gate
	record string
}

func (s *ticket07AppendGate) Append(id string, records []events.SessionEvent) (*string, error) {
	if len(records) > 0 && records[0].SessionName == "imported" && records[0].Replay != nil && (records[0].Replay.NativeRecordID == s.record || s.record == "" && records[0].Replay.NativeRecordID == "last") {
		_ = s.gate.wait(context.Background())
	}
	return s.EventStore.Append(id, records)
}

func ticket07NewGate(t *testing.T) *ticket07Gate {
	g := &ticket07Gate{entered: make(chan struct{}), release: make(chan struct{})}
	return g
}

func ticket07Entered(t *testing.T, g *ticket07Gate) {
	t.Helper()
	select {
	case <-g.entered:
	case <-fixture.Context(t).Done():
		t.Fatal("public observation boundary not reached")
	}
}

func TestTicket07ClaudeCrossReadDriftOrPageCancellation(t *testing.T) {
	for _, mode := range []string{"drift", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			gate := ticket07NewGate(t)
			var path string
			svc, url, cwd, _ := ticket07HTTP(t, "", ticket07Many(80), func(s *ticket07Setup) {
				path = s.path
				s.factory = func(f runtime.CoreFactory) runtime.CoreFactory {
					return ticket07Factory{CoreFactory: f, streamGate: gate}
				}
			})
			var once sync.Once
			release := func() { once.Do(func() { close(gate.release) }) }
			t.Cleanup(release)
			a, ref := ticket07Load(t, svc, cwd)
			ticket07Entered(t, gate)
			c := fixture.NewRPCClient(t, url, "")
			if mode == "drift" {
				b, err := os.ReadFile(path)
				require.NoError(t, err)
				b = []byte(strings.ReplaceAll(string(b), "retained-000", "rewritten000"))
				require.NoError(t, os.WriteFile(path, b, 0o600))
			} else {
				var status resource.HistoryLoadStatus
				require.NoError(t, fixture.SaveResult(&status)(svc.CancelHistoryLoad(fixture.Context(t), ref, a.LoadID)))
			}
			release()
			phase := "failed"
			if mode == "cancel" {
				phase = "canceled"
			}
			r := ticket07Status(t, svc, ref, phase)
			// Allow local durable drain, not a longer native stop or cancel SLA.
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				var current resource.Session
				if err := fixture.SaveResult(&current)(svc.GetSession(ref)); !assert.NoError(collect, err, "last public cleanup status: %+v", r.Status.HistoryLoad) {
					return
				}
				r = current
				if assert.NotNil(collect, r.Status.HistoryLoad, "public load status missing") {
					assert.True(collect, r.Status.HistoryLoad.CleanupCompleted, "last public cleanup status: %+v", r.Status.HistoryLoad)
				}
			}, 10*time.Second, time.Millisecond)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			p := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{Limit: 1000}, r.Status.HistoryLoad.LastCommittedEventID)
			require.NotEmpty(t, p.Events)
			require.Equal(t, "row-000", p.Events[0].Replay.NativeRecordID)
			require.Equal(t, events.Text("retained-000"), p.Events[0].Payload().(events.AgentMessage).Content[0], "committed facts are not reread or repaired")
			if mode == "cancel" {
				var healthy rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&healthy)(c.CreateSessionV7(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "healthy"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}})))
				href := resource.SessionRef{NativeID: healthy.Status.Agent.SessionID}
				var receipt rpcwire.PromptReceipt
				require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), href, (runtime.Input{Content: []events.ContentBlock{events.Text("healthy sibling")}}).WithID(), nil)))
				require.Eventually(t, func() bool {
					var page store.HistoryPage
					return fixture.SaveResult(&page)(c.HistoryV7(fixture.Context(t), href, store.HistoryQuery{})) == nil && len(page.Events) > 0
				}, 5*time.Second, time.Millisecond)
			}
		})
	}
}

func TestTicket07ClaudeNativeCompletedBeforeLocalDrainRemainsCancelable(t *testing.T) {
	gate := ticket07NewGate(t)
	finished := make(chan error, 1)
	svc, url, cwd, _ := ticket07HTTP(t, "", fixture.ClaudeLoadRows(), func(s *ticket07Setup) {
		s.history = func(h service.EventStore) service.EventStore {
			return &ticket07AppendGate{EventStore: h, gate: gate}
		}
		s.factory = func(f runtime.CoreFactory) runtime.CoreFactory {
			return ticket07Factory{CoreFactory: f, finished: finished}
		}
	})
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	t.Cleanup(release)
	a, ref := ticket07Load(t, svc, cwd)
	ticket07Entered(t, gate)
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-fixture.Context(t).Done():
		t.Fatal("native read did not finish independently of local append")
	}
	c := fixture.NewRPCClient(t, url, "")
	var r resource.Session
	require.Eventually(t, func() bool {
		return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad.NativeCompleted
	}, 5*time.Second, time.Millisecond)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
	var receipt rpcwire.PromptReceipt
	require.Error(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID}, (runtime.Input{Content: []events.ContentBlock{events.Text("not yet locally settled")}}).WithID(), nil)))
	var status resource.HistoryLoadStatus
	require.NoError(t, fixture.SaveResult(&status)(svc.CancelHistoryLoad(fixture.Context(t), ref, a.LoadID)))
	release()
	r = ticket07Status(t, svc, ref, "canceled")
	require.Eventually(t, func() bool {
		return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad.CleanupCompleted
	}, 5*time.Second, time.Millisecond)
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{}, r.Status.HistoryLoad.LastCommittedEventID)
	require.Len(t, page.Events, 2)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
}

func TestTicket07ClaudeCancelStartupAndOwnedInit(t *testing.T) {
	for _, mode := range []string{"startup", "init"} {
		t.Run(mode, func(t *testing.T) {
			gate := t.TempDir()
			cleanup := ticket07NewGate(t)
			finished := make(chan error, 1)
			svc, url, cwd, evidence := ticket07HTTP(t, mode, fixture.ClaudeLoadRows(), func(s *ticket07Setup) {
				s.env["LOAD_GATE"] = gate
				s.factory = func(f runtime.CoreFactory) runtime.CoreFactory {
					return ticket07Factory{CoreFactory: f, finished: finished, cleanupGate: cleanup}
				}
			})
			release := sync.OnceFunc(func() { close(cleanup.release) })
			t.Cleanup(release)
			a, ref := ticket07Load(t, svc, cwd)
			require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(gate, "ready")); return err == nil }, 5*time.Second, time.Millisecond)
			c := fixture.NewRPCClient(t, url, "")
			var status resource.HistoryLoadStatus
			require.NoError(t, fixture.SaveResult(&status)(svc.CancelHistoryLoad(fixture.Context(t), ref, a.LoadID)))
			select {
			case err := <-finished:
				require.ErrorIs(t, err, runtime.ErrResourcesReleased)
			case <-fixture.Context(t).Done():
				t.Fatal("cancel did not settle original startup read")
			}
			ticket07Entered(t, cleanup)
			r := ticket07Status(t, svc, ref, "canceled")
			require.False(t, r.Status.HistoryLoad.CleanupCompleted, "Service still awaits the cleanup acknowledgement")
			require.False(t, r.Status.HistoryLoad.NativeVerified)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			require.Eventually(t, func() bool {
				b, err := os.ReadFile(evidence)
				return err == nil && strings.Contains(string(b), `"released"`)
			}, 5*time.Second, time.Millisecond)
			release()
			require.Eventually(t, func() bool {
				return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad != nil && r.Status.HistoryLoad.CleanupCompleted
			}, 5*time.Second, time.Millisecond)
			require.Equal(t, a.LoadID, r.Status.HistoryLoad.LoadID)
			require.Equal(t, "canceled", r.Status.HistoryLoad.Phase)
			require.False(t, r.Status.HistoryLoad.NativeVerified)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			var receipt rpcwire.PromptReceipt
			require.Error(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), resource.SessionRef{NativeID: fixture.ClaudeLoadID}, (runtime.Input{Content: []events.ContentBlock{events.Text("not verified")}}).WithID(), nil)))
		})
	}
}

func TestTicket07ClaudeOverload205CancellationSettlesAndPeerSurvives(t *testing.T) {
	gate := ticket07NewGate(t)
	svc, url, cwd, _ := ticket07HTTP(t, "", ticket07Many(205), func(s *ticket07Setup) {
		s.history = func(h service.EventStore) service.EventStore {
			return &ticket07AppendGate{EventStore: h, gate: gate, record: "row-000"}
		}
	})
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	t.Cleanup(release)
	a, ref := ticket07Load(t, svc, cwd)
	ticket07Entered(t, gate)
	r := ticket07Status(t, svc, ref, "failed")
	require.Equal(t, "session_delivery_overloaded", r.Status.HistoryLoad.Error.Reason)
	require.False(t, r.Status.HistoryLoad.CleanupCompleted)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
	c := fixture.NewRPCClient(t, url, "")
	var status resource.HistoryLoadStatus
	cancelStarted := time.Now()
	require.NoError(t, fixture.SaveResult(&status)(svc.CancelHistoryLoad(fixture.Context(t), ref, a.LoadID)), "cancel must not wait for the blocked append")
	t.Logf("cancel returned with blocked append in %s; cleanup confirmed=%t", time.Since(cancelStarted), status.CleanupCompleted)
	drainStarted := time.Now()
	release()
	require.Eventually(t, func() bool {
		return fixture.SaveResult(&r)(svc.GetSession(ref)) == nil && r.Status.HistoryLoad.CleanupCompleted
	}, 20*time.Second, 10*time.Millisecond, "original overload responsibility must settle after releasing the public sink")
	require.Equal(t, "session_delivery_overloaded", r.Status.HistoryLoad.Error.Reason)
	page := awaitLegacyHistory(t, svc, ref, store.HistoryQuery{Limit: 1000}, r.Status.HistoryLoad.LastCommittedEventID)
	require.NotEmpty(t, page.Events)
	require.LessOrEqual(t, len(page.Events), 205)
	t.Logf("cleanup confirmed after release in %s; retained facts=%d/205; overload remains explicit failure", time.Since(drainStarted), len(page.Events))
	var healthy rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&healthy)(c.CreateSessionV7(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "healthy"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}})))
	var receipt rpcwire.PromptReceipt
	href := resource.SessionRef{NativeID: healthy.Status.Agent.SessionID}
	require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), href, (runtime.Input{Content: []events.ContentBlock{events.Text("healthy after overloaded replay")}}).WithID(), nil)))
	require.Eventually(t, func() bool {
		var p store.HistoryPage
		return fixture.SaveResult(&p)(c.HistoryV7(fixture.Context(t), href, store.HistoryQuery{})) == nil && len(p.Events) > 0
	}, 5*time.Second, time.Millisecond)
}

func awaitLegacyHistory(t *testing.T, svc *service.Service, ref resource.SessionRef, query store.HistoryQuery, eventID string) store.HistoryPage {
	t.Helper()
	return fixture.AwaitHistory(t, eventID, func(page *store.HistoryPage) error {
		return fixture.SaveResult(page)(svc.ListHistoryEvents(ref, query))
	})
}
