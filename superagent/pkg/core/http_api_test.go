package core

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestMCPHTTPRouteContract(t *testing.T) {
	api := new(Server).newHTTPAPI()
	operation := api.huma.OpenAPI().Paths[mcpPath].Post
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
	require.ElementsMatch(t, []string{mcpProtocolVersionHeader, mcpMethodHeader}, requiredHeaders)
	require.True(t, api.router.Match(chi.NewRouteContext(), http.MethodPost, mcpPath))

	response := httptest.NewRecorder()
	api.router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, mcpPath, http.NoBody))
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
	require.Equal(t, http.MethodPost, response.Header().Get("Allow"))

	cua := api.huma.OpenAPI().Paths[cuaMCPPath]
	require.NotNil(t, cua.Post)
	require.Nil(t, cua.Get)
	require.Nil(t, cua.Delete)
	require.Equal(t, operation.Parameters, cua.Post.Parameters)
	require.True(t, api.router.Match(chi.NewRouteContext(), http.MethodPost, cuaMCPPath))
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		response := httptest.NewRecorder()
		api.router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), method, cuaMCPPath, http.NoBody))
		require.Equal(t, http.StatusMethodNotAllowed, response.Code)
		require.Equal(t, http.MethodPost, response.Header().Get("Allow"))
	}
}

func TestMCPHTTPDiscoverClosesConnection(t *testing.T) {
	store, err := OpenStore(t.Context(), testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var token string
	require.NoError(t, store.db.QueryRowContext(t.Context(),
		"SELECT token FROM session_bindings WHERE role='router'").Scan(&token))

	api := (&Server{store: store}).newHTTPAPI()
	server := httptest.NewServer(api.router)
	t.Cleanup(server.Close)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	const payload = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + mcpTestMeta + `}}`
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+mcpPath, strings.NewReader(payload))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set(mcpProtocolVersionHeader, mcpModernProtocolVersion)
	request.Header.Set(mcpMethodHeader, "server/discover")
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
	require.Equal(t, []string{mcpModernProtocolVersion}, reply.Result.SupportedVersions)
	require.Contains(t, reply.Result.Capabilities, "tools")
	require.Zero(t, reply.Result.TTLMs)
	require.Equal(t, "private", reply.Result.CacheScope)
	require.JSONEq(t, `{"name":"superagent","version":"v1"}`, string(reply.Result.Meta[mcp.MetaKeyServerInfo]))
	require.Contains(t, reply.Result.Meta, mcpBindingMeta)
	require.NotContains(t, string(body), token)

	_, err = reader.ReadByte()
	require.ErrorIs(t, err, io.EOF, "expected the server to close the TCP connection after the response")
}
