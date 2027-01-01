package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type redactionQueryCounter struct {
	dialect.Driver
	queries             atomic.Uint64
	fail                atomic.Bool
	afterFirstRowsClose func()
}

func (counter *redactionQueryCounter) Query(ctx context.Context, query string, args, result any) error {
	number := counter.queries.Add(1)
	if counter.fail.Load() {
		return errors.New("synthetic binding query failure")
	}
	err := counter.Driver.Query(ctx, query, args, result)
	if err == nil && number == 1 && counter.afterFirstRowsClose != nil {
		rows := result.(*entsql.Rows)
		rows.ColumnScanner = redactionRows{rows.ColumnScanner, counter.afterFirstRowsClose}
	}
	return err
}

type redactionRows struct {
	entsql.ColumnScanner
	afterClose func()
}

func (rows redactionRows) Close() error {
	err := rows.ColumnScanner.Close()
	rows.afterClose()
	return err
}

type redactionFrameRecorder struct{ *httptest.ResponseRecorder }

func (redactionFrameRecorder) SetWriteDeadline(time.Time) error { return nil }

func openRedactionStore(tb testing.TB) *Store {
	tb.Helper()
	config, err := loadCoreYAMLForTest(filepath.Join(tb.TempDir(), "core.yaml"), strings.NewReader("{}"))
	require.NoError(tb, err)
	store, err := OpenStore(tb.Context(), config, TelemetryOptions{})
	require.NoError(tb, err)
	return store
}

func countRedactionQueries(store *Store) *redactionQueryCounter {
	counter := &redactionQueryCounter{Driver: entsql.OpenDB(dialect.SQLite, store.database())}
	store.persistence.SetEntitiesForTesting(coreent.NewClient(coreent.Driver(counter)))
	return counter
}

func insertRedactionBinding(t *testing.T, store *Store, tx *sql.Tx, ownerKey string) string {
	t.Helper()
	ctx := t.Context()
	ownerID := addBindingOwner(ctx, t, tx, "", ownerKey)
	binding, err := store.createBinding(ctx, tx, "issue", ownerID, store.config.Sessions.Router.Workspace, model.Now(), 1)
	require.NoError(t, err)
	var token string
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT token FROM session_bindings WHERE id=?", binding.ID).Scan(&token))
	return token
}

func TestBindingRedactionOutputsAfterReopen(t *testing.T) {
	ctx := t.Context()
	store := openRedactionStore(t)
	t.Cleanup(func() {
		if store != nil {
			require.NoError(t, store.Close())
		}
	})
	config := store.config
	const historicalToken = "historical:binding-fixture"
	issueID := addBindingOwner(ctx, t, store.database(), "", "historical-issue")
	ticketID := addBindingOwner(ctx, t, store.database(), issueID, "historical-ticket")
	_, err := store.database().ExecContext(ctx, `
INSERT INTO session_bindings(id,role,owner_id,state,body,generation,created_at,token)
VALUES('fixture-old','ticket',?,'revoked','{"retiredAt":"then","retiredReason":"replaced"}',1,'2026-01-01',?)`, ticketID, historicalToken)
	require.NoError(t, err)
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	currentToken := insertRedactionBinding(t, store, tx, "fixture-current")
	require.NoError(t, tx.Commit())
	err = store.Close()
	store = nil
	require.NoError(t, err)
	store, err = OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)

	const configuredToken = `configured\n"fixture"<`
	server := &Server{store: store}
	server.credentials.triggerToken = configuredToken
	counter := countRedactionQueries(store)
	text := strings.Join([]string{"kept", historicalToken, currentToken, configuredToken}, " ")
	value := map[string]string{"text": text}
	const expected = "kept [redacted] [redacted] [redacted]"

	t.Run("ordinary JSON", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.write(recorder, http.StatusOK, value)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.JSONEq(t, `{"text":"`+expected+`"}`, recorder.Body.String())
	})
	t.Run("MCP text and structured content", func(t *testing.T) {
		endpoint, ok := roleMCPFor("issue")
		require.True(t, ok)
		result, err := endpoint.makeMCPToolResult(value, nil)
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		server.write(recorder, http.StatusOK, mcpHTTPResponse{Result: result})
		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Result struct {
				Content           []struct{ Text string }
				StructuredContent map[string]string
			}
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		require.Equal(t, expected, response.Result.StructuredContent["text"])
		require.Len(t, response.Result.Content, 1)
		require.JSONEq(t, `{"text":"`+expected+`"}`, response.Result.Content[0].Text)
	})
	t.Run("session frame", func(t *testing.T) {
		recorder := redactionFrameRecorder{httptest.NewRecorder()}
		frame := sessionPreviewFrame{Kind: "preview", Event: &sessionPreviewEvent{Text: text}}
		require.True(t, server.writeSessionFrame(t.Context(), recorder, http.NewResponseController(recorder), frame))
		require.True(t, recorder.Flushed)
		var got sessionPreviewFrame
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &got))
		require.NotNil(t, got.Event)
		require.Equal(t, expected, got.Event.Text)
	})
	require.EqualValues(t, 1, counter.queries.Load())
}

func TestSessionChatNativeRedactionPreservesJSONValues(t *testing.T) {
	store := openRedactionStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.database().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	role := insertRedactionBinding(t, store, tx, "native-frame")
	require.NoError(t, tx.Commit())

	const numericCredential = "12345678901234567890123456789012"
	server := &Server{store: store, credentials: instanceCredentials{
		triggerToken: "native-trigger\U0001f600\ufffd", adminToken: `native-"admin"<`,
	}, config: Config{Massd: &MassdConfig{token: numericCredential}}}
	escapedRole := fmt.Sprintf(`\u%04x%s`, role[0], role[1:])
	const escapedTrigger = `native-\u0074rigger\uD83D\uDE00\ufffd`
	raw := `{"method":"extension/update","number":900719925474099312345,"unknown":[null,{"trigger":"` + escapedTrigger + `","role":"` + escapedRole + `",` +
		`"id":` + numericCredential + `,"amount":-` + numericCredential + `.5e+2,"` + numericCredential + `":"native-\"admin\"<",` +
		`"前` + escapedTrigger + `后":"leftnative-\"admin\"<\/\uD83D\uDE00right"}]}`
	const expected = `{"method":"extension/update","number":900719925474099312345,"unknown":[null,{"trigger":"[redacted]","role":"[redacted]",` +
		`"id":"[redacted]","amount":"[redacted]","[redacted]":"[redacted]","前[redacted]后":"left[redacted]/😀right"}]}`
	for _, tc := range []struct {
		name    string
		itemID  string
		payload events.Payload
	}{
		{name: "standalone", payload: events.NativeEventPayload{Reason: agent.NativeEventUnsupported}},
		{name: "attached", itemID: "msg", payload: events.AgentMessage{MessageID: "msg", Content: []events.ContentBlock{events.Text("business text")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := events.EventBase{
				EventID: uuid.NewString(), Time: time.Now().UTC(),
				SessionID: "session", Namespace: "default", SessionName: "chat", ItemID: tc.itemID,
				Native: &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(raw)},
			}
			event, err := events.NewEvent(base, tc.payload, events.Source{})
			require.NoError(t, err)
			recorder := redactionFrameRecorder{httptest.NewRecorder()}
			require.True(t, server.writeSessionFrame(t.Context(), recorder, http.NewResponseController(recorder), sessionChatFrame{Kind: "event", Event: projectChatEvent(event)}))
			require.NotContains(t, recorder.Body.String(), numericCredential)
			var decoded sessionChatFrame
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &decoded))
			require.JSONEq(t, expected, string(decoded.Event.Native.Raw))
			require.Contains(t, string(decoded.Event.Native.Raw), "900719925474099312345")
			require.Equal(t, event.Type(), decoded.Event.Type)
			require.JSONEq(t, string(marshalChatValue(t, event.Payload())), string(marshalChatValue(t, decoded.Event.Payload)))
			require.Equal(t, raw, string(event.Native.Raw))
		})
	}
}

func TestSessionChatNativeRedactionLiteralsStayWithinRaw(t *testing.T) {
	store := openRedactionStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	const raw = `{"enabled":true,"available":false,"detail":null,"nested":{"literal":[true,false,null]},"number":900719925474099312345}`
	for _, tc := range []struct {
		name     string
		itemID   string
		payload  events.Payload
		metadata map[string]any
	}{
		{name: "standalone", payload: events.NativeEventPayload{Reason: agent.NativeEventUnsupported}},
		{
			name: "attached", itemID: "msg",
			payload: events.AgentMessage{MessageID: "msg", Content: []events.ContentBlock{events.Text("business text")}},
			metadata: map[string]any{
				"enabled": true, "available": false, "detail": nil,
				"native": map[string]any{"raw": []any{true, false, nil}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, literal := range []string{"true", "false", "null"} {
				t.Run(literal, func(t *testing.T) {
					server := &Server{store: store, credentials: instanceCredentials{triggerToken: literal}}
					event, err := events.NewEvent(events.EventBase{
						EventID: uuid.NewString(), Time: time.Now().UTC(),
						SessionID: "session", Namespace: "default", SessionName: "chat", ItemID: tc.itemID, Meta: tc.metadata,
						Native: &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(raw)},
					}, tc.payload, events.Source{})
					require.NoError(t, err)

					recorder := redactionFrameRecorder{httptest.NewRecorder()}
					require.True(t, server.writeSessionFrame(t.Context(), recorder, http.NewResponseController(recorder), sessionChatFrame{Kind: "event", Event: projectChatEvent(event)}))
					var got sessionChatFrame
					require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &got))
					require.JSONEq(t, strings.ReplaceAll(raw, literal, `"[redacted]"`), string(got.Event.Native.Raw))
					require.Equal(t, event.Type(), got.Event.Type)
					require.JSONEq(t, string(marshalChatValue(t, event.Payload())), string(marshalChatValue(t, got.Event.Payload)))
					require.Equal(t, tc.metadata, got.Event.Meta)
					//nolint:testifylint // The input bytes must be preserved.
					require.Equal(t, raw, string(event.Native.Raw))
				})
			}
		})
	}
}

func marshalChatValue(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return encoded
}

func TestBindingRedactionRefreshWaitsForBindingTransaction(t *testing.T) {
	for _, commit := range []bool{true, false} {
		t.Run(fmt.Sprintf("commit=%t", commit), func(t *testing.T) {
			ctx := t.Context()
			store := openRedactionStore(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			counter := countRedactionQueries(store)
			server := &Server{store: store}
			_, err := server.responseJSON(ctx, "warm")
			require.NoError(t, err)

			tx, err := store.database().BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			token := insertRedactionBinding(t, store, tx, "fixture-concurrent")
			waitCount := store.database().Stats().WaitCount
			const renderers = 16
			type result struct {
				body string
				err  error
			}
			results := make(chan result, renderers)
			for range renderers {
				go func() {
					body, err := server.responseJSON(ctx, token)
					results <- result{body, err}
				}()
			}
			require.Eventually(t, func() bool { return store.database().Stats().WaitCount > waitCount }, 3*time.Second, time.Millisecond)
			select {
			case <-results:
				t.Fatal("a renderer returned before the binding transaction resolved")
			default:
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			body, err := server.responseJSON(canceled, token)
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, body)
			expected := token
			if commit {
				require.NoError(t, tx.Commit())
				expected = "[redacted]"
			} else {
				require.NoError(t, tx.Rollback())
			}
			for range renderers {
				select {
				case got := <-results:
					require.NoError(t, got.err)
					require.Equal(t, `"`+expected+`"`, got.body)
				case <-time.After(3 * time.Second):
					t.Fatal("renderer did not finish after the transaction")
				}
			}
			require.EqualValues(t, 2, counter.queries.Load())
		})
	}
}

func TestBindingRedactionRefreshCannotPublishOldRowsAsCurrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := openRedactionStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	counter := countRedactionQueries(store)
	server := &Server{store: store}
	readFinished, publish := make(chan struct{}), make(chan struct{})
	allowPublish := sync.OnceFunc(func() { close(publish) })
	defer allowPublish()
	counter.afterFirstRowsClose = func() {
		close(readFinished)
		<-publish
	}
	firstRender := make(chan error, 1)
	go func() {
		_, err := server.responseJSON(ctx, "old snapshot")
		firstRender <- err
	}()
	select {
	case <-readFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("the first render did not read the old snapshot")
	}
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	token := insertRedactionBinding(t, store, tx, "fixture-after-read")
	require.NoError(t, tx.Commit())
	allowPublish()
	select {
	case err := <-firstRender:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("the first render did not publish")
	}
	body, err := server.responseJSON(ctx, token)
	require.NoError(t, err)
	require.Equal(t, `"[redacted]"`, body)
	require.EqualValues(t, 2, counter.queries.Load())
}

func TestBindingRedactionRefreshFailureDoesNotUseStaleSnapshot(t *testing.T) {
	ctx := t.Context()
	store := openRedactionStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	counter := countRedactionQueries(store)
	server := &Server{store: store}
	_, err := server.responseJSON(ctx, "warm")
	require.NoError(t, err)
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	token := insertRedactionBinding(t, store, tx, "fixture-failed-refresh")
	require.NoError(t, tx.Commit())

	counter.fail.Store(true)
	jsonResponse := httptest.NewRecorder()
	server.write(jsonResponse, http.StatusOK, token)
	require.Equal(t, http.StatusServiceUnavailable, jsonResponse.Code)
	require.Equal(t, "response encoding failed\n", jsonResponse.Body.String())
	frame := redactionFrameRecorder{httptest.NewRecorder()}
	require.False(t, server.writeSessionFrame(ctx, frame, http.NewResponseController(frame), token))
	require.Empty(t, frame.Body.String())
	require.False(t, frame.Flushed)

	counter.fail.Store(false)
	body, err := server.responseJSON(ctx, token)
	require.NoError(t, err)
	require.Equal(t, `"[redacted]"`, body)
	require.EqualValues(t, 4, counter.queries.Load())
}

func BenchmarkBindingRedaction(b *testing.B) {
	for _, history := range []int{0, 10000} {
		for _, parallel := range []bool{false, true} {
			name := fmt.Sprintf("history-%d/json", history)
			if parallel {
				name = fmt.Sprintf("history-%d/parallel-session-frame", history)
			}
			b.Run(name, func(b *testing.B) {
				store := openRedactionStore(b)
				b.Cleanup(func() { require.NoError(b, store.Close()) })
				ctx := b.Context()
				issueID := addBindingOwner(ctx, b, store.database(), "", "historical-issue")
				_, err := store.database().ExecContext(ctx, `
WITH RECURSIVE seed(value) AS (SELECT 0 UNION ALL SELECT value+1 FROM seed WHERE value<?1)
INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at)
SELECT 'ticket',?2,'','','completed',1,'historical-ticket-'||value,'2026-01-01','2026-01-01' FROM seed WHERE value>0`, history, issueID)
				require.NoError(b, err)
				_, err = store.database().ExecContext(ctx, `
INSERT INTO session_bindings(id,role,owner_id,state,body,generation,created_at,token)
SELECT 'fixture-'||seq,'ticket',id,'revoked','{"retiredAt":"then","retiredReason":"replaced"}',1,
       '2026-01-01',printf('cap_%032xkey_%032x',seq,seq)
FROM work_items WHERE type='ticket'`)
				require.NoError(b, err)
				var bindings int
				require.NoError(b, store.database().QueryRowContext(ctx, "SELECT count(*) FROM session_bindings").Scan(&bindings))
				counter := countRedactionQueries(store)
				server := &Server{store: store}
				frame := sessionPreviewFrame{Kind: "preview", Event: &sessionPreviewEvent{
					ID: "fixture-event", Text: strings.Repeat("ordinary content without credentials ", 16),
				}}
				b.ReportAllocs()
				b.ResetTimer()
				if parallel {
					b.RunParallel(func(worker *testing.PB) {
						for worker.Next() {
							recorder := redactionFrameRecorder{httptest.NewRecorder()}
							if !server.writeSessionFrame(ctx, recorder, http.NewResponseController(recorder), frame) {
								b.Error("could not write session frame")
								return
							}
						}
					})
				} else {
					for range b.N {
						_, err := server.responseJSON(ctx, frame)
						if err != nil {
							b.Fatal(err)
						}
					}
				}
				b.StopTimer()
				queries := float64(counter.queries.Load()) / float64(b.N)
				b.ReportMetric(queries, "queries/op")
				b.ReportMetric(queries*float64(bindings), "rows/op")
			})
		}
	}
}
