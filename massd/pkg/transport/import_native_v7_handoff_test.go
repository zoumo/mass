package transport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestImportNativeV7ClaudeHandoffAfterRestart(t *testing.T) {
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
	original := newLifecycleV7Client(t, serveImportHandoffV7(t, connection.api))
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
	client := newLifecycleV7Client(t, serveImportHandoffV7(t, reopened.api))
	ref := resource.SessionRef{Namespace: "demo", Name: "imported"}
	query := store.HistoryQuery{Types: []string{"agent.message"}}
	page, err := client.HistoryV7(t.Context(), ref, query)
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
	ref.Name = "imported"
	retained, err := client.HistoryV7(t.Context(), ref, query)
	require.NoError(t, err)
	require.Equal(t, page.Events, retained.Events)
	after, err := os.ReadFile(transcript)
	require.NoError(t, err)
	require.Equal(t, data.Bytes(), after)
}

func serveImportHandoffV7(t *testing.T, api API) string {
	t.Helper()
	server, err := New(api, Options{WriteTimeout: time.Second, ServerVersion: "test"})
	require.NoError(t, err)
	endpoint := httptest.NewServer(server)
	t.Cleanup(endpoint.Close)
	t.Cleanup(server.Shutdown)
	return observeV7URL(endpoint)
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
