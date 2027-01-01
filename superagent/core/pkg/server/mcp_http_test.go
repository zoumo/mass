package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const mcpTestMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`

type roleSessionAPI struct {
	transport.API
	sessions map[string]resource.Session
}

func (api roleSessionAPI) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.Namespace == "" || ref.Name == "" {
		return resource.Session{}, transport.Invalid()
	}
	if session, ok := api.sessions[ref.Namespace+"/"+ref.Name]; ok {
		return session, nil
	}
	return resource.Session{
		Metadata: resource.Metadata{Namespace: ref.Namespace, Name: ref.Name},
		Status:   resource.SessionStatus{NativeID: ref.Name},
		Spec:     resource.SessionSpec{RuntimeRef: "fixture"},
	}, nil
}

func (api roleSessionAPI) register(b sessionpkg.SessionBinding) {
	api.sessions[b.Namespace+"/"+b.Name] = resource.Session{
		Metadata: resource.Metadata{Namespace: b.Namespace, Name: b.Name},
		Status:   resource.SessionStatus{NativeID: b.SessionID},
		Spec:     resource.SessionSpec{RuntimeRef: b.RuntimeRef},
	}
}

func roleSessionEndpoint(t *testing.T, api roleSessionAPI) string {
	t.Helper()
	rpc, err := transport.New(api, transport.Options{FixtureV7Methods: true, WriteTimeout: time.Second, ServerVersion: "role-session"})
	require.NoError(t, err)
	server := httptest.NewServer(rpc)
	t.Cleanup(func() {
		rpc.Shutdown()
		server.Close()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
}

func TestMCPModernAdmission(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var token string
	require.NoError(t, store.database().QueryRowContext(t.Context(),
		"SELECT token FROM session_bindings WHERE role='router'").Scan(&token))
	_, err = store.database().ExecContext(t.Context(), `UPDATE session_bindings SET state='ready',body=json_set(body,'$.state','ready','$.sessionId','router','$.sessionUid',(body->>'$.namespace')||'/'||(body->>'$.name')) WHERE role='router'`)
	require.NoError(t, err)
	var routerID string
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT id FROM session_bindings WHERE role='router'").Scan(&routerID))
	router, _, err := store.bindingCredentials(t.Context(), routerID)
	require.NoError(t, err)
	sessions := roleSessionAPI{sessions: make(map[string]resource.Session)}
	sessions.register(router)
	issueID := addBindingOwner(t.Context(), t, store.database(), "", "issue")
	ticketID := addBindingOwner(t.Context(), t, store.database(), issueID, "ticket")
	revoked := sessionpkg.SessionBinding{
		RetiredAt: model.Now(), RetiredReason: "replaced",
		ID: "revoked-ticket", Role: "ticket", OwnerID: ticketID, Generation: 1,
		IssueID: issueID, TicketID: ticketID, State: "revoked", CreatedAt: model.Now(),
	}
	body, err := json.Marshal(revoked)
	require.NoError(t, err)
	require.NoError(t, store.entClient().SessionBinding.Create().
		SetBusinessID(revoked.ID).SetRole(revoked.Role).SetOwnerID(revoked.OwnerID).
		SetGeneration(revoked.Generation).SetCreatedAt(revoked.CreatedAt).
		SetToken("revoked-ticket-token").SetBody(body).
		SetState(revoked.State).Exec(t.Context()))

	api := (&Server{store: store, config: Config{Massd: &MassdConfig{Endpoint: roleSessionEndpoint(t, sessions)}}}).newHTTPAPI()
	server := httptest.NewServer(api.router)
	t.Cleanup(server.Close)

	type responseMeta struct {
		StatusCode int
		Header     http.Header
	}
	callToken := func(role, token, method, body string, headers map[string]string) (responseMeta, []byte) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, server.URL+"/apis/mcp/"+role, bytes.NewBufferString(body))
		require.NoError(t, err)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
		request.Header.Set(mcppkg.MethodHeader, "server/discover")
		for name, value := range headers {
			if value == "" {
				request.Header.Del(name)
			} else {
				request.Header.Set(name, value)
			}
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return responseMeta{StatusCode: response.StatusCode, Header: response.Header}, raw
	}
	call := func(method, body string, headers map[string]string) (responseMeta, []byte) {
		t.Helper()
		return callToken("router", token, method, body, headers)
	}
	discover := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + mcpTestMeta + `}}`
	toolsList := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{` + mcpTestMeta + `}}`
	toolsCall := func(name string) string {
		return `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{` + mcpTestMeta + `,"name":"` + name + `","arguments":{}}}`
	}

	t.Run("valid discovery and tool call", func(t *testing.T) {
		response, body := call(http.MethodPost, discover, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		require.Empty(t, response.Header.Get("Mcp-Session-Id"))
		require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
		var reply struct {
			Result struct {
				ResultType        string   `json:"resultType"`
				SupportedVersions []string `json:"supportedVersions"`
				Meta              struct {
					Binding sessionpkg.SessionBinding `json:"mass.dev/session-binding"`
				} `json:"_meta"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(body, &reply))
		require.Equal(t, "complete", reply.Result.ResultType)
		require.Equal(t, []string{mcppkg.ModernProtocolVersion}, reply.Result.SupportedVersions)
		require.Equal(t, "router", reply.Result.Meta.Binding.Role)

		response, body = call(http.MethodPost, toolsList, map[string]string{
			mcppkg.MethodHeader: "tools/list",
		})
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		response, body = call(http.MethodPost, toolsCall("list_issues"), map[string]string{
			mcppkg.MethodHeader: "tools/call", mcppkg.NameHeader: "list_issues",
		})
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		require.Contains(t, string(body), `"resultType":"complete"`)
		require.Contains(t, string(body), `"isError":false`)
		require.Contains(t, string(body), `"structuredContent"`)
		response, withLegacy := call(http.MethodPost, toolsCall("list_issues"), map[string]string{
			mcppkg.MethodHeader: "tools/call", mcppkg.NameHeader: "list_issues",
			"Mcp-Session-Id": "ignored-old-session", "Last-Event-ID": "ignored-old-event",
		})
		require.Equal(t, http.StatusOK, response.StatusCode, string(withLegacy))
		require.Empty(t, response.Header.Get("Mcp-Session-Id"))
		require.JSONEq(t, string(body), string(withLegacy))
	})

	t.Run("encoded tool names", func(t *testing.T) {
		const encoded = "=?base64?bGlzdF9pc3N1ZXM=?="
		response, body := call(http.MethodPost, toolsCall("list_issues"), map[string]string{
			mcppkg.MethodHeader: "tools/call", mcppkg.NameHeader: encoded,
		})
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		require.Contains(t, string(body), `"isError":false`)
		for _, header := range []string{
			"=?base64?%%%?=", "=?base64?bGlzdF9pc3N1ZXM=", "=?base64?RGlmZmVyZW50?=", "=?base64?/w==?=",
		} {
			response, body = call(http.MethodPost, toolsCall("list_issues"), map[string]string{
				mcppkg.MethodHeader: "tools/call", mcppkg.NameHeader: header,
			})
			require.Equal(t, http.StatusBadRequest, response.StatusCode, string(body))
			require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, body).Code, header)
		}
	})

	t.Run("missing protocol header", func(t *testing.T) {
		response, body := call(http.MethodPost, discover, map[string]string{mcppkg.ProtocolVersionHeader: ""})
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(body))
		require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, body).Code)
	})

	t.Run("old and unknown protocol versions", func(t *testing.T) {
		for _, version := range []string{"2025-11-25", "2099-01-01"} {
			response, body := call(http.MethodPost, discover, map[string]string{mcppkg.ProtocolVersionHeader: version})
			require.Equal(t, http.StatusBadRequest, response.StatusCode, string(body))
			var reply struct {
				Error struct {
					Code int                                `json:"code"`
					Data mcp.UnsupportedProtocolVersionData `json:"data"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &reply))
			require.Equal(t, mcp.CodeUnsupportedProtocolVersion, reply.Error.Code, version)
			require.Equal(t, []string{mcppkg.ModernProtocolVersion}, reply.Error.Data.Supported)
			require.Equal(t, version, reply.Error.Data.Requested)
		}
	})

	t.Run("header and metadata version mismatch", func(t *testing.T) {
		body := strings.Replace(discover,
			`"io.modelcontextprotocol/protocolVersion":"2026-07-28"`,
			`"io.modelcontextprotocol/protocolVersion":"2025-11-25"`, 1)
		response, raw := call(http.MethodPost, body, nil)
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
		require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, raw).Code)
	})

	t.Run("missing required metadata", func(t *testing.T) {
		body := strings.Replace(discover,
			`,"io.modelcontextprotocol/clientCapabilities":{}`, "", 1)
		response, raw := call(http.MethodPost, body, nil)
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
		require.Equal(t, -32602, decodeMCPError(t, raw).Code)
	})

	t.Run("old initialize", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":4,"method":"initialize","params":{` + mcpTestMeta + `,"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"old","version":"1"}}}`
		response, raw := call(http.MethodPost, body, map[string]string{mcppkg.MethodHeader: "initialize"})
		require.Equal(t, http.StatusNotFound, response.StatusCode, string(raw))
		require.Equal(t, -32601, decodeMCPError(t, raw).Code)
		require.Contains(t, string(raw), mcppkg.ModernProtocolVersion)
		require.Empty(t, response.Header.Get("Mcp-Session-Id"))
	})

	t.Run("missing and mismatched method header", func(t *testing.T) {
		response, raw := call(http.MethodPost, discover, map[string]string{mcppkg.MethodHeader: ""})
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
		require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, raw).Code)
		response, raw = call(http.MethodPost, discover, map[string]string{mcppkg.MethodHeader: "tools/list"})
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
		require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, raw).Code)
	})

	t.Run("missing and mismatched tool name", func(t *testing.T) {
		response, raw := call(http.MethodPost, toolsCall("list_issues"), map[string]string{
			mcppkg.MethodHeader: "tools/call",
		})
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
		require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, raw).Code)
		response, raw = call(http.MethodPost, toolsCall("list_issues"), map[string]string{
			mcppkg.MethodHeader: "tools/call", mcppkg.NameHeader: "route_trigger_messages",
		})
		require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
		require.Equal(t, mcp.CodeHeaderMismatch, decodeMCPError(t, raw).Code)
	})

	t.Run("non-post", func(t *testing.T) {
		response, _ := call(http.MethodGet, "", nil)
		require.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
		require.Equal(t, http.MethodPost, response.Header.Get("Allow"))
		response, _ = call(http.MethodDelete, "", nil)
		require.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
	})

	t.Run("revoked Ticket cannot discover or call tools", func(t *testing.T) {
		response, body := callToken("ticket", "revoked-ticket-token", http.MethodPost, discover, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		require.Contains(t, string(body), `"code":"stale_binding"`)
		response, body = callToken("ticket", "revoked-ticket-token", http.MethodPost, toolsCall("get_ticket"), map[string]string{
			mcppkg.MethodHeader: "tools/call", mcppkg.NameHeader: "get_ticket",
		})
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		require.Contains(t, string(body), `"code":"stale_binding"`)
	})

	t.Run("missing or invalid bearer cannot discover or list", func(t *testing.T) {
		for _, token := range []string{"", "invalid-role-token"} {
			response, body := callToken("router", token, http.MethodPost, discover, nil)
			require.Equal(t, http.StatusUnauthorized, response.StatusCode, string(body))
			require.NotContains(t, string(body), mcppkg.BindingMeta)
			response, body = callToken("router", token, http.MethodPost, toolsList, map[string]string{mcppkg.MethodHeader: "tools/list"})
			require.Equal(t, http.StatusUnauthorized, response.StatusCode, string(body))
			require.NotContains(t, string(body), `"tools"`)
		}
	})
}

func decodeMCPError(t *testing.T, body []byte) struct{ Code int } {
	t.Helper()
	var reply struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &reply), string(body))
	require.NotNil(t, reply.Error, string(body))
	return struct{ Code int }{Code: reply.Error.Code}
}
