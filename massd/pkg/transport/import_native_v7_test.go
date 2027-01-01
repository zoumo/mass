package transport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestImportNativeV7CodexReadOnlyPages(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		scans := map[string]int{}
		for {
			var request struct {
				ID     json.RawMessage
				Method string
				Params struct{ ThreadID, Cursor string }
			}
			if conn.ReadJSON(&request) != nil {
				return
			}
			id := request.Params.ThreadID
			var result any
			switch request.Method {
			case "initialize":
				result = map[string]any{"userAgent": "fixture", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux"}
			case "initialized":
				continue
			case "thread/read":
				if id == "missing" {
					if err := conn.WriteJSON(map[string]any{"id": request.ID, "error": map[string]any{"code": -32600, "message": "thread not found"}}); err != nil {
						t.Error(err)
					}
					continue
				}
				cwd := "/remote"
				if id == "wrong-directory" {
					cwd = "/different"
				}
				result = map[string]any{"thread": map[string]any{
					"id": id, "sessionId": "native-tree", "cwd": cwd, "cliVersion": "synthetic", "createdAt": 1,
					"updatedAt": 2, "modelProvider": "fixture", "ephemeral": false, "preview": "", "source": "appServer",
					"status": map[string]any{"type": "notLoaded"}, "turns": []any{}, "historyMode": "paginated", "projectId": nil,
				}}
			case "thread/items/list":
				var next any
				items := make([]any, 0)
				start, until := 0, 100
				if request.Params.Cursor == "" {
					scans[id]++
					next = "next"
				} else {
					start, until = 100, 125
				}
				switch id {
				case "empty":
					until, next = 0, nil
				case "oversized":
					until = runtime.ImportRecordLimit + 1
				}
				for index := start; index < until; index++ {
					text := "same text"
					if id == "drift" {
						text = fmt.Sprintf("revision %d", scans[id])
					}
					items = append(items, map[string]any{"turnId": "turn", "item": map[string]any{
						"type": "agentMessage", "id": fmt.Sprintf("item-%d", index), "text": text,
					}})
				}
				result = map[string]any{"data": items, "nextCursor": next}
			default:
				t.Errorf("import used non-read-only native method %q", request.Method)
				return
			}
			if err := conn.WriteJSON(map[string]any{"id": request.ID, "result": result}); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(peer.Close)
	api, _, _ := newObserveV7Fixture(t, "sqlite", map[string]runtime.CoreFactory{"codex": codex.Factory{}})
	_, err := api.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": "ws" + strings.TrimPrefix(peer.URL, "http")}}},
	})
	require.NoError(t, err)
	_, err = api.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	client := newLifecycleV7Client(t, servePromptV7Test(t, api))
	metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/remote"}
	for _, test := range []struct{ id, code string }{
		{"missing", "not_found"}, {"wrong-directory", "failed_precondition"}, {"drift", "failed_precondition"}, {"oversized", "resource_exhausted"},
	} {
		_, err := client.ImportSessionV7(t.Context(), metadata, spec, test.id)
		var issue *runtime.OperationError
		require.ErrorAs(t, err, &issue, test.id)
		require.Equal(t, test.code, issue.Code, test.id)
		_, err = api.GetSession(resource.SessionRef{NativeID: test.id})
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	for _, test := range []struct {
		id    string
		count int
	}{{"empty", 0}, {"paged", 125}} {
		metadata.Name = test.id
		imported, err := client.ImportSessionV7(t.Context(), metadata, spec, test.id)
		require.NoError(t, err)
		require.EqualValues(t, "offline", imported.Status.State)
		page, err := api.ListHistoryEvents(resource.SessionRef{NativeID: test.id}, store.HistoryQuery{Limit: 200})
		require.NoError(t, err)
		require.Len(t, page.Events, test.count)
		if test.count != 0 {
			require.Equal(t, "item-124", page.Events[124].Payload().(agent.AgentMessage).MessageID)
			require.Nil(t, page.Events[124].Native)
			require.Equal(t, "mainline", page.Events[124].Meta["nativeImport"].(map[string]any)["assistantSource"])
		}
	}
}

func TestImportNativeV7ClaudeReadsProjectWithoutProcess(t *testing.T) {
	api, _, _ := newObserveV7Fixture(t, "sqlite", map[string]runtime.CoreFactory{"claude": claude.Factory{}})
	config := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	id := fixture.ClaudeLoadID
	projectKey := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
	transcript := filepath.Join(config, "projects", projectKey, id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o700))
	rows := fixture.ClaudeLoadRows()
	rows[1]["message"].(map[string]any)["content"] = []any{
		map[string]any{"type": "text", "text": "last retained"},
		map[string]any{"type": "tool_use", "id": "saved-tool", "name": "Read", "input": map[string]any{"path": "fixture"}},
	}
	rows = append(rows, map[string]any{
		"type": "user", "uuid": "tool-output", "parentUuid": "last",
		"message": map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "tool_result", "tool_use_id": "saved-tool", "content": "retained result",
		}}},
	})
	var data bytes.Buffer
	for _, row := range rows {
		row["sessionId"], row["cwd"] = id, cwd
		require.NoError(t, json.NewEncoder(&data).Encode(row))
	}
	require.NoError(t, os.WriteFile(transcript, bytes.ReplaceAll(data.Bytes(), []byte(cwd), []byte("/different")), 0o600))
	_, err = api.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{
			"launch": map[string]any{"executable": "/usr/bin/false", "env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config})},
		}},
	})
	require.NoError(t, err)
	_, err = api.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	client := newLifecycleV7Client(t, servePromptV7Test(t, api))
	metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: cwd, DisableNativeEvents: true}
	_, err = client.ImportSessionV7(t.Context(), metadata, spec, id)
	var issue *runtime.OperationError
	require.ErrorAs(t, err, &issue)
	require.Equal(t, "import_source_unverified", issue.Reason)
	require.NoError(t, os.WriteFile(transcript, data.Bytes(), 0o600))
	imported, err := client.ImportSessionV7(t.Context(), metadata, spec, id)
	require.NoError(t, err)
	require.EqualValues(t, "offline", imported.Status.State)
	require.True(t, imported.Spec.DisableNativeEvents)
	page, err := api.ListHistoryEvents(resource.SessionRef{NativeID: id}, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 4)
	require.Equal(t, "first", page.Events[0].Payload().(agent.DialogueUser).NativeItemID)
	require.Equal(t, "saved-tool", page.Events[2].Payload().(agent.ToolCallPayload).ToolCallID)
	require.Equal(t, "saved-tool", page.Events[3].Payload().(agent.ToolResultPayload).ToolCallID)
	after, err := os.ReadFile(transcript)
	require.NoError(t, err)
	require.Equal(t, data.Bytes(), after)
	t.Run("handoff-after-restart", assertClaudeImportHandoffAfterRestart)
}

func assertClaudeImportHandoffAfterRestart(t *testing.T) {
	t.Helper()
	config := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	id := fixture.ClaudeLoadID
	projectKey := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
	transcript := filepath.Join(config, "projects", projectKey, id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o700))
	rows := fixture.ClaudeLoadRows()
	rows[1]["isSynthetic"] = true
	expected := map[string]string{"last retained": "synthetic"}
	parent := "last"
	for _, answer := range []struct {
		id, text, source string
		metadata         map[string]any
	}{
		{"child", "Child task answer", "subtask", map[string]any{"parent_tool_use_id": "child-tool", "cwd": cwd}},
		{"unknown", "Answer without project evidence", "unverified", nil},
		{"normal", "Ordinary retained answer", "mainline", map[string]any{"cwd": cwd}},
	} {
		row := map[string]any{
			"type": "assistant", "uuid": answer.id, "parentUuid": parent,
			"message": map[string]any{"id": answer.id, "role": "assistant", "content": answer.text},
		}
		maps.Copy(row, answer.metadata)
		rows = append(rows, row)
		expected[answer.text] = answer.source
		parent = answer.id
	}
	rows[0]["cwd"], rows[1]["cwd"] = cwd, cwd
	var data bytes.Buffer
	for _, row := range rows {
		row["sessionId"] = id
		require.NoError(t, json.NewEncoder(&data).Encode(row))
	}
	require.NoError(t, os.WriteFile(transcript, data.Bytes(), 0o600))

	dir := t.TempDir()
	connection, meta, shutdown := openSessionV7Service(t, dir, map[string]runtime.CoreFactory{"claude": claude.Factory{}})
	claudeRuntime, err := connection.api.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{
			"launch": map[string]any{"executable": "/usr/bin/false", "env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config})},
		}},
	})
	require.NoError(t, err)
	_, err = connection.api.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	original := newLifecycleV7Client(t, servePromptV7Test(t, connection.api))
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: cwd}
	_, err = original.ImportSessionV7(t.Context(), resource.Metadata{Namespace: "demo", Name: "imported"}, spec, id)
	require.NoError(t, err)
	legacy, err := meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "legacy"},
		Spec:     spec,
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "retained-legacy", State: "offline"},
		Recovery: resource.SessionRecovery{ImportedThrough: 1, LocalCwd: cwd, RuntimeUID: claudeRuntime.Metadata.UID, RuntimeGeneration: claudeRuntime.Metadata.Generation},
	})
	require.NoError(t, err)
	shutdown()
	seedLegacyImportHandoff(t, dir, legacy)

	target := newHandoffV7Driver("dest")
	reopened, _, _ := openSessionV7Service(t, dir, map[string]runtime.CoreFactory{"codex": handoffV7Factory{target}})
	addPromptV7TestRuntime(t, reopened.api, "dest", "codex")
	client := newLifecycleV7Client(t, servePromptV7Test(t, reopened.api))
	ref := resource.SessionRef{Namespace: "demo", Name: "imported"}
	page, err := reopened.api.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
	require.NoError(t, err)
	observed := make(map[string]string)
	for _, event := range page.Events {
		require.Equal(t, &events.AgentOrigin{RuntimeName: "agent", SessionID: id}, event.Agent)
		message := event.Payload().(agent.AgentMessage)
		observed[message.Content[0].Text.Text] = event.Meta["nativeImport"].(map[string]any)["assistantSource"].(string)
	}
	require.Equal(t, expected, observed)
	for _, example := range []struct {
		name, include string
		exclude       []string
	}{
		{"imported", "Ordinary retained answer", []string{"last retained", "Child task answer", "Answer without project evidence"}},
		{"legacy", "Ordinary live answer", []string{"Legacy answer without provenance"}},
	} {
		ref.Name = example.name
		result, err := client.HandoffSessionV7(t.Context(), ref, resource.SessionHandoffTarget{RuntimeRef: "dest"})
		require.NoError(t, err)
		require.Empty(t, target.sent)
		_, err = client.SendPromptFromSessionV7(t.Context(), result.Session, runtime.Input{Content: []agent.ContentBlock{events.Text("New question")}})
		require.NoError(t, err)
		offered := <-target.sent
		require.Equal(t, result.Session.Status.Agent.SessionID, offered.nativeID)
		sent := offered.input.Content[0].Text.Text
		require.Contains(t, sent, "Assistant: "+fmt.Sprintf("%q", example.include))
		require.Contains(t, sent, "Current user request:\nNew question")
		for _, text := range example.exclude {
			require.NotContains(t, sent, text)
		}
	}
}

func seedLegacyImportHandoff(t *testing.T, dir string, session resource.Session) {
	t.Helper()
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, history.Close()) }()
	source := events.NewSource()
	records := make([]events.SessionEvent, 0, 2)
	for _, answer := range []struct {
		id, text string
		meta     map[string]any
	}{
		{"legacy", "Legacy answer without provenance", map[string]any{
			"nativeImport": map[string]any{"recordId": "legacy", "parentId": "first", "ordinal": 0},
		}},
		{"live", "Ordinary live answer", nil},
	} {
		event, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), SessionID: session.Status.SessionID, Namespace: session.Metadata.Namespace,
			SessionName: session.Metadata.Name, ItemID: answer.id, Time: time.Now(), Meta: answer.meta,
			Agent: &events.AgentOrigin{RuntimeName: session.Spec.RuntimeRef, SessionID: session.Status.NativeID},
		}, events.AgentMessage{MessageID: answer.id, Content: []agent.ContentBlock{events.Text(answer.text)}}, source)
		require.NoError(t, err)
		records = append(records, event)
	}
	_, err = history.Append(session.Status.SessionID, records)
	require.NoError(t, err)
}
