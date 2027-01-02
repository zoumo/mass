package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
)

func TestCutoverOpenAPI(t *testing.T) {
	api := OpenAPI()
	schemas := api.Components.Schemas.Map()
	for _, name := range []string{"Issue", "TicketReadProjection", "TicketSummary", "TicketSyncProjection", "InternalEventReadProjection"} {
		require.Contains(t, schemas, name)
		props := schemas[name].Properties
		for _, key := range []string{"goal", "goalRevision", "description", "reports", "materials", "blockers", "dependencies", "body", "round"} {
			require.NotContains(t, props, key, name)
		}
	}
	require.Contains(t, schemas["Issue"].Properties, "summary")
	require.Contains(t, schemas["TicketReadProjection"].Properties, "statusContent")
	require.Contains(t, schemas["InternalEventReadProjection"].Properties, "internal_info")
	require.Contains(t, schemas["TriggerMessage"].Properties, "routingPolicy")
	routing := schemas["TriggerMessageRecord"].Properties["routing"].Properties
	require.Contains(t, routing, "requestEventId")
	require.NotContains(t, routing, "round")
	for path := range api.Paths {
		require.NotContains(t, path, "/reports")
	}
}

func TestSessionChatOpenAPISchemas(t *testing.T) {
	api := OpenAPI()
	registry := api.Components.Schemas
	history := api.Paths[sessionBindingPath+"/chat/history"].Get.Responses["200"].Content["application/json"].Schema
	live := api.Paths[sessionBindingPath+"/chat/live"].Get.Responses["200"].Content["application/x-ndjson"].Schema.Extensions["x-frame-schema"].(*huma.Schema)
	control := api.Paths[sessionBindingPath+"/chat"].Post.Responses["503"].Content["application/json"].Schema
	const envelope = `"eventId":"1a67c676-d7c2-4589-90ef-acfd6e26d386","sessionRef":{"namespace":"demo","name":"review"},"time":"2026-12-14T08:00:00Z"`
	const message = envelope + `,"type":"agent.message","itemId":"message","payload":{"content":[{"type":"text","text":"hello"}]}`
	const replay = `,"replay":{"loadId":"load","nativeRecordId":"record","nativeParentId":"parent"}`
	const native = `,"native":{"agentType":"codex","raw":{"id":1}}`
	const nativeOnly = envelope + `,"type":"session.native_event","payload":{"reason":"consumed"}`
	const chunk = envelope + `,"type":"agent.message_chunk","itemId":"message","payload":{}`
	for _, tc := range []struct {
		name   string
		schema *huma.Schema
		body   string
		valid  bool
	}{
		{"empty history", history, `{"events":[],"syncedEventId":null}`, true},
		{"history message", history, fmt.Sprintf(`{"events":[{%s}],"syncedEventId":null}`, message), true},
		{"history rejects legacy replay", history, fmt.Sprintf(`{"events":[{%s%s}],"syncedEventId":null}`, message, replay), false},
		{"history live native field", history, fmt.Sprintf(`{"events":[{%s%s}],"syncedEventId":null}`, message, native), false},
		{"history synthetic session ID", history, fmt.Sprintf(`{"events":[{%s,"sessionId":"demo/review"}],"syncedEventId":null}`, message), false},
		{"history standalone native event", history, fmt.Sprintf(`{"events":[{%s,"itemId":"message"}],"syncedEventId":null}`, nativeOnly), false},
		{"history message chunk", history, fmt.Sprintf(`{"events":[{%s}],"syncedEventId":null}`, chunk), false},
		{"live native message", live, fmt.Sprintf(`{"kind":"event","event":{%s%s}}`, message, native), true},
		{"live rejects legacy replay", live, fmt.Sprintf(`{"kind":"event","event":{%s%s}}`, message, replay), false},
		{"live standalone native event", live, fmt.Sprintf(`{"kind":"event","event":{%s%s}}`, nativeOnly, native), true},
		{"live synthetic session ID", live, fmt.Sprintf(`{"kind":"event","event":{%s,"sessionId":"demo/review"}}`, message), false},
		{"error without receipt", control, `{"error":{"code":"outcome_unknown","message":"unknown","retryable":false}}`, true},
		{"error with answer receipt", control, `{"error":{"code":"outcome_unknown","message":"unknown","retryable":false},"receipt":{"interaction":"approval","evidence":{"sent":"yes","accepted":"unknown"}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			require.NoError(t, json.Unmarshal([]byte(tc.body), &value))
			result := &huma.ValidateResult{}
			huma.Validate(registry, tc.schema, huma.NewPathBuffer(nil, 0), huma.ModeReadFromServer, value, result)
			if tc.valid {
				require.Empty(t, result.Errors)
			} else {
				require.NotEmpty(t, result.Errors)
			}
		})
	}
}

func TestSessionChatDoesNotProjectLegacyReplay(t *testing.T) {
	const fact = `"eventId":"1a67c676-d7c2-4589-90ef-acfd6e26d386","time":"2026-12-14T08:00:00Z","itemId":"message","type":"agent.message","payload":{"messageId":"message","content":[{"type":"text","text":"hello"}]},"agent":{"runtimeName":"legacy-agent","sessionId":"native-id"}`
	const oldRecord = `{` + fact + `,"namespace":"demo","sessionName":"review","sessionId":"wal-id","replay":{"loadId":"load","nativeRecordId":"record","nativeParentId":"parent"}}`
	const publicRecord = `{` + fact + `,"sessionRef":{"namespace":"demo","name":"review"}}`
	var event events.SessionEvent
	require.NoError(t, events.DecodeSessionEvent([]byte(oldRecord), &event))
	require.Equal(t, &events.ReplaySource{LoadID: "load", NativeRecordID: "record", NativeParentID: "parent"}, event.Replay)
	for _, tc := range []struct {
		name       string
		projection any
	}{
		{"history", projectHistoryEvent(event)},
		{"live", projectChatEvent(event)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.projection)
			require.NoError(t, err)
			require.JSONEq(t, publicRecord, string(data))
		})
	}
}

func TestMCPHTTPRouteContract(t *testing.T) {
	api := new(Server).newHTTPAPI()
	operation := api.huma.OpenAPI().Paths["/apis/mcp/router"].Post
	require.NotNil(t, operation)
	require.Equal(t, bearerSecurity(roleBearer), operation.Security)
	require.NotContains(t, operation.Responses, "202")
	require.Contains(t, operation.Responses, "404")
	require.Contains(t, operation.Responses, "405")
	var requiredHeaders []string
	for _, parameter := range operation.Parameters {
		if parameter.In == "header" && parameter.Required {
			requiredHeaders = append(requiredHeaders, parameter.Name)
		}
	}
	require.ElementsMatch(t, []string{mcppkg.ProtocolVersionHeader, mcppkg.MethodHeader}, requiredHeaders)
	require.True(t, api.router.Match(chi.NewRouteContext(), http.MethodPost, "/apis/mcp/router"))

	response := httptest.NewRecorder()
	api.router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/apis/mcp/router", http.NoBody))
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
	require.Equal(t, http.MethodPost, response.Header().Get("Allow"))

	cua := api.huma.OpenAPI().Paths[mcppkg.CUAPath]
	require.NotNil(t, cua.Post)
	require.Nil(t, cua.Get)
	require.Nil(t, cua.Delete)
	require.Equal(t, operation.Parameters, cua.Post.Parameters)
	require.True(t, api.router.Match(chi.NewRouteContext(), http.MethodPost, mcppkg.CUAPath))
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		response := httptest.NewRecorder()
		api.router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), method, mcppkg.CUAPath, http.NoBody))
		require.Equal(t, http.StatusMethodNotAllowed, response.Code)
		require.Equal(t, http.MethodPost, response.Header().Get("Allow"))
	}
}

func TestMCPHTTPDiscoverClosesConnection(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var token string
	require.NoError(t, store.database().QueryRowContext(t.Context(),
		"SELECT token FROM session_bindings WHERE role='router'").Scan(&token))

	_, err = store.database().ExecContext(t.Context(), `UPDATE session_bindings SET state='ready',body=json_set(body,'$.state','ready','$.sessionId','router','$.sessionUid','router') WHERE role='router'`)
	require.NoError(t, err)
	api := (&Server{store: store}).newHTTPAPI()
	server := httptest.NewServer(api.router)
	t.Cleanup(server.Close)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	const payload = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + mcpTestMeta + `}}`
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/apis/mcp/router", strings.NewReader(payload))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
	request.Header.Set(mcppkg.MethodHeader, "server/discover")
	require.NoError(t, request.Write(conn))

	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, "HTTP/1.1", response.Proto)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.True(t, response.Close, "expected Connection: close on the HTTP/1.1 response")

	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	var reply struct {
		JSONRPC string
		ID      int
		Result  struct {
			ResultType        string                     `json:"resultType"`
			SupportedVersions []string                   `json:"supportedVersions"`
			Capabilities      map[string]json.RawMessage `json:"capabilities"`
			TTLMs             int                        `json:"ttlMs"`
			CacheScope        string                     `json:"cacheScope"`
			Meta              map[string]json.RawMessage `json:"_meta"`
		}
		Error json.RawMessage
	}
	require.NoError(t, json.Unmarshal(body, &reply))
	require.Equal(t, "2.0", reply.JSONRPC)
	require.Equal(t, 1, reply.ID)
	require.Empty(t, reply.Error)
	require.Equal(t, "complete", reply.Result.ResultType)
	require.Equal(t, []string{mcppkg.ModernProtocolVersion}, reply.Result.SupportedVersions)
	require.Contains(t, reply.Result.Capabilities, "tools")
	require.Zero(t, reply.Result.TTLMs)
	require.Equal(t, "private", reply.Result.CacheScope)
	require.JSONEq(t, `{"name":"superagent-router","version":"v1"}`, string(reply.Result.Meta[mcp.MetaKeyServerInfo]))
	require.Contains(t, reply.Result.Meta, mcppkg.BindingMeta)
	require.NotContains(t, string(body), token)

	_, err = reader.ReadByte()
	require.ErrorIs(t, err, io.EOF, "expected the server to close the TCP connection after the response")
}
