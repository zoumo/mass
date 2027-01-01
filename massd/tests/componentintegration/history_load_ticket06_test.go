package componentintegration_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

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
		assert.NoError(t, svc.Shutdown(c))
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

func codexImport(t *testing.T, svc *service.Service, cwd, name string) (resource.Session, error) {
	t.Helper()
	return svc.ImportSession(fixture.Context(t), resource.Metadata{Namespace: "one", Name: name},
		resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}, "native-thread")
}

func requireReadOnlyCodexCalls(t *testing.T, evidence string) []fixture.NativeCall {
	t.Helper()
	calls := fixture.ReadNativeCalls(t, evidence)
	require.NotEmpty(t, calls)
	for _, call := range calls {
		require.Equal(t, calls[0].PID, call.PID)
		require.Contains(t, []string{"initialize", "initialized", "config/read", "thread/read", "thread/read/result", "thread/items/list"}, call.Method, "import must not attach or send")
	}
	return calls
}

func importSource(t *testing.T, event events.SessionEvent) map[string]any {
	t.Helper()
	require.Nil(t, event.Replay)
	require.NotNil(t, event.Agent)
	source, ok := event.Meta["nativeImport"].(map[string]any)
	require.True(t, ok)
	return source
}

func TestCodexImportCwdAlias(t *testing.T) {
	for _, same := range []bool{true, false} {
		name := "wrong-directory"
		if same {
			name = "same-directory"
		}
		t.Run(name, func(t *testing.T) {
			evidence := filepath.Join(t.TempDir(), "peer.jsonl")
			svc, cwd := ticket06Service(t, "import-paged", map[string]string{"LOAD_EVIDENCE": evidence})
			requested := filepath.Join(t.TempDir(), "workspace")
			target := cwd
			if !same {
				target = t.TempDir()
			}
			require.NoError(t, os.Symlink(target, requested))
			saved, err := codexImport(t, svc, requested, "imported")
			requireReadOnlyCodexCalls(t, evidence)
			if !same {
				require.Error(t, err)
				_, err = svc.GetSession(resource.SessionRef{NativeID: "native-thread"})
				require.ErrorIs(t, err, store.ErrNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, requested, saved.Spec.Cwd)
			require.Equal(t, cwd, saved.Recovery.LocalCwd)
			require.NotEqual(t, saved.Status.NativeID, saved.Status.SessionID)
			require.EqualValues(t, "offline", saved.Status.State)
		})
	}
}

func TestCodexImportPreservesPagedFactOrderAndRepeatedNativeIDs(t *testing.T) {
	for _, last := range []string{"last", "first"} {
		t.Run(last, func(t *testing.T) {
			evidence := filepath.Join(t.TempDir(), "peer.jsonl")
			mode := "import-paged"
			if last == "first" {
				mode += "-repeat"
			}
			svc, cwd := ticket06Service(t, mode, map[string]string{"LOAD_EVIDENCE": evidence})
			saved, err := codexImport(t, svc, cwd, "imported")
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: saved.Status.SessionID}
			page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: 2})
			require.NoError(t, err)
			require.Len(t, page.Events, 2)
			require.NotEmpty(t, page.Next)
			tail, err := svc.ListHistoryEvents(ref, store.HistoryQuery{After: page.Next})
			require.NoError(t, err)
			require.Len(t, tail.Events, 1)
			require.Empty(t, tail.Next)
			facts := append(page.Events, tail.Events...)
			var ids, parents []any
			for _, fact := range facts {
				source := importSource(t, fact)
				ids = append(ids, source["recordId"])
				parents = append(parents, source["parentId"])
				require.Equal(t, "native-thread", fact.Agent.SessionID)
				require.Equal(t, saved.Status.SessionID, fact.SessionID)
			}
			require.Equal(t, []any{"first", "answer", last}, ids)
			require.Equal(t, []any{"turn-z", "turn-z", "turn-a"}, parents)
			require.Equal(t, events.Text("saved first"), facts[0].Payload().(agent.DialogueUser).Content[0])
			require.Equal(t, events.Text("saved answer"), facts[1].Payload().(events.AgentMessage).Content[0])
			require.Equal(t, events.Text("saved last"), facts[2].Payload().(events.AgentMessage).Content[0])
			require.NotEqual(t, facts[0].EventID, facts[2].EventID)
			require.NotEqual(t, facts[0].ItemID, facts[2].ItemID)
			var cursors []any
			for _, call := range requireReadOnlyCodexCalls(t, evidence) {
				if call.Method == "thread/items/list" {
					require.Equal(t, "asc", call.Params["sortDirection"])
					cursors = append(cursors, call.Params["cursor"])
				}
			}
			require.Equal(t, []any{nil, "item/+:next", nil, "item/+:next"}, cursors)
		})
	}
}

func TestCodexImportRejectsUnverifiedSourceOrPartialPages(t *testing.T) {
	for _, mode := range []string{
		"cold-import:pre:active", "cold-import:pre:unknown", "cold-import:pre:systemError", "cold-import:pre:source",
		"cold-import:pre:id", "cold-import:pre:cwd", "cold-import:pre:outsideHome", "cold-import:pre:relativePath",
		"cold-import:after:sessionId", "cold-import:after:cwd", "cold-import:after:createdAt",
		"cold-import:after:source", "cold-import:after:path", "cold-import:after:updatedAt", "cold-import:after:preview",
		"import-paged-drift", "import-paged-omitted", "import-paged-loop", "import-paged-unsupported",
	} {
		t.Run(mode, func(t *testing.T) {
			evidence := filepath.Join(t.TempDir(), "peer.jsonl")
			svc, cwd := ticket06Service(t, mode, map[string]string{"LOAD_EVIDENCE": evidence})
			for _, name := range []string{"failed", "retry"} {
				_, err := codexImport(t, svc, cwd, name)
				require.Error(t, err)
				for _, ref := range []resource.SessionRef{{Namespace: "one", Name: name}, {NativeID: "native-thread"}} {
					_, err = svc.GetSession(ref)
					require.ErrorIs(t, err, store.ErrNotFound)
					_, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
					require.ErrorIs(t, err, store.ErrNotFound)
				}
			}
			requireReadOnlyCodexCalls(t, evidence)
		})
	}
}

func TestCodexImportRetainsToolEvidenceAndFiveContentKinds(t *testing.T) {
	evidence := filepath.Join(t.TempDir(), "peer.jsonl")
	svc, cwd := ticket06Service(t, "import-paged-rich", map[string]string{"LOAD_EVIDENCE": evidence})
	session, err := codexImport(t, svc, cwd, "rich")
	require.NoError(t, err)
	requireReadOnlyCodexCalls(t, evidence)
	page, err := svc.ListHistoryEvents(resource.SessionRef{SessionID: session.Status.SessionID}, store.HistoryQuery{})
	require.NoError(t, err)
	kinds := map[string]bool{}
	calls := map[string]events.ToolCall{}
	results := map[string]events.ToolResult{}
	thoughts := map[string][]events.ContentBlock{}
	for _, fact := range page.Events {
		kinds[fact.Type()] = true
		switch payload := fact.Payload().(type) {
		case events.ToolCall:
			calls[payload.ToolCallID] = payload
		case events.ToolResult:
			results[payload.ToolCallID] = payload
		case events.AgentThinking:
			thoughts[importSource(t, fact)["recordId"].(string)] = payload.Content
		}
	}
	require.Len(t, kinds, 5)
	require.Len(t, calls, 7)
	require.Equal(t, "ok", *results["shell"].RawOutput)
	require.Nil(t, calls["no-output"].RawOutput)
	require.Equal(t, "unavailable", calls["no-output"].Output.Availability)
	omitted, err := json.Marshal(calls["no-output"])
	require.NoError(t, err)
	require.NotContains(t, string(omitted), `"rawOutput"`)
	require.NotContains(t, results, "no-output")
	t.Run("null-is-present", func(t *testing.T) {
		result := results["null-output"]
		require.NotNil(t, result.RawOutput, "explicit null is not omitted")
		require.Nil(t, *result.RawOutput)
		require.Equal(t, "provided", result.Output.Availability)
		wire, err := json.Marshal(result)
		require.NoError(t, err)
		require.Contains(t, string(wire), `"rawOutput":null`)
		var decoded events.ToolResult
		require.NoError(t, json.Unmarshal(wire, &decoded))
		require.Equal(t, result, decoded)
	})
	t.Run("empty-is-present", func(t *testing.T) {
		require.NotNil(t, results["empty-output"].RawOutput)
		require.Equal(t, "", *results["empty-output"].RawOutput)
	})
	t.Run("truncation-is-preserved", func(t *testing.T) {
		require.NotNil(t, results["truncated-output"].RawOutput)
		require.Equal(t, "partial", *results["truncated-output"].RawOutput)
		require.NotNil(t, results["truncated-output"].Output)
		require.Equal(t, "truncated", results["truncated-output"].Output.Completeness)
		require.Equal(t, calls["truncated-output"].Output, results["truncated-output"].Output)
	})
	require.Contains(t, results, "mcp")
	require.Contains(t, results, "dynamic")
	for id, result := range results {
		require.Contains(t, calls, id)
		require.Equal(t, calls[id].Kind, result.Kind)
		require.Equal(t, calls[id].ToolName, result.ToolName)
		require.Equal(t, calls[id].Provider, result.Provider)
	}
	require.Equal(t, json.Number("9007199254740993"), calls["mcp"].RawInput.(map[string]any)["number"])
	require.Equal(t, map[string][]events.ContentBlock{
		"thought":              {events.Text("retained thought")},
		"thought-content-only": {events.Text("content-only thought")},
	}, thoughts)
}
