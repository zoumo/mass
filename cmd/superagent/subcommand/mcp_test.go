package subcommand

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"

	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stdioMCPClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr syncBuffer
}

func startSuperagentMCP(t *testing.T, bin, bridgeFile string, env ...string) *stdioMCPClient {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, "mcp", "--bridge-file", bridgeFile)
	cmd.Env = append(os.Environ(), env...)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	c := &stdioMCPClient{
		t:      t,
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
	}
	cmd.Stderr = &c.stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = c.stdin.Close()
		_ = cmd.Wait()
	})
	return c
}

func (c *stdioMCPClient) send(frame any) {
	c.t.Helper()
	data, err := json.Marshal(frame)
	require.NoError(c.t, err)
	data = append(data, '\n')
	_, err = c.stdin.Write(data)
	require.NoError(c.t, err)
}

func (c *stdioMCPClient) sendRaw(line string) {
	c.t.Helper()
	_, err := io.WriteString(c.stdin, line+"\n")
	require.NoError(c.t, err)
}

func (c *stdioMCPClient) readResponse() testRPCResponse {
	c.t.Helper()
	type readResult struct {
		line []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		line, err := c.stdout.ReadBytes('\n')
		ch <- readResult{line: line, err: err}
	}()
	select {
	case res := <-ch:
		require.NoError(c.t, res.err, "stderr=%s", c.stderr.String())
		var out testRPCResponse
		require.NoError(c.t, json.Unmarshal(bytes.TrimSpace(res.line), &out), "invalid JSON-RPC stdout frame: %q", string(res.line))
		out.Raw = bytes.TrimSpace(res.line)
		return out
	case <-time.After(10 * time.Second):
		c.t.Fatalf("timed out waiting for MCP stdio response; stderr=%s", c.stderr.String())
		return testRPCResponse{}
	}
}

func (c *stdioMCPClient) request(frame any) testRPCResponse {
	c.t.Helper()
	c.send(frame)
	return c.readResponse()
}

type testRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpc2.Error     `json:"error"`
	Raw     []byte          `json:"-"`
}

func writeTokenFile(t *testing.T, dir, name, token string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(token+"\n"), perm))
	return path
}

func writeBridgeFileAtomic(t *testing.T, path string, cfg mcppkg.BridgeConfig) {
	t.Helper()
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".mcp-bridge-test-*")
	require.NoError(t, err)
	_, err = tmp.Write(append(data, '\n'))
	require.NoError(t, err)
	require.NoError(t, tmp.Chmod(0o600))
	require.NoError(t, tmp.Close())
	require.NoError(t, os.Rename(tmp.Name(), path))
}

func buildSuperagentBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "superagent")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "..")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build failed: %s", string(out))
	return bin
}

type recordedCoreCall struct {
	AuthHeader      string
	ProtocolVersion string
	Method          string
	Name            string
	Accept          string
	ContentType     string
	Request         mcppkg.Request
	Params          struct {
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments"`
		Meta      map[string]json.RawMessage `json:"_meta"`
	}
}

func newFakeCoreMCPServer(t *testing.T, expectedToken, marker string, onCall func(recordedCoreCall) (any, int, any)) (*httptest.Server, chan recordedCoreCall) {
	t.Helper()
	calls := make(chan recordedCoreCall, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != mcppkg.CodeModePath || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": model.Problem("unauthorized", "valid MCP bridge credential is required"),
			})
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req mcppkg.Request
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if rejection := mcppkg.AdmitModernMCPRequest(r.Header, req); rejection != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rejection.StatusCode)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   rejection.RPCError,
			})
			return
		}
		rec := recordedCoreCall{
			AuthHeader:      r.Header.Get("Authorization"),
			ProtocolVersion: r.Header.Get(mcppkg.ProtocolVersionHeader),
			Method:          r.Header.Get(mcppkg.MethodHeader),
			Name:            r.Header.Get(mcppkg.NameHeader),
			Accept:          r.Header.Get("Accept"),
			ContentType:     r.Header.Get("Content-Type"),
			Request:         req,
		}
		if req.Params != nil {
			_ = json.Unmarshal(*req.Params, &rec.Params)
		}
		calls <- rec

		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "application/json")
		if onCall != nil {
			payload, status, rawBody := onCall(rec)
			if rawBody != nil {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(rawBody)
				return
			}
			raw, _ := json.Marshal(payload)
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content":           []*mcp.TextContent{{Text: string(raw)}},
					"structuredContent": json.RawMessage(raw),
					"isError":           false,
					"resultType":        "complete",
					"_meta": map[string]any{
						mcp.MetaKeyServerInfo: mcp.Implementation{Name: mcppkg.BridgeServerName, Version: "v1"},
					},
				},
			})
			return
		}
		raw, _ := json.Marshal(map[string]any{
			"bound":  true,
			"marker": marker,
			"tools":  []any{},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content":           []*mcp.TextContent{{Text: string(raw)}},
				"structuredContent": json.RawMessage(raw),
				"isError":           false,
				"resultType":        "complete",
				"_meta": map[string]any{
					mcp.MetaKeyServerInfo: mcp.Implementation{Name: mcppkg.BridgeServerName, Version: "v1"},
				},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, calls
}

func TestMCPBridgeFlagValidation(t *testing.T) {
	cmd := New()
	cmd.SetArgs([]string{"mcp"})
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "bridge-file")

	cmd = New()
	cmd.SetArgs([]string{"mcp", "--bridge-file", "   "})
	err = cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "bridge-file")

	cmd = New()
	cmd.SetArgs([]string{"mcp", "--bridge-file", "/tmp/bad\x00path"})
	err = cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "NUL")
}

func TestMCPBridgeSubprocess(t *testing.T) {
	bin := buildSuperagentBinary(t)

	t.Run("CoreOfflineDiscoveryAndProbes", func(t *testing.T) {
		missingBridge := filepath.Join(t.TempDir(), "does-not-exist", mcppkg.BridgeFileName)
		client := startSuperagentMCP(t, bin, missingBridge)

		// server/discover works with Core completely offline and bridge file absent.
		discover := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "server/discover",
			"params":  map[string]any{},
		})
		require.Nil(t, discover.Error)
		require.Equal(t, `1`, string(discover.ID))
		var discoverResult struct {
			SupportedVersions []string                   `json:"supportedVersions"`
			Capabilities      mcp.ServerCapabilities     `json:"capabilities"`
			CacheScope        string                     `json:"cacheScope"`
			TTLMs             *int                       `json:"ttlMs"`
			ResultType        string                     `json:"resultType"`
			Meta              map[string]json.RawMessage `json:"_meta"`
		}
		require.NoError(t, json.Unmarshal(discover.Result, &discoverResult))
		require.Equal(t, []string{mcppkg.ModernProtocolVersion}, discoverResult.SupportedVersions)
		require.NotNil(t, discoverResult.Capabilities.Tools)
		require.Equal(t, "private", discoverResult.CacheScope)
		require.NotNil(t, discoverResult.TTLMs)
		require.Equal(t, 0, *discoverResult.TTLMs)
		require.Equal(t, "complete", discoverResult.ResultType)
		var serverInfo mcp.Implementation
		require.NoError(t, json.Unmarshal(discoverResult.Meta[mcp.MetaKeyServerInfo], &serverInfo))
		require.Equal(t, mcppkg.BridgeServerName, serverInfo.Name)

		// initialize supports both legacy and modern negotiation.
		initResp := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      "init-1",
			"method":  "initialize",
			"params":  map[string]any{"protocolVersion": "2025-06-18"},
		})
		require.Nil(t, initResp.Error)
		require.Equal(t, `"init-1"`, string(initResp.ID))
		var initResult struct {
			ProtocolVersion string                 `json:"protocolVersion"`
			Capabilities    mcp.ServerCapabilities `json:"capabilities"`
			ServerInfo      mcp.Implementation     `json:"serverInfo"`
		}
		require.NoError(t, json.Unmarshal(initResp.Result, &initResult))
		require.Equal(t, "2025-06-18", initResult.ProtocolVersion)
		require.NotNil(t, initResult.Capabilities.Tools)
		require.Equal(t, mcppkg.BridgeServerName, initResult.ServerInfo.Name)

		// notifications/initialized must emit no response frame.
		client.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

		// tools/list returns strictly the 3 Code Mode tools.
		listResp := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/list",
			"params":  map[string]any{},
		})
		require.Nil(t, listResp.Error)
		require.Equal(t, `2`, string(listResp.ID))
		var listResult struct {
			Tools      []mcp.Tool `json:"tools"`
			CacheScope string     `json:"cacheScope"`
			TTLMs      *int       `json:"ttlMs"`
			ResultType string     `json:"resultType"`
		}
		require.NoError(t, json.Unmarshal(listResp.Result, &listResult))
		require.Equal(t, "private", listResult.CacheScope)
		require.NotNil(t, listResult.TTLMs)
		require.Equal(t, 0, *listResult.TTLMs)
		require.Equal(t, "complete", listResult.ResultType)
		require.Len(t, listResult.Tools, 3)
		require.Equal(t, []string{mcppkg.CodeModeToolSearch, mcppkg.CodeModeToolDescribe, mcppkg.CodeModeToolExecute},
			[]string{listResult.Tools[0].Name, listResult.Tools[1].Name, listResult.Tools[2].Name})

		// resources probes return empty lists.
		resResp := client.request(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "resources/list"})
		require.Nil(t, resResp.Error)
		require.JSONEq(t, `{"resources":[]}`, string(resResp.Result))

		tmplResp := client.request(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "resources/templates/list"})
		require.Nil(t, tmplResp.Error)
		require.JSONEq(t, `{"resourceTemplates":[]}`, string(tmplResp.Result))

		pingResp := client.request(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "ping"})
		require.Nil(t, pingResp.Error)
		require.JSONEq(t, `{}`, string(pingResp.Result))

		// Unknown method returns -32601.
		unknownResp := client.request(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "prompts/list"})
		require.NotNil(t, unknownResp.Error)
		require.Equal(t, int64(rpc2.CodeMethodNotFound), unknownResp.Error.Code)

		// Malformed JSON returns -32700.
		client.sendRaw("{not valid json")
		parseResp := client.readResponse()
		require.NotNil(t, parseResp.Error)
		require.Equal(t, int64(rpc2.CodeParseError), parseResp.Error.Code)
		require.Equal(t, "null", string(parseResp.ID))
	})

	t.Run("ForwardThreadIDAndPreserveClientCapabilities", func(t *testing.T) {
		const token = "bridge-secret-token-for-forwarding-test-123456"
		dir := t.TempDir()
		tokenFile := writeTokenFile(t, dir, mcppkg.BridgeTokenFileName, token, 0o600)
		bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

		core, calls := newFakeCoreMCPServer(t, token, "ok-thread", nil)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: core.URL + "/", TokenFile: tokenFile})

		client := startSuperagentMCP(t, bin, bridgeFile, claudeCodeSessionEnvVar+"=claude-env-should-not-win")
		resp := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      "call-42",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      mcppkg.CodeModeToolSearch,
				"arguments": map[string]any{"keyword": "issue"},
				"_meta": map[string]any{
					mcppkg.CodexThreadMetaKey:     "codex-thread-99",
					mcp.MetaKeyClientCapabilities: map[string]any{"experimental": map[string]any{"custom": true}},
				},
			},
		})
		require.Nil(t, resp.Error)
		require.Equal(t, `"call-42"`, string(resp.ID))

		call := <-calls
		require.Equal(t, "Bearer "+token, call.AuthHeader)
		require.Equal(t, mcppkg.ModernProtocolVersion, call.ProtocolVersion)
		require.Equal(t, "tools/call", call.Method)
		require.Equal(t, mcppkg.CodeModeToolSearch, call.Name)
		require.Equal(t, "application/json", call.ContentType)
		require.Equal(t, "application/json, text/event-stream", call.Accept)
		require.JSONEq(t, `"codex-thread-99"`, string(call.Params.Meta[mcppkg.CodexThreadMetaKey]))
		_, hasClaude := call.Params.Meta[mcppkg.ClaudeSessionMetaKey]
		require.False(t, hasClaude, "existing threadId must not be overwritten or shadowed by CLAUDE_CODE_SESSION_ID")
		require.JSONEq(t, `{"experimental":{"custom":true}}`, string(call.Params.Meta[mcp.MetaKeyClientCapabilities]))
		require.JSONEq(t, `"`+mcppkg.ModernProtocolVersion+`"`, string(call.Params.Meta[mcp.MetaKeyProtocolVersion]))

		var result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				Bound  bool   `json:"bound"`
				Marker string `json:"marker"`
			} `json:"structuredContent"`
		}
		require.NoError(t, json.Unmarshal(resp.Result, &result))
		require.False(t, result.IsError)
		require.True(t, result.StructuredContent.Bound)
		require.Equal(t, "ok-thread", result.StructuredContent.Marker)
	})

	t.Run("InjectClaudeSessionIDWhenMissingAndPreserveInvalidKey", func(t *testing.T) {
		const token = "bridge-secret-token-for-claude-test-1234567"
		dir := t.TempDir()
		tokenFile := writeTokenFile(t, dir, mcppkg.BridgeTokenFileName, token, 0o600)
		bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

		core, calls := newFakeCoreMCPServer(t, token, "ok-claude", nil)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: core.URL, TokenFile: tokenFile})

		client := startSuperagentMCP(t, bin, bridgeFile, claudeCodeSessionEnvVar+"=claude-sess-777")
		resp := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      mcppkg.CodeModeToolSearch,
				"arguments": map[string]any{},
			},
		})
		require.Nil(t, resp.Error)
		call := <-calls
		require.JSONEq(t, `"claude-sess-777"`, string(call.Params.Meta[mcppkg.ClaudeSessionMetaKey]))
		require.JSONEq(t, `{}`, string(call.Params.Meta[mcp.MetaKeyClientCapabilities]))

		// Non-string session key must be preserved untouched (not overwritten by CLAUDE_CODE_SESSION_ID).
		_ = client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      11,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      mcppkg.CodeModeToolSearch,
				"arguments": map[string]any{},
				"_meta": map[string]any{
					mcppkg.CodexThreadMetaKey: 12345,
				},
			},
		})
		call = <-calls
		require.JSONEq(t, `12345`, string(call.Params.Meta[mcppkg.CodexThreadMetaKey]))
		_, hasClaude := call.Params.Meta[mcppkg.ClaudeSessionMetaKey]
		require.False(t, hasClaude)
	})

	t.Run("UnboundSessionPassesThrough", func(t *testing.T) {
		const token = "bridge-secret-token-for-unbound-test-123456"
		dir := t.TempDir()
		tokenFile := writeTokenFile(t, dir, mcppkg.BridgeTokenFileName, token, 0o600)
		bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

		core, _ := newFakeCoreMCPServer(t, token, "", func(recordedCoreCall) (any, int, any) {
			return map[string]any{
				"bound":   false,
				"tools":   []any{},
				"message": "This session is not bound to a Superagent role.",
			}, http.StatusOK, nil
		})
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: core.URL, TokenFile: tokenFile})

		client := startSuperagentMCP(t, bin, bridgeFile)
		resp := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      mcppkg.CodeModeToolSearch,
				"arguments": map[string]any{},
				"_meta":     map[string]any{mcppkg.CodexThreadMetaKey: "ordinary-session"},
			},
		})
		require.Nil(t, resp.Error)
		var result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				Bound bool  `json:"bound"`
				Tools []any `json:"tools"`
			} `json:"structuredContent"`
		}
		require.NoError(t, json.Unmarshal(resp.Result, &result))
		require.False(t, result.IsError)
		require.False(t, result.StructuredContent.Bound)
		require.Empty(t, result.StructuredContent.Tools)
	})

	t.Run("LivePortSwitchOnSingleSubprocess", func(t *testing.T) {
		const token1 = "bridge-secret-token-port-A-123456789012345"
		const token2 = "bridge-secret-token-port-B-123456789012345"
		dir := t.TempDir()
		tokenFile := writeTokenFile(t, dir, mcppkg.BridgeTokenFileName, token1, 0o600)
		bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

		coreA, _ := newFakeCoreMCPServer(t, token1, "port-A", nil)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: coreA.URL, TokenFile: tokenFile})

		client := startSuperagentMCP(t, bin, bridgeFile)
		respA := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":  mcppkg.CodeModeToolSearch,
				"_meta": map[string]any{mcppkg.CodexThreadMetaKey: "live-switch-thread"},
			},
		})
		require.Nil(t, respA.Error)
		require.Contains(t, string(respA.Result), "port-A")

		// Shut down Core A, start Core B on a new port with a rotated token, atomically update bridge file.
		coreA.Close()
		coreB, _ := newFakeCoreMCPServer(t, token2, "port-B", nil)
		tokenFile2 := writeTokenFile(t, dir, "mcp-bridge-2.token", token2, 0o600)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: coreB.URL, TokenFile: tokenFile2})

		respB := client.request(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":  mcppkg.CodeModeToolSearch,
				"_meta": map[string]any{mcppkg.CodexThreadMetaKey: "live-switch-thread"},
			},
		})
		require.Nil(t, respB.Error)
		require.Contains(t, string(respB.Result), "port-B")
		require.NotContains(t, string(respB.Raw), token1)
		require.NotContains(t, string(respB.Raw), token2)
	})

	t.Run("GracefulErrorsNoLeakAndRecovery", func(t *testing.T) {
		const token = "super-sensitive-bridge-token-do-not-leak-999"
		dir := t.TempDir()
		bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)
		client := startSuperagentMCP(t, bin, bridgeFile)

		assertToolError := func(resp testRPCResponse, expectedCode string) {
			t.Helper()
			require.Nil(t, resp.Error)
			require.NotContains(t, string(resp.Raw), token)
			require.NotContains(t, client.stderr.String(), token)
			var result struct {
				IsError           bool `json:"isError"`
				StructuredContent struct {
					Error model.Error `json:"error"`
				} `json:"structuredContent"`
			}
			require.NoError(t, json.Unmarshal(resp.Result, &result))
			require.True(t, result.IsError)
			require.Equal(t, expectedCode, result.StructuredContent.Error.Code)
		}

		// 1. Missing bridge file.
		assertToolError(client.request(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		}), "unavailable")

		// 2. Missing token file.
		missingToken := filepath.Join(dir, "missing.token")
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: "http://127.0.0.1:1", TokenFile: missingToken})
		assertToolError(client.request(map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		}), "unavailable")

		// 3. Overly permissive token file (0644).
		openToken := writeTokenFile(t, dir, "open.token", token, 0o644)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: "http://127.0.0.1:1", TokenFile: openToken})
		assertToolError(client.request(map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		}), "unavailable")

		// 4. Core offline (connection refused on closed ephemeral port).
		deadCore, _ := newFakeCoreMCPServer(t, token, "dead", nil)
		deadURL := deadCore.URL
		deadCore.Close()
		tokenFile := writeTokenFile(t, dir, mcppkg.BridgeTokenFileName, token, 0o600)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: deadURL, TokenFile: tokenFile})
		assertToolError(client.request(map[string]any{
			"jsonrpc": "2.0", "id": 4, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		}), "unavailable")

		// 5. Core returns HTTP 401.
		unauthCore, _ := newFakeCoreMCPServer(t, "different-token-value-12345678901234567", "nope", nil)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: unauthCore.URL, TokenFile: tokenFile})
		assertToolError(client.request(map[string]any{
			"jsonrpc": "2.0", "id": 5, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		}), "unauthorized")

		// 6. Core returns HTTP 503.
		busyCore, _ := newFakeCoreMCPServer(t, token, "", func(recordedCoreCall) (any, int, any) {
			return nil, http.StatusServiceUnavailable, map[string]any{"error": model.Problem("unavailable", "busy")}
		})
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: busyCore.URL, TokenFile: tokenFile})
		assertToolError(client.request(map[string]any{
			"jsonrpc": "2.0", "id": 6, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		}), "unavailable")

		// 7. Recovery on the exact same live subprocess.
		healthyCore, _ := newFakeCoreMCPServer(t, token, "recovered", nil)
		writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: healthyCore.URL, TokenFile: tokenFile})
		recovered := client.request(map[string]any{
			"jsonrpc": "2.0", "id": 7, "method": "tools/call",
			"params": map[string]any{"name": mcppkg.CodeModeToolSearch},
		})
		require.Nil(t, recovered.Error)
		require.Contains(t, string(recovered.Result), "recovered")
		require.NotContains(t, string(recovered.Raw), token)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestMCPBridgeRetriesOnceAfterReloadOnTransportError(t *testing.T) {
	const token1 = "retry-token-1-1234567890123456789012345"
	const token2 = "retry-token-2-1234567890123456789012345"
	dir := t.TempDir()
	tokenFile1 := writeTokenFile(t, dir, "token1", token1, 0o600)
	tokenFile2 := writeTokenFile(t, dir, "token2", token2, 0o600)
	bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

	coreB, _ := newFakeCoreMCPServer(t, token2, "retried-port-B", nil)
	writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: "http://127.0.0.1:1", TokenFile: tokenFile1})

	bridge := newMCPBridge(bridgeFile, "")
	var attempts atomic.Int32
	base := http.DefaultTransport
	bridge.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			require.Equal(t, "http://127.0.0.1:1"+mcppkg.CodeModePath, req.URL.String())
			require.Equal(t, "Bearer "+token1, req.Header.Get("Authorization"))
			// Simulate Core restarting on port B right after the bridge read the stale file.
			writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: coreB.URL, TokenFile: tokenFile2})
			return nil, io.EOF
		}
		require.Equal(t, coreB.URL+mcppkg.CodeModePath, req.URL.String())
		require.Equal(t, "Bearer "+token2, req.Header.Get("Authorization"))
		return base.RoundTrip(req)
	})

	params := json.RawMessage(`{"name":"search_tools","_meta":{"threadId":"retry-thread"}}`)
	resp := bridge.handleLine(t.Context(), mustMarshalJSON(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params":  params,
	}))
	require.NotNil(t, resp)
	require.Nil(t, resp.Error)
	require.Equal(t, int32(2), attempts.Load())
	raw, err := json.Marshal(resp.Result)
	require.NoError(t, err)
	require.Contains(t, string(raw), "retried-port-B")
}

func TestMCPBridgeDoesNotRetryUnchangedTargetOnTransportError(t *testing.T) {
	const token = "no-retry-token-1234567890123456789012345"
	dir := t.TempDir()
	tokenFile := writeTokenFile(t, dir, "token", token, 0o600)
	bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)
	writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: "http://127.0.0.1:1", TokenFile: tokenFile})

	bridge := newMCPBridge(bridgeFile, "")
	var attempts atomic.Int32
	bridge.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return nil, io.EOF
	})

	resp := bridge.handleLine(t.Context(), mustMarshalJSON(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params":  json.RawMessage(`{"name":"execute","_meta":{"threadId":"no-retry-thread"}}`),
	}))
	require.NotNil(t, resp)
	require.Nil(t, resp.Error)
	require.Equal(t, int32(1), attempts.Load())
	raw, err := json.Marshal(resp.Result)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"isError":true`)
	require.Contains(t, string(raw), `"unavailable"`)
}

func TestMCPBridgeRetriesOnceOn401WhenTokenRotated(t *testing.T) {
	const oldToken = "old-token-value-123456789012345678901234"
	const newToken = "new-token-value-123456789012345678901234"
	dir := t.TempDir()
	tokenFile := writeTokenFile(t, dir, mcppkg.BridgeTokenFileName, oldToken, 0o600)
	bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

	var seenAuth []string
	var mu sync.Mutex
	var rotated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+newToken {
			if rotated.CompareAndSwap(false, true) {
				if err := os.WriteFile(tokenFile, []byte(newToken+"\n"), 0o600); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": model.Problem("unauthorized", "token rotated"),
			})
			return
		}
		var req mcppkg.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		payload := []byte(`{"bound":true,"marker":"rotated-ok"}`)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content":           []*mcp.TextContent{{Text: string(payload)}},
				"structuredContent": json.RawMessage(payload),
				"isError":           false,
				"resultType":        "complete",
				"_meta": map[string]any{
					mcp.MetaKeyServerInfo: mcp.Implementation{Name: mcppkg.BridgeServerName, Version: "v1"},
				},
			},
		})
	}))
	t.Cleanup(srv.Close)

	writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: srv.URL, TokenFile: tokenFile})
	bridge := newMCPBridge(bridgeFile, "")

	resp := bridge.handleLine(t.Context(), mustMarshalJSON(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params":  json.RawMessage(`{"name":"search_tools","_meta":{"threadId":"rotate-thread"}}`),
	}))
	require.NotNil(t, resp)
	require.Nil(t, resp.Error)
	mu.Lock()
	require.Equal(t, []string{"Bearer " + oldToken, "Bearer " + newToken}, seenAuth)
	mu.Unlock()
	raw, err := json.Marshal(resp.Result)
	require.NoError(t, err)
	require.Contains(t, string(raw), "rotated-ok")
	require.NotContains(t, string(raw), oldToken)
	require.NotContains(t, string(raw), newToken)
}

func TestMCPBridgeReplyIssueCommitThenDisconnectDeduplicates(t *testing.T) {
	for _, test := range []struct {
		name            string
		operationID     json.RawMessage
		wantOperationID string
	}{
		{name: "omitted"},
		{name: "empty", operationID: json.RawMessage(`""`)},
		{name: "null", operationID: json.RawMessage(`null`)},
		{name: "explicit", operationID: json.RawMessage(`"explicit-id"`), wantOperationID: "explicit-id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			testReplyIssueCommitThenDisconnect(t, test.operationID, test.wantOperationID)
		})
	}
}

func testReplyIssueCommitThenDisconnect(t *testing.T, operationID json.RawMessage, wantOperationID string) {
	t.Helper()
	const token1 = "reply-dedup-token-1-12345678901234567890"
	const token2 = "reply-dedup-token-2-12345678901234567890"
	dir := t.TempDir()
	tokenFile1 := writeTokenFile(t, dir, "token1", token1, 0o600)
	tokenFile2 := writeTokenFile(t, dir, "token2", token2, 0o600)
	bridgeFile := filepath.Join(dir, mcppkg.BridgeFileName)

	store, err := storage.Open(t.Context(), storage.Config{
		DataDir: filepath.Join(dir, "core"), RouterWorkspace: filepath.Join(dir, "core", "router-workspace"),
	}, storage.OpenOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	binding := sessionpkg.SessionBinding{
		ID: "binding-1", Role: "ticket", OwnerID: "mass-i1-t2", IssueID: "mass-i1", TicketID: "mass-i1-t2",
		State: "ready", SessionID: "reply-dedup-thread", SessionUID: "reply-dedup-uid",
	}
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO work_items(type,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue','','','active',1,?1,?1,'issue')`, model.Now())
	require.NoError(t, err)
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('ticket',?1,'','','active',1,?2,?2,'ticket')`, binding.IssueID, model.Now())
	require.NoError(t, err)
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES(?,?,?,1,?,'ticket-token','{}',?,?)`, binding.ID, binding.Role, binding.OwnerID, model.Now(), binding.State, string(mustMarshalJSON(t, binding)))
	require.NoError(t, err)
	tickets := ticketpkg.New(ticketpkg.Options{
		Persistence: store,
		LoadBinding: func(context.Context, *sql.Tx, string) (sessionpkg.SessionBinding, error) {
			return binding, nil
		},
		SaveBindingBody: func(context.Context, *sql.Tx, sessionpkg.SessionBinding) error { return nil },
	})
	type replyAttempt struct {
		operationID string
		eventID     string
	}
	var mu sync.Mutex
	var attempts []replyAttempt
	commitReply := func(w http.ResponseWriter, r *http.Request, token string) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("unexpected bridge credential")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var params struct {
			Name      string `json:"name"`
			Arguments struct {
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"arguments"`
		}
		var req mcppkg.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode MCP request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if req.Params == nil || json.Unmarshal(*req.Params, &params) != nil ||
			params.Name != mcppkg.CodeModeToolExecute || params.Arguments.Tool != "reply_issue" {
			t.Error("unexpected MCP tool call")
			http.Error(w, "invalid tool call", http.StatusBadRequest)
			return
		}
		var replyArgs ticketpkg.ReplyIssueRequest
		if err := json.Unmarshal(params.Arguments.Arguments, &replyArgs); err != nil {
			t.Errorf("decode reply arguments: %v", err)
			http.Error(w, "invalid reply arguments", http.StatusBadRequest)
			return
		}
		payload, err := tickets.Reply(r.Context(), binding, params.Arguments.Arguments)
		if err != nil {
			t.Errorf("commit reply: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var receipt ticketpkg.ReplyReceipt
		if err := json.Unmarshal(payload, &receipt); err != nil {
			t.Errorf("decode reply receipt: %v", err)
			http.Error(w, "invalid reply receipt", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		attempts = append(attempts, replyAttempt{operationID: replyArgs.OperationID, eventID: receipt.EventID})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content":           []*mcp.TextContent{{Text: string(payload)}},
				"structuredContent": payload,
				"isError":           false,
				"resultType":        "complete",
				"_meta": map[string]any{
					mcp.MetaKeyServerInfo: mcp.Implementation{Name: mcppkg.BridgeServerName, Version: "v1"},
				},
			},
		}); err != nil {
			t.Errorf("encode reply result: %v", err)
		}
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		commitReply(w, r, token2)
	}))
	t.Cleanup(srv2.Close)

	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := httptest.NewRecorder()
		commitReply(response, r, token1)
		if response.Code != http.StatusOK {
			http.Error(w, response.Body.String(), response.Code)
			return
		}
		data, err := json.Marshal(mcppkg.BridgeConfig{CoreURL: srv2.URL, TokenFile: tokenFile2})
		if err != nil {
			t.Errorf("srv1 marshal bridge config: %v", err)
			return
		}
		if err := os.WriteFile(bridgeFile, append(data, '\n'), 0o600); err != nil {
			t.Errorf("srv1 write bridge config: %v", err)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("srv1 ResponseWriter does not implement http.Hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("srv1 hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv1.Close)

	writeBridgeFileAtomic(t, bridgeFile, mcppkg.BridgeConfig{CoreURL: srv1.URL, TokenFile: tokenFile1})
	bridge := newMCPBridge(bridgeFile, "")

	replyArguments := map[string]any{"content": ticketpkg.Markdown("done")}
	if operationID != nil {
		replyArguments["operationId"] = operationID
	}
	resp := bridge.handleLine(t.Context(), mustMarshalJSON(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params": map[string]any{
			"name": mcppkg.CodeModeToolExecute,
			"arguments": map[string]any{
				"tool":      "reply_issue",
				"arguments": replyArguments,
			},
			"_meta": map[string]any{mcppkg.CodexThreadMetaKey: binding.SessionID},
		},
	}))
	require.NotNil(t, resp)
	require.Nil(t, resp.Error)

	var eventCount int
	var persistedEventID string
	require.NoError(t, store.DB().QueryRowContext(t.Context(),
		`SELECT count(*), coalesce(min(event_id),'') FROM internal_events WHERE kind=?`, ticketpkg.TicketReplyKind,
	).Scan(&eventCount, &persistedEventID))
	require.Equal(t, 1, eventCount)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, attempts, 2)
	require.Equal(t, attempts[0], attempts[1])
	if wantOperationID == "" {
		require.Regexp(t, `^reply_.+`, attempts[0].operationID)
	} else {
		require.Equal(t, wantOperationID, attempts[0].operationID)
	}
	require.Equal(t, persistedEventID, attempts[0].eventID)

	raw, err := json.Marshal(resp.Result)
	require.NoError(t, err)
	var result struct {
		IsError           bool                   `json:"isError"`
		StructuredContent ticketpkg.ReplyReceipt `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	require.False(t, result.IsError)
	require.Equal(t, persistedEventID, result.StructuredContent.EventID)
}

func TestEnsureReplyIssueOperationIDPreservesExplicitAndUnrelated(t *testing.T) {
	// Explicit non-string value must not be overwritten.
	nonStringOp := json.RawMessage(`{"tool":"reply_issue","arguments":{"operationId":123,"content":{"blocks":[]}}}`)
	require.Equal(t, nonStringOp, ensureReplyIssueOperationID(mcppkg.CodeModeToolExecute, nonStringOp))

	// Explicit valid operationId must be preserved.
	explicitOp := json.RawMessage(`{"tool":"reply_issue","arguments":{"operationId":"my-op-1","content":{"blocks":[]}}}`)
	require.Equal(t, explicitOp, ensureReplyIssueOperationID(mcppkg.CodeModeToolExecute, explicitOp))

	blankOp := json.RawMessage(`{"tool":"reply_issue","arguments":{"operationId":"  ","content":{"blocks":[]}}}`)
	require.Equal(t, blankOp, ensureReplyIssueOperationID(mcppkg.CodeModeToolExecute, blankOp))

	// Unrelated tool must not be mutated.
	otherTool := json.RawMessage(`{"tool":"create_ticket","arguments":{"title":"t","template":"default"}}`)
	require.Equal(t, otherTool, ensureReplyIssueOperationID(mcppkg.CodeModeToolExecute, otherTool))

	// Non-execute MCP tool must not be mutated.
	emptyOp := json.RawMessage(`{"tool":"reply_issue","arguments":{"operationId":"","content":{"blocks":[]}}}`)
	require.Equal(t, emptyOp, ensureReplyIssueOperationID(mcppkg.CodeModeToolSearch, emptyOp))

	// Invalid/missing nested arguments must not be mutated.
	noArgs := json.RawMessage(`{"tool":"reply_issue"}`)
	require.Equal(t, noArgs, ensureReplyIssueOperationID(mcppkg.CodeModeToolExecute, noArgs))
}

func TestMCPBridgeServeExitsPromptlyOnContextCancel(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	defer func() { _ = pr.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	bridge := newMCPBridge(filepath.Join(t.TempDir(), mcppkg.BridgeFileName), "")
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- bridge.serve(ctx, pr, &out)
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("bridge.serve did not exit promptly after context cancellation with blocked stdin")
	}
}

func TestEncodeMCPNameHeader(t *testing.T) {
	require.Equal(t, "search_tools", encodeMCPNameHeader("search_tools"))
	encoded := encodeMCPNameHeader("工具")
	decoded, ok := mcppkg.DecodeMCPNameHeader(encoded)
	require.True(t, ok)
	require.Equal(t, "工具", decoded)

	sentinel := "=?base64?YWJj?="
	encodedSentinel := encodeMCPNameHeader(sentinel)
	decoded, ok = mcppkg.DecodeMCPNameHeader(encodedSentinel)
	require.True(t, ok)
	require.Equal(t, sentinel, decoded)
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}
