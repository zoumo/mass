package core

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const mcpMaxRequestBytes = 1 << 20

type roleMCP struct {
	role, name, path, operationID string
	tools                         []mcp.Tool
}

var roleMCPs = [...]roleMCP{
	{role: "router", name: "superagent-router", path: "/apis/mcp/router", operationID: "callRouterMcp", tools: roleTools("router")},
	{role: "issue", name: "superagent-issue", path: "/apis/mcp/issue", operationID: "callIssueMcp", tools: roleTools("issue")},
	{role: "ticket", name: "superagent-ticket", path: "/apis/mcp/ticket", operationID: "callTicketMcp", tools: roleTools("ticket")},
}

func roleMCPFor(role string) (roleMCP, bool) {
	for _, endpoint := range roleMCPs {
		if endpoint.role == role {
			return endpoint, true
		}
	}
	return roleMCP{}, false
}

// The Core MCP endpoint uses stateless Streamable HTTP with JSON responses.
// Each request authenticates independently using the capability bearer token.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request, endpoint roleMCP) {
	// This stateless endpoint closes connections to avoid clients stalling tools/call on a reused idle connection.
	w.Header().Set("Connection", "close")
	w.Header().Set("Cache-Control", "no-store")

	start := time.Now()
	lifecycle := newMCPRequestLogger(s, r, endpoint.name)
	responseWriter := &mcpResponseStatusWriter{ResponseWriter: w}
	w = responseWriter
	defer func() { lifecycle.finished(responseWriter.statusCode()) }()
	lifecycle.received()

	var parent trace.SpanContext
	var binding sessionpkg.SessionBinding
	var observed *telemetryResponse
	observe := func() {
		if s.store.telemetry.enabled {
			observed, r = s.store.telemetry.startHTTPWithParent(w, r, start, parent)
			w = observed
		}
	}
	send := func(status int, value any) {
		lifecycle.responseReady(status)
		s.write(w, status, value)
		lifecycle.responseWritten(status)
	}
	sendStatus := func(status int) {
		lifecycle.responseReady(status)
		w.WriteHeader(status)
		lifecycle.responseWritten(status)
	}
	fail := func(err error) {
		status, body := coreFailure(err)
		send(status, body)
	}
	defer func() {
		if observed != nil {
			observed.finishRequest()
		}
	}()

	if r.Method != http.MethodPost {
		lifecycle.rejected("invalid_argument", "method_not_allowed")
		observe()
		w.Header().Set("Allow", http.MethodPost)
		sendStatus(http.StatusMethodNotAllowed)
		return
	}
	binding, err := s.store.authenticateRole(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		lifecycle.rejected(mcpOutcome(err), "authentication_failed")
		observe()
		fail(err)
		return
	}
	lifecycle.authenticated(binding)
	if endpoint.role == "" || binding.Role != endpoint.role {
		lifecycle.rejected("forbidden", "role_mismatch")
		observe()
		fail(model.Problem("forbidden", "binding role does not match MCP endpoint"))
		return
	}
	bodyStart := time.Now()
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		lifecycle.rejected("invalid_argument", "unsupported_media_type")
		observe()
		sendStatus(http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(httpMaxBytesReader(w, r.Body, mcpMaxRequestBytes))
	if err != nil {
		lifecycle.rejected("invalid_argument", "body_read_failed")
		observe()
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			lifecycle.reason = "body_too_large"
			sendStatus(http.StatusRequestEntityTooLarge)
		} else {
			fail(model.Problem("invalid_argument", "cannot read MCP request"))
		}
		return
	}
	request, parseError := decodeMCPHTTPRequest(body)
	if parseError != nil {
		reason := "invalid_request"
		if parseError.Code == rpc2.CodeParseError {
			reason = "invalid_json"
		}
		lifecycle.rejected("invalid_argument", reason)
		observe()
		send(http.StatusBadRequest, mcpHTTPResponse{JSONRPC: "2.0", Error: parseError})
		return
	}
	lifecycle.decoded(request, mcpRequestToolName(request), len(body), time.Since(bodyStart).Milliseconds())
	if rejection := admitModernMCPRequest(r.Header, request); rejection != nil {
		lifecycle.rejected("invalid_argument", mcpAdmissionReason(rejection.err))
		observe()
		send(rejection.status, mcpHTTPResponse{JSONRPC: "2.0", ID: request.ID, Error: rejection.err})
		return
	}

	var result any
	if request.Method == "tools/call" {
		toolStart := time.Now()
		call, protocolErr := endpoint.prepareMCPTool(request.Params, binding)
		usage := newMCPCallTelemetry(binding)
		var toolErr error
		if protocolErr == nil && model.TraceRoleTool(call.name) {
			call.arguments, parent, toolErr = s.store.roleTraceInput(context.WithValue(r.Context(), mcpCallTelemetryContextKey{}, usage), binding, call.arguments, call.name)
		}
		observe()
		err = protocolErr
		if err == nil {
			var value any
			if toolErr == nil {
				value, toolErr = s.callRoleTool(context.WithValue(r.Context(), mcpCallTelemetryContextKey{}, usage), binding, call.name, call.arguments)
			}
			result, err = endpoint.makeMCPToolResult(value, toolErr)
		}
		toolResultErr := errors.Join(toolErr, err)
		lifecycle.toolFinished(toolStart, toolResultErr)
		s.store.recordMCPTool(r.Context(), start, usage, call.metricName, toolResultErr)
	} else {
		observe()
		result, err = endpoint.mcpRequest(request, binding)
	}
	response := mcpHTTPResponse{JSONRPC: "2.0", ID: request.ID}
	status := http.StatusOK
	if err != nil {
		response.Error = mcpRPCError(err)
		if response.Error.Code == rpc2.CodeInvalidParams {
			status = http.StatusBadRequest
		}
		if request.Method != "tools/call" {
			lifecycle.outcome = mcpOutcome(err)
		}
	} else {
		response.Result = result
	}
	send(status, response)
}

func mcpAdmissionReason(err *rpc2.Error) string {
	switch err.Code {
	case mcp.CodeHeaderMismatch:
		return "header_mismatch"
	case mcp.CodeUnsupportedProtocolVersion:
		return "unsupported_protocol_version"
	case rpc2.CodeMethodNotFound:
		return "method_not_found"
	case rpc2.CodeInvalidRequest:
		return "notification_not_supported"
	default:
		return "invalid_metadata"
	}
}

// Retain the wire ID so signed numbers and their original precision round-trip.
type mcpHTTPRequest struct {
	JSONRPC string           `json:"jsonrpc"`
	Method  string           `json:"method"`
	Params  *json.RawMessage `json:"params,omitempty"`
	ID      json.RawMessage  `json:"id,omitempty"`
}

func decodeMCPHTTPRequest(body []byte) (mcpHTTPRequest, *rpc2.Error) {
	var request mcpHTTPRequest
	if !json.Valid(body) {
		return request, &rpc2.Error{Code: rpc2.CodeParseError, Message: "Parse error"}
	}
	if err := jsonv2.Unmarshal(body, &request, jsonv2.RejectUnknownMembers(true)); err != nil || !request.valid() {
		return request, &rpc2.Error{Code: rpc2.CodeInvalidRequest, Message: "Invalid Request"}
	}
	return request, nil
}

func (r mcpHTTPRequest) valid() bool {
	if r.JSONRPC != "2.0" || r.Method == "" {
		return false
	}
	if r.ID == nil {
		return true
	}
	first := r.ID[0]
	if first == '"' {
		return true
	}
	return (first == '-' || (first >= '0' && first <= '9')) && !bytes.ContainsAny(r.ID, ".eE")
}

type mcpHTTPResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpc2.Error     `json:"error,omitempty"`
}

func (endpoint roleMCP) mcpRequest(request mcpHTTPRequest, b sessionpkg.SessionBinding) (any, error) {
	// Native clients discover their MCP server while Create or Resume is still opening.
	if b.State != "ready" && b.State != "pending" {
		return nil, model.Problem("stale_binding", "binding is inactive")
	}
	switch request.Method {
	case "server/discover":
		if decodeStrict(*request.Params, &mcp.DiscoverParams{}) != nil {
			return nil, mcpInvalidParams()
		}
		return endpoint.mcpPrivateResult(map[string]any{
			"supportedVersions": []string{mcpModernProtocolVersion},
			"capabilities":      mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		}, map[string]any{mcpBindingMeta: mcpBindingIdentity(b)}), nil
	case "tools/list":
		var p mcp.ListToolsParams
		if decodeStrict(*request.Params, &p) != nil || p.Cursor != "" {
			return nil, mcpInvalidParams()
		}
		return endpoint.mcpPrivateResult(map[string]any{"tools": endpoint.tools}, nil), nil
	default:
		return nil, &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"}
	}
}

func (endpoint roleMCP) mcpPrivateResult(fields, meta map[string]any) map[string]any {
	fields["ttlMs"] = 0
	fields["cacheScope"] = "private"
	return endpoint.mcpCompleteResult(fields, meta)
}

func (endpoint roleMCP) mcpCompleteResult(fields, meta map[string]any) map[string]any {
	if meta == nil {
		meta = map[string]any{}
	}
	meta[mcp.MetaKeyServerInfo] = mcp.Implementation{Name: endpoint.name, Version: "v1"}
	fields["resultType"] = "complete"
	fields["_meta"] = meta
	return fields
}

var knownMCPTools = func() map[string]bool {
	names := map[string]bool{}
	for _, endpoint := range roleMCPs {
		for _, tool := range endpoint.tools {
			names[tool.Name] = true
		}
	}
	return names
}()

type mcpToolCall struct {
	name       string
	arguments  json.RawMessage
	metricName string
}

func (endpoint roleMCP) prepareMCPTool(params *json.RawMessage, b sessionpkg.SessionBinding) (mcpToolCall, error) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      json.RawMessage `json:"_meta,omitempty"`
	}
	call := mcpToolCall{metricName: "_unknown"}
	if params == nil || jsonv2.Unmarshal(*params, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.Name == "" {
		return call, mcpInvalidParams()
	}
	call.name = p.Name
	if knownMCPTools[p.Name] {
		call.metricName = p.Name
	}
	if !slices.ContainsFunc(endpoint.tools, func(tool mcp.Tool) bool { return tool.Name == p.Name }) {
		return call, model.Problem("forbidden", "tool is outside current role capability")
	}
	if b.State != "ready" {
		return call, model.Problem("stale_binding", "binding is not ready")
	}
	call.arguments = bytes.TrimSpace(p.Arguments)
	if len(call.arguments) == 0 {
		call.arguments = json.RawMessage(`{}`)
	} else if call.arguments[0] != '{' {
		return call, mcpInvalidParams()
	}
	return call, nil
}

func (endpoint roleMCP) makeMCPToolResult(value any, toolErr error) (any, error) {
	if toolErr != nil {
		var e *model.Error
		if !errors.As(toolErr, &e) {
			return nil, toolErr
		}
		value = map[string]*model.Error{"error": e}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return endpoint.mcpCompleteResult(map[string]any{
		"content":           []*mcp.TextContent{{Text: string(raw)}},
		"structuredContent": json.RawMessage(raw),
		"isError":           toolErr != nil,
	}, nil), nil
}
