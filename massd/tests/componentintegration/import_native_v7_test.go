package componentintegration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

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
	client := openV7Client(t, openV7Endpoint(t, "sqlite", map[string]runtime.CoreFactory{"codex": codex.Factory{}}))
	require.NoError(t, client.CreateRuntime(t.Context(), resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": "ws" + strings.TrimPrefix(peer.URL, "http")}}},
	}, nil))
	require.NoError(t, client.StartRuntime(t.Context(), "agent", nil))
	metadata := resource.Metadata{Namespace: "demo", Name: "imported"}
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/remote"}
	for _, test := range []struct{ id, code string }{
		{"missing", "not_found"}, {"wrong-directory", "failed_precondition"}, {"drift", "failed_precondition"}, {"oversized", "resource_exhausted"},
	} {
		_, err := client.ImportSessionV7(t.Context(), metadata, spec, test.id)
		var issue *runtime.OperationError
		require.ErrorAs(t, err, &issue, test.id)
		require.Equal(t, test.code, issue.Code, test.id)
		_, err = client.GetSessionV7(t.Context(), resource.SessionRef{NativeID: test.id})
		var notFound *runtime.OperationError
		require.ErrorAs(t, err, &notFound)
		require.Equal(t, "not_found", notFound.Code)
	}
	for _, test := range []struct {
		id    string
		count int
	}{{"empty", 0}, {"paged", 125}} {
		metadata.Name = test.id
		imported, err := client.ImportSessionV7(t.Context(), metadata, spec, test.id)
		require.NoError(t, err)
		require.EqualValues(t, "offline", imported.Status.State)
		page, err := client.HistoryV7(t.Context(), resource.SessionRef{NativeID: test.id}, store.HistoryQuery{Limit: 200})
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
	client := openV7Client(t, openV7Endpoint(t, "sqlite", map[string]runtime.CoreFactory{"claude": claude.Factory{}}))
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
	require.NoError(t, client.CreateRuntime(t.Context(), resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{
			"launch": map[string]any{"executable": "/usr/bin/false", "env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config})},
		}},
	}, nil))
	require.NoError(t, client.StartRuntime(t.Context(), "agent", nil))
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
	page, err := client.HistoryV7(t.Context(), resource.SessionRef{NativeID: id}, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 4)
	require.Equal(t, "first", page.Events[0].Payload().(agent.DialogueUser).NativeItemID)
	require.Equal(t, "saved-tool", page.Events[2].Payload().(agent.ToolCallPayload).ToolCallID)
	require.Equal(t, "saved-tool", page.Events[3].Payload().(agent.ToolResultPayload).ToolCallID)
	after, err := os.ReadFile(transcript)
	require.NoError(t, err)
	require.Equal(t, data.Bytes(), after)
}
