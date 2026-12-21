package corefixture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const MCPTestProtocolVersion = "2026-07-28"

const (
	mcpMetaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	mcpMetaClientInfo         = "io.modelcontextprotocol/clientInfo"
	mcpMetaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
)

type mcpTestResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int         `json:"code"`
		Message string      `json:"message"`
		Data    model.Error `json:"data"`
	} `json:"error"`
}

type MCPTestToolResult struct {
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

func DecodeMCPToolError(t *testing.T, result MCPTestToolResult) model.Error {
	t.Helper()
	require.True(t, result.IsError)
	var failure struct {
		Error model.Error `json:"error"`
	}
	require.NoError(t, json.Unmarshal(result.StructuredContent, &failure))
	return failure.Error
}

// RoleToken records the binding role so callers can use shared tools on each role's URL.
var roleByToken sync.Map

func NewMCPRequest(ctx context.Context, endpoint, token, method string, id, params any) (*http.Request, error) {
	role, ok := roleByToken.Load(token)
	if !ok {
		return nil, errors.New("missing fixture binding role")
	}
	return NewMCPRequestAt(ctx, endpoint+"/apis/mcp/"+role.(string), token, method, id, params)
}

func NewMCPRequestAt(ctx context.Context, endpoint, token, method string, id, params any) (*http.Request, error) {
	wireParams, name, err := modernMCPParams(method, params)
	if err != nil {
		return nil, err
	}
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		message["id"] = id
	}
	message["params"] = wireParams
	body, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", MCPTestProtocolVersion)
	req.Header.Set("Mcp-Method", method)
	if method == "tools/call" && name != "" {
		req.Header.Set("Mcp-Name", name)
	}
	return req, nil
}

func modernMCPParams(method string, params any) (json.RawMessage, string, error) {
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, "", err
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if existing, ok := fields["_meta"]; ok {
		if err := json.Unmarshal(existing, &meta); err != nil {
			return nil, "", err
		}
		if meta == nil {
			meta = map[string]json.RawMessage{}
		}
	}
	set := func(key, rawValue string) {
		if _, ok := meta[key]; !ok {
			meta[key] = json.RawMessage(rawValue)
		}
	}
	set(mcpMetaProtocolVersion, `"`+MCPTestProtocolVersion+`"`)
	set(mcpMetaClientInfo, `{"name":"core-fixture","version":"1"}`)
	set(mcpMetaClientCapabilities, `{}`)
	fields["_meta"], err = json.Marshal(meta)
	if err != nil {
		return nil, "", err
	}
	raw, err = json.Marshal(fields)
	if err != nil {
		return nil, "", err
	}
	var name string
	if method == "tools/call" {
		_ = json.Unmarshal(fields["name"], &name)
	}
	return raw, name, nil
}

func NewMCPToolRequest(ctx context.Context, endpoint, token, tool string, args any) (*http.Request, error) {
	return NewMCPRequest(ctx, endpoint, token, "tools/call", 1, map[string]any{"name": tool, "arguments": args})
}

func SendMCPRequest(t *testing.T, req *http.Request) (int, []byte) {
	t.Helper()
	result := DoMCPRequest(req)
	require.NoError(t, result.Err)
	return result.Status, result.Body
}

type MCPHTTPResult struct {
	Status int
	Body   []byte
	Err    error
}

func DoMCPRequest(req *http.Request) MCPHTTPResult {
	client := http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		return MCPHTTPResult{Err: err}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return MCPHTTPResult{Status: response.StatusCode, Body: body, Err: err}
}

func DecodeMCPResponse(t *testing.T, body []byte, id string) mcpTestResponse {
	t.Helper()
	var response mcpTestResponse
	require.NoError(t, json.Unmarshal(body, &response), string(body))
	require.Equal(t, "2.0", response.JSONRPC)
	require.JSONEq(t, id, string(response.ID))
	return response
}

// Map MCP domain errors to the status/code conventions used by the existing
// business assertions. The raw MCP response is verified before normalization.
func RequestMCPTool(t *testing.T, endpoint, tool, token string, args any) (int, []byte) {
	t.Helper()
	req, err := NewMCPToolRequest(t.Context(), endpoint, token, tool, args)
	require.NoError(t, err)
	status, body := SendMCPRequest(t, req)
	return NormalizeMCPToolResult(t, status, body)
}

func NormalizeMCPToolResult(t *testing.T, status int, body []byte) (int, []byte) {
	t.Helper()
	if status != http.StatusOK {
		return status, body
	}
	response := DecodeMCPResponse(t, body, "1")
	var e model.Error
	if response.Error == nil {
		var toolResult MCPTestToolResult
		require.NoError(t, json.Unmarshal(response.Result, &toolResult))
		require.NotEmpty(t, toolResult.StructuredContent)
		if !toolResult.IsError {
			result, err := json.Marshal(map[string]json.RawMessage{"result": toolResult.StructuredContent})
			require.NoError(t, err)
			return status, result
		}
		e = DecodeMCPToolError(t, toolResult)
	} else {
		require.Empty(t, response.Result)
		require.Equal(t, -32000, response.Error.Code)
		e = response.Error.Data
		require.Equal(t, e.Message, response.Error.Message)
	}
	switch e.Code {
	case "invalid_argument":
		status = http.StatusBadRequest
	case "unauthorized":
		status = http.StatusUnauthorized
	case "forbidden":
		status = http.StatusForbidden
	case "not_found":
		status = http.StatusNotFound
	case "conflict", "failed_precondition", "unsupported", "stale_binding":
		status = http.StatusConflict
	case "unavailable":
		status = http.StatusServiceUnavailable
	default:
		t.Fatalf("unknown MCP domain error: %s", body)
	}
	failure, err := json.Marshal(map[string]model.Error{"error": e})
	require.NoError(t, err)
	return status, failure
}
