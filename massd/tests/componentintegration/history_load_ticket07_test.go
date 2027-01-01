package componentintegration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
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

func claudeImport(t *testing.T, svc *service.Service, cwd string) (resource.Session, error) {
	t.Helper()
	return svc.ImportSession(fixture.Context(t), resource.Metadata{Namespace: "one", Name: "imported"},
		resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd}}, fixture.ClaudeLoadID)
}

func TestClaudeImportKeepsOrderedBusinessFactsAndNativeCoordinates(t *testing.T) {
	rows := fixture.ClaudeLoadRows()
	rows[0]["timestamp"] = "2026-10-01T01:02:03Z"
	rows[1]["message"] = map[string]any{"role": "assistant", "id": "message", "content": []any{
		map[string]any{"type": "thinking", "thinking": "retained summary", "signature": "private signature"},
		map[string]any{"type": "text", "text": "before tools"},
		map[string]any{"type": "tool_use", "id": "tool", "name": "Read", "input": map[string]any{"value": 123}},
		map[string]any{"type": "text", "text": "after tool"},
		map[string]any{"type": "thinking", "signature": "signature only"},
	}}
	rows = append(rows, map[string]any{"type": "user", "uuid": "result", "parentUuid": "last", "message": map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "tool", "content": "retained output"},
	}}})
	svc, _, cwd, evidence := ticket07HTTP(t, "", rows)
	session, err := claudeImport(t, svc, cwd)
	require.NoError(t, err)
	require.EqualValues(t, "offline", session.Status.State)
	require.NoFileExists(t, evidence, "read-only import does not launch Claude")
	page, err := svc.ListHistoryEvents(resource.SessionRef{SessionID: session.Status.SessionID}, store.HistoryQuery{})
	require.NoError(t, err)
	require.Equal(t, []string{"dialogue.user", "agent.thinking", "agent.message", "agent.tool_call", "agent.message", "agent.tool_result"}, eventKinds(page.Events))
	require.Equal(t, "2026-10-01T01:02:03Z", page.Events[0].Time.UTC().Format(time.RFC3339))
	require.Equal(t, events.Text("retained summary"), page.Events[1].Payload().(events.AgentThinking).Content[0])
	require.Equal(t, events.Text("before tools"), page.Events[2].Payload().(events.AgentMessage).Content[0])
	require.Equal(t, events.Text("after tool"), page.Events[4].Payload().(events.AgentMessage).Content[0])
	require.NotEqual(t, page.Events[2].ItemID, page.Events[4].ItemID)
	call := page.Events[3].Payload().(events.ToolCall)
	result := page.Events[5].Payload().(events.ToolResult)
	require.Equal(t, "tool", result.ToolCallID)
	require.Equal(t, call.ToolCallID, result.ToolCallID)
	require.Equal(t, call.ToolName, result.ToolName)
	require.Equal(t, call.Kind, result.Kind)
	require.Equal(t, call.Provider, result.Provider)
	require.NotNil(t, result.RawOutput)
	require.Equal(t, "retained output", *result.RawOutput)
	for index, event := range page.Events {
		scope := importSource(t, event)
		require.Equal(t, fixture.ClaudeLoadID, event.Agent.SessionID)
		require.Nil(t, event.Native)
		require.NotContains(t, event.Meta, "nativeRaw")
		switch {
		case index == 0:
			require.Equal(t, "first", scope["recordId"])
		case index == 5:
			require.Equal(t, "result", scope["recordId"])
			require.Equal(t, "last", scope["parentId"])
		default:
			require.Equal(t, "last", scope["recordId"])
			require.Equal(t, "first", scope["parentId"])
			require.Equal(t, json.Number(strconv.Itoa(index-1)), scope["ordinal"])
		}
	}
}

func eventKinds(records []events.SessionEvent) []string {
	kinds := make([]string, len(records))
	for i, e := range records {
		kinds[i] = e.Type()
	}
	return kinds
}

func TestClaudeImportRejectsCorruptOrUnverifiableSources(t *testing.T) {
	for _, kind := range []string{"duplicate", "missing-parent", "cycle", "partial-line", "cwd", "session", "unsupported", "orphan-tool", "no-config"} {
		t.Run(kind, func(t *testing.T) {
			rows := fixture.ClaudeLoadRows()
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
			}
			svc, _, cwd, evidence := ticket07HTTP(t, "", rows, func(s *ticket07Setup) {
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
			_, err := claudeImport(t, svc, cwd)
			require.Error(t, err)
			require.NoFileExists(t, evidence, "corrupt source does not launch Claude")
			for _, ref := range []resource.SessionRef{{Namespace: "one", Name: "imported"}, {NativeID: fixture.ClaudeLoadID}} {
				_, err = svc.GetSession(ref)
				require.ErrorIs(t, err, store.ErrNotFound)
				_, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.ErrorIs(t, err, store.ErrNotFound)
			}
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
	svc, _, cwd, evidence := ticket07HTTP(t, "", rows, func(s *ticket07Setup) { s.fileStoreDir = data })
	saved, err := claudeImport(t, svc, cwd)
	require.NoError(t, err)
	require.NoFileExists(t, evidence)
	ref := resource.SessionRef{SessionID: saved.Status.SessionID}
	page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: 1000})
	require.NoError(t, err)
	require.Len(t, page.Events, 105)
	require.Equal(t, "row-000", importSource(t, page.Events[0])["recordId"])
	require.Equal(t, "hidden", importSource(t, page.Events[0])["parentId"])
	require.Equal(t, "row-104", importSource(t, page.Events[104])["recordId"])
	for _, e := range page.Events {
		require.NotContains(t, e.Meta, "pagination", "SDK retains the main chain in one bounded query")
	}

	// Reopen through public file-store constructors to verify durable authority.
	metadata, err := backend.Open(data, metastore.Config{Backend: "file"}, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, metadata.Close()) }()
	persistedSession, err := metadata.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, saved, persistedSession)
	records, err := eventfile.Open(data, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, records.Close()) }()
	persisted, err := records.ListHistory(ref.SessionID, store.HistoryQuery{Limit: 1000})
	require.NoError(t, err)
	require.Equal(t, page.Events, persisted.Events)
}
