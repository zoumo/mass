package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"

	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func seedCUABindings(t *testing.T, store *Store) {
	t.Helper()
	issueID := addBindingOwner(t.Context(), t, store.database(), "", "cua-issue")
	ticketID := addBindingOwner(t.Context(), t, store.database(), issueID, "cua-ticket")
	for _, owner := range []struct{ role, id string }{{"issue", issueID}, {"ticket", ticketID}} {
		role := owner.role
		binding := sessionpkg.SessionBinding{
			ID: role, Role: role, State: "ready", OwnerID: owner.id, SessionID: role,
			Namespace: "fixture", Name: role, RuntimeRef: "fixture", SessionUID: "fixture/" + role, Generation: 1,
		}
		body, err := json.Marshal(binding)
		require.NoError(t, err)
		require.NoError(t, store.entClient().SessionBinding.Create().SetBusinessID(role).
			SetRole(role).SetOwnerID(owner.id).SetState(binding.State).SetGeneration(1).SetCreatedAt(model.Now()).
			SetToken(role+"-fixture-token").SetBody(body).Exec(t.Context()))
	}
}

func newCUARequest(t *testing.T, ctx context.Context, endpoint, httpMethod, role, mcpMethod, tool string, payload io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, httpMethod, endpoint+mcppkg.CUAPath, payload)
	require.NoError(t, err)
	if role != "" {
		req.Header.Set("Authorization", "Bearer "+role+"-fixture-token")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
	req.Header.Set(mcppkg.MethodHeader, mcpMethod)
	if tool != "" {
		req.Header.Set(mcppkg.NameHeader, tool)
	}
	return req
}

func cuaRequestBody(method, fields string) string {
	if fields != "" {
		fields = "," + fields
	}
	return `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + mcpTestMeta + fields + `}}`
}

func sendCUA(t *testing.T, req *http.Request) (int, http.Header, []byte) {
	t.Helper()
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Empty(t, response.Header.Get("Mcp-Session-Id"))
	require.Empty(t, response.Header.Get("Last-Event-ID"))
	return response.StatusCode, response.Header, body
}

func TestCUAHTTPModernAdmission(t *testing.T) {
	fixture := startCUAProcessRelay(t)
	server, _ := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
	endpoint := server.Endpoint()
	request := func(role, method, tool, body string) *http.Request {
		return newCUARequest(t, t.Context(), endpoint, http.MethodPost, role, method, tool, strings.NewReader(body))
	}
	discover := cuaRequestBody("server/discover", "")
	for _, tc := range []struct {
		role string
		code int
	}{{"", http.StatusUnauthorized}, {"absent", http.StatusUnauthorized}, {"router", http.StatusForbidden}} {
		req := request(tc.role, "server/discover", "", discover)
		if tc.role == "router" {
			var token string
			require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT token FROM session_bindings WHERE role='router'").Scan(&token))
			req.Header.Set("Authorization", "Bearer "+token)
		}
		status, _, _ := sendCUA(t, req)
		require.Equal(t, tc.code, status)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req := newCUARequest(t, t.Context(), endpoint, method, "issue", "", "", http.NoBody)
		req.Header.Set("Mcp-Session-Id", "obsolete")
		status, headers, _ := sendCUA(t, req)
		require.Equal(t, http.StatusMethodNotAllowed, status)
		require.Equal(t, http.MethodPost, headers.Get("Allow"))
	}
	status, _, body := sendCUA(t, request("issue", "server/discover", "", discover))
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Contains(t, string(body), `"name":"cua-mcp"`)
	require.Contains(t, string(body), `"2026-07-28"`)
	status, _, body = sendCUA(t, request("issue", "tools/list", "", cuaRequestBody("tools/list", "")))
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Contains(t, string(body), `"pty_start"`)

	const start = `"name":"pty_start","arguments":{"operation_id":"op","argv":["cat"]}`
	for _, tc := range []struct {
		name, method, tool, payload string
		edit                        func(*http.Request)
		status, code                int
	}{
		{
			"legacy handshake", "initialize", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`,
			func(req *http.Request) { req.Header.Set(mcppkg.ProtocolVersionHeader, "2025-11-25") }, 400, mcp.CodeUnsupportedProtocolVersion,
		},
		{
			"modern handshake", "initialize", "", cuaRequestBody("initialize", ""),
			nil, 404, rpc2.CodeMethodNotFound,
		},
		{
			"missing version", "tools/call", "pty_start", cuaRequestBody("tools/call", start),
			func(req *http.Request) { req.Header.Del(mcppkg.ProtocolVersionHeader) }, 400, mcp.CodeHeaderMismatch,
		},
		{
			"method mismatch", "tools/list", "pty_start", cuaRequestBody("tools/call", start),
			nil, 400, mcp.CodeHeaderMismatch,
		},
		{
			"name mismatch", "tools/call", "pty_stop", cuaRequestBody("tools/call", start),
			nil, 400, mcp.CodeHeaderMismatch,
		},
		{
			"metadata mismatch", "tools/call", "pty_start", strings.Replace(cuaRequestBody("tools/call", start), mcppkg.ModernProtocolVersion, "2025-11-25", 1),
			nil, 400, mcp.CodeHeaderMismatch,
		},
		{
			"invalid JSON", "tools/call", "pty_start", `{`,
			nil, 400, rpc2.CodeParseError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request("issue", tc.method, tc.tool, tc.payload)
			if tc.edit != nil {
				tc.edit(req)
			}
			actualStatus, _, reply := sendCUA(t, req)
			require.Equal(t, tc.status, actualStatus, "%s", reply)
			require.Equal(t, tc.code, decodeMCPError(t, reply).Code, "%s", reply)
		})
	}
	t.Run("encoded name and obsolete headers", func(t *testing.T) {
		const list = `"name":"list_computers","arguments":{}`
		plain := request("issue", "tools/call", "list_computers", cuaRequestBody("tools/call", list))
		plainStatus, _, expected := sendCUA(t, plain)
		require.Equal(t, http.StatusOK, plainStatus, "%s", expected)
		encodedName := "=?base64?" + base64.StdEncoding.EncodeToString([]byte("list_computers")) + "?="
		legacyHeaders := request("issue", "tools/call", encodedName, cuaRequestBody("tools/call", list))
		legacyHeaders.Header.Set("Mcp-Session-Id", "obsolete")
		legacyHeaders.Header.Set("Last-Event-ID", "obsolete")
		encodedStatus, _, encoded := sendCUA(t, legacyHeaders)
		require.Equal(t, http.StatusOK, encodedStatus, "%s", encoded)
		require.JSONEq(t, string(expected), string(encoded))
	})
	const limit = 32 << 20
	padded := discover + strings.Repeat(" ", limit+1-len(discover))
	for _, path := range []string{mcppkg.CUAPath, "/apis/mcp/issue"} {
		for _, tc := range []struct{ size, status int }{{limit, http.StatusOK}, {limit + 1, http.StatusRequestEntityTooLarge}} {
			req := request("issue", "server/discover", "", padded[:tc.size])
			req.URL.Path = path
			status, _, body = sendCUA(t, req)
			require.Equal(t, tc.status, status, "%s: %s", path, body)
		}
	}
	require.Empty(t, fixture.started)
	require.Zero(t, cuaBindingCount(server))
}

type delayedCUABody struct {
	reader  io.Reader
	waiting chan struct{}
	resume  chan struct{}
}

func (body *delayedCUABody) Read(buf []byte) (int, error) {
	select {
	case <-body.waiting:
	default:
		close(body.waiting)
	}
	<-body.resume
	return body.reader.Read(buf)
}

func TestCUAHTTPPTYDelayedAdmission(t *testing.T) {
	for _, reason := range []string{"binding was revoked", "Session dispatch changed", "Core is shutting down"} {
		t.Run(reason, func(t *testing.T) {
			fixture := startCUAProcessRelay(t)
			server, closeCore := startCUACoreWithRelay(t, fixture.server.URL+"/relay-prefix", 0)
			body := &delayedCUABody{
				reader:  strings.NewReader(cuaRequestBody("tools/call", `"name":"pty_start","arguments":{"operation_id":"late","argv":["cat"]}`)),
				waiting: make(chan struct{}), resume: make(chan struct{}),
			}
			defer func() {
				select {
				case <-body.resume:
				default:
					close(body.resume)
				}
			}()
			req := newCUARequest(t, t.Context(), server.Endpoint(), http.MethodPost, "ticket", "tools/call", "pty_start", body)
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				recorder := httptest.NewRecorder()
				server.http.Handler.ServeHTTP(recorder, req)
				finished <- recorder
			}()
			select {
			case <-body.waiting:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not pass authentication and reach body decoding")
			}
			switch reason {
			case "binding was revoked":
				revokeCUATestBinding(t, server, "ticket")
			case "Session dispatch changed":
				_, err := server.store.database().ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.startEventId','next') WHERE id='ticket'`)
				require.NoError(t, err)
			default:
				require.NoError(t, closeCore())
			}
			close(body.resume)
			select {
			case reply := <-finished:
				require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
				result := decodeCUAProcessResult(t, reply.Body.Bytes())
				require.True(t, result.IsError)
				require.Contains(t, result.Content[0].(*mcp.TextContent).Text, reason)
			case <-time.After(3 * time.Second):
				t.Fatal("request did not finish after its body was released")
			}
			require.Empty(t, fixture.started)
			require.Zero(t, cuaBindingCount(server))
		})
	}
}
