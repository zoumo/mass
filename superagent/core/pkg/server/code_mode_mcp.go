package server

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

var codeModeMCPEndpoint = roleMCP{
	name:  mcppkg.BridgeServerName,
	path:  mcppkg.CodeModePath,
	tools: mcppkg.CodeModeTools(),
}

func (s *Server) authenticateMCPBridge(r *http.Request) error {
	bearer := r.Header.Values("Authorization")
	if len(bearer) != 1 {
		return model.Problem("unauthorized", "valid MCP bridge credential is required")
	}
	token, ok := strings.CutPrefix(bearer[0], "Bearer ")
	if !ok || !s.credentials.acceptsMCPBridgeToken(token) {
		return model.Problem("unauthorized", "valid MCP bridge credential is required")
	}
	return nil
}

// serveCodeModeMCP serves POST /apis/mcp/code-mode regardless of features.codeModeCoreTools
// so in-flight sessions remain able to complete after disabling the feature flag.
func (s *Server) serveCodeModeMCP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Connection", "close")
	w.Header().Set("Cache-Control", "no-store")

	start := time.Now()
	lifecycle := newMCPRequestLogger(s, r, codeModeMCPEndpoint.name)
	responseWriter := &mcpResponseStatusWriter{ResponseWriter: w}
	w = responseWriter
	defer func() { lifecycle.finished(responseWriter.statusCode()) }()
	lifecycle.received()

	var parent trace.SpanContext
	var observed *telemetryResponse
	observe := func(ctx context.Context) context.Context {
		if s.store.telemetry.enabled {
			observed, r = s.store.telemetry.startHTTPWithParent(w, r.WithContext(ctx), start, parent)
			w = observed
			return r.Context()
		}
		return ctx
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
		observe(r.Context())
		w.Header().Set("Allow", http.MethodPost)
		sendStatus(http.StatusMethodNotAllowed)
		return
	}
	if err := s.authenticateMCPBridge(r); err != nil {
		lifecycle.rejected(mcpOutcome(err), "authentication_failed")
		observe(r.Context())
		fail(err)
		return
	}
	bodyStart := time.Now()
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		lifecycle.rejected("invalid_argument", "unsupported_media_type")
		observe(r.Context())
		sendStatus(http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(httpMaxBytesReader(w, r.Body, mcpMaxRequestBytes))
	if err != nil {
		lifecycle.rejected("invalid_argument", "body_read_failed")
		observe(r.Context())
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
		observe(r.Context())
		send(http.StatusBadRequest, mcpHTTPResponse{JSONRPC: "2.0", Error: parseError})
		return
	}
	lifecycle.decoded(request, codeModeLogToolName(request), len(body), time.Since(bodyStart).Milliseconds())
	if rejection := mcppkg.AdmitModernMCPRequest(r.Header, request); rejection != nil {
		lifecycle.rejected("invalid_argument", mcpAdmissionReason(rejection.RPCError))
		observe(r.Context())
		send(rejection.StatusCode, mcpHTTPResponse{JSONRPC: "2.0", ID: request.ID, Error: rejection.RPCError})
		return
	}

	var result any
	if request.Method == "tools/call" {
		toolStart := time.Now()
		var toolResultErr error
		result, parent, toolResultErr, err = s.handleCodeModeToolCall(r.Context(), start, request.Params, lifecycle, observe)
		lifecycle.toolFinished(toolStart, toolResultErr)
	} else {
		observe(r.Context())
		result, err = codeModeMCPEndpoint.discoveryRequest(request)
	}

	response := mcpHTTPResponse{JSONRPC: "2.0", ID: request.ID}
	status := http.StatusOK
	if err != nil {
		response.Error = mcppkg.RPCError(err)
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

func (endpoint roleMCP) discoveryRequest(request mcppkg.Request) (any, error) {
	switch request.Method {
	case "server/discover":
		if decodeStrict(*request.Params, &mcp.DiscoverParams{}) != nil {
			return nil, mcppkg.InvalidParams()
		}
		return endpoint.mcpPrivateResult(map[string]any{
			"supportedVersions": []string{mcppkg.ModernProtocolVersion},
			"capabilities":      mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		}, nil), nil
	case "tools/list":
		var p mcp.ListToolsParams
		if decodeStrict(*request.Params, &p) != nil || p.Cursor != "" {
			return nil, mcppkg.InvalidParams()
		}
		return endpoint.mcpPrivateResult(map[string]any{"tools": endpoint.tools}, nil), nil
	default:
		return nil, &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"}
	}
}

type codeModeCallParams struct {
	name      string
	arguments json.RawMessage
	meta      map[string]json.RawMessage
}

func decodeCodeModeCallParams(params *json.RawMessage) (codeModeCallParams, error) {
	var p struct {
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments"`
		Meta      map[string]json.RawMessage `json:"_meta,omitempty"`
	}
	if params == nil || jsonv2.Unmarshal(*params, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.Name == "" {
		return codeModeCallParams{}, mcppkg.InvalidParams()
	}
	args := bytes.TrimSpace(p.Arguments)
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	} else if args[0] != '{' {
		return codeModeCallParams{}, mcppkg.InvalidParams()
	}
	return codeModeCallParams{
		name:      p.Name,
		arguments: args,
		meta:      p.Meta,
	}, nil
}

func extractCodeModeSessionID(meta map[string]json.RawMessage) (string, error) {
	var resolved, resolvedKey string
	for _, key := range mcppkg.SessionMetaKeys() {
		raw, ok := meta[key]
		if !ok {
			continue
		}
		trimmed := bytes.TrimSpace(raw)
		if bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var value string
		if err := json.Unmarshal(trimmed, &value); err != nil {
			return "", model.Problem("invalid_argument", key+" metadata must be a string")
		}
		if strings.ContainsRune(value, 0) {
			return "", model.Problem("invalid_argument", key+" metadata contains NUL byte")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if resolved == "" {
			resolved = value
			resolvedKey = key
		} else if value != resolved {
			return "", model.Problem("invalid_argument", "conflicting session identity metadata: "+resolvedKey+" and "+key)
		}
	}
	return resolved, nil
}

func (s *Store) lookupActiveBindingsBySessionID(ctx context.Context, sessionID string) ([]sessionpkg.SessionBinding, error) {
	rows, err := s.entClient().SessionBinding.Query().
		Where(sessionbinding.SessionIDEQ(sessionID), sessionbinding.RetiredAtIsNil()).
		Select(sessionbinding.FieldBody, sessionbinding.FieldBusinessID, sessionbinding.FieldRole, sessionbinding.FieldOwnerID, sessionbinding.FieldState).
		All(ctx)
	if err != nil {
		return nil, storageError()
	}
	bindings := make([]sessionpkg.SessionBinding, 0, len(rows))
	for _, row := range rows {
		b, err := decodeEntityJSON[sessionpkg.SessionBinding](row.Body, nil)
		if err != nil {
			return nil, err
		}
		if b.ID != row.BusinessID || b.Role != row.Role || b.OwnerID != row.OwnerID || b.State != row.State {
			return nil, model.Problem("stale_binding", "SessionBinding identity or state is inconsistent")
		}
		bindings = append(bindings, b)
	}
	return bindings, nil
}

func (s *Server) handleCodeModeToolCall(
	ctx context.Context,
	start time.Time,
	rawParams *json.RawMessage,
	lifecycle *mcpRequestLogger,
	observe func(context.Context) context.Context,
) (any, trace.SpanContext, error, error) {
	var parent trace.SpanContext
	call, protocolErr := decodeCodeModeCallParams(rawParams)
	if protocolErr != nil {
		observe(ctx)
		return nil, parent, protocolErr, protocolErr
	}
	switch call.name {
	case mcppkg.CodeModeToolSearch, mcppkg.CodeModeToolDescribe, mcppkg.CodeModeToolExecute:
	default:
		observe(ctx)
		err := model.Problem("forbidden", "unknown Code Mode tool")
		return nil, parent, err, err
	}

	sessionID, identityErr := extractCodeModeSessionID(call.meta)
	if identityErr != nil {
		observe(ctx)
		res, err := codeModeMCPEndpoint.makeMCPToolResult(nil, identityErr)
		return res, parent, errors.Join(identityErr, err), err
	}

	if call.name == mcppkg.CodeModeToolSearch {
		ctx = observe(ctx)
		return s.handleCodeModeSearch(ctx, sessionID, call.arguments, lifecycle)
	}
	if call.name == mcppkg.CodeModeToolDescribe {
		ctx = observe(ctx)
		return s.handleCodeModeDescribe(ctx, sessionID, call.arguments, lifecycle)
	}
	return s.handleCodeModeExecute(ctx, start, sessionID, call.arguments, lifecycle, &parent, observe)
}

func (s *Server) resolveCodeModeBinding(ctx context.Context, sessionID string, lifecycle *mcpRequestLogger) (sessionpkg.SessionBinding, bool, error) {
	var zero sessionpkg.SessionBinding
	if sessionID == "" {
		return zero, false, nil
	}
	bindings, err := s.store.lookupActiveBindingsBySessionID(ctx, sessionID)
	if err != nil {
		return zero, false, err
	}
	switch len(bindings) {
	case 0:
		return zero, false, nil
	case 1:
		b := bindings[0]
		lifecycle.authenticated(b)
		if b.State != "ready" {
			return b, true, model.Problem("stale_binding", "binding is not ready")
		}
		return b, true, nil
	default:
		return zero, false, model.Problem("failed_precondition", "multiple active SessionBindings match caller session identity")
	}
}

func (s *Server) handleCodeModeSearch(ctx context.Context, sessionID string, rawArgs json.RawMessage, lifecycle *mcpRequestLogger) (any, trace.SpanContext, error, error) {
	var parent trace.SpanContext
	var args struct {
		Keyword string `json:"keyword"`
	}
	if err := decodeStrict(rawArgs, &args); err != nil {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	if sessionID == "" {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(map[string]any{
			"bound":   false,
			"tools":   []mcppkg.CodeModeToolSummary{},
			"message": "Caller session identity is not available.",
		}, nil)
		return res, parent, resErr, resErr
	}
	binding, bound, err := s.resolveCodeModeBinding(ctx, sessionID, lifecycle)
	if err != nil {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	if !bound {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(map[string]any{
			"bound":   false,
			"tools":   []mcppkg.CodeModeToolSummary{},
			"message": "This session is not bound to a Superagent role.",
		}, nil)
		return res, parent, resErr, resErr
	}
	if err := s.checkRoleSession(ctx, binding); err != nil {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	res, resErr := codeModeMCPEndpoint.makeMCPToolResult(map[string]any{
		"bound": true,
		"role":  binding.Role,
		"tools": mcppkg.SearchRoleTools(binding.Role, args.Keyword),
	}, nil)
	return res, parent, resErr, resErr
}

func (s *Server) handleCodeModeDescribe(ctx context.Context, sessionID string, rawArgs json.RawMessage, lifecycle *mcpRequestLogger) (any, trace.SpanContext, error, error) {
	var parent trace.SpanContext
	var args struct {
		Tools []string `json:"tools"`
	}
	if err := decodeStrict(rawArgs, &args); err != nil {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	if len(args.Tools) == 0 {
		err := model.Problem("invalid_argument", "tools must be a non-empty array")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	seen := make(map[string]bool, len(args.Tools))
	for _, name := range args.Tools {
		if name == "" || strings.TrimSpace(name) != name || strings.ContainsRune(name, 0) {
			err := model.Problem("invalid_argument", "tools must contain non-empty tool names")
			res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
			return res, parent, errors.Join(err, resErr), resErr
		}
		if seen[name] {
			err := model.Problem("invalid_argument", "tools must contain unique tool names")
			res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
			return res, parent, errors.Join(err, resErr), resErr
		}
		seen[name] = true
	}
	if sessionID == "" {
		err := model.Problem("failed_precondition", "caller session identity is not available")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	binding, bound, err := s.resolveCodeModeBinding(ctx, sessionID, lifecycle)
	if err != nil {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	if !bound {
		err := model.Problem("failed_precondition", "session is not bound to a Superagent role")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	if err := s.checkRoleSession(ctx, binding); err != nil {
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	described, ok := mcppkg.DescribeRoleTools(binding.Role, args.Tools)
	if !ok {
		err := model.Problem("forbidden", "tool is outside current role capability")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, parent, errors.Join(err, resErr), resErr
	}
	res, resErr := codeModeMCPEndpoint.makeMCPToolResult(map[string]any{
		"tools": described,
	}, nil)
	return res, parent, resErr, resErr
}

func (s *Server) handleCodeModeExecute(
	ctx context.Context,
	start time.Time,
	sessionID string,
	rawArgs json.RawMessage,
	lifecycle *mcpRequestLogger,
	parent *trace.SpanContext,
	observe func(context.Context) context.Context,
) (any, trace.SpanContext, error, error) {
	var args struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := decodeStrict(rawArgs, &args); err != nil {
		observe(ctx)
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, *parent, errors.Join(err, resErr), resErr
	}
	if args.Tool == "" || strings.TrimSpace(args.Tool) != args.Tool || strings.ContainsRune(args.Tool, 0) {
		observe(ctx)
		err := model.Problem("invalid_argument", "tool must be a non-empty string")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, *parent, errors.Join(err, resErr), resErr
	}
	toolArgs := bytes.TrimSpace(args.Arguments)
	if len(toolArgs) == 0 {
		toolArgs = json.RawMessage(`{}`)
	} else if toolArgs[0] != '{' {
		observe(ctx)
		err := model.Problem("invalid_argument", "execute arguments must be a JSON object")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, *parent, errors.Join(err, resErr), resErr
	}
	if sessionID == "" {
		observe(ctx)
		err := model.Problem("failed_precondition", "caller session identity is not available")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, *parent, errors.Join(err, resErr), resErr
	}
	binding, bound, err := s.resolveCodeModeBinding(ctx, sessionID, lifecycle)
	if err != nil {
		observe(ctx)
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, *parent, errors.Join(err, resErr), resErr
	}
	if !bound {
		observe(ctx)
		err := model.Problem("failed_precondition", "session is not bound to a Superagent role")
		res, resErr := codeModeMCPEndpoint.makeMCPToolResult(nil, err)
		return res, *parent, errors.Join(err, resErr), resErr
	}

	metricName := "_unknown"
	if knownMCPTools[args.Tool] {
		metricName = args.Tool
	}
	usage := newMCPCallTelemetry(binding)
	var toolErr error
	allowed := slices.ContainsFunc(mcppkg.RoleTools(binding.Role), func(tool mcp.Tool) bool {
		return tool.Name == args.Tool
	})
	if !allowed {
		toolErr = model.Problem("forbidden", "tool is outside current role capability")
	} else if model.TraceRoleTool(args.Tool) {
		toolArgs, *parent, toolErr = s.store.roleTraceInput(context.WithValue(ctx, mcpCallTelemetryContextKey{}, usage), binding, toolArgs, args.Tool)
	}
	ctx = observe(ctx)
	var value any
	if toolErr == nil {
		value, toolErr = s.callRoleTool(context.WithValue(ctx, mcpCallTelemetryContextKey{}, usage), binding, args.Tool, toolArgs)
	}
	result, resErr := codeModeMCPEndpoint.makeMCPToolResult(value, toolErr)
	toolResultErr := errors.Join(toolErr, resErr)
	s.store.recordMCPTool(ctx, start, usage, metricName, toolResultErr)
	return result, *parent, toolResultErr, resErr
}

func codeModeLogToolName(request mcppkg.Request) string {
	if request.Method != "tools/call" || request.Params == nil {
		return ""
	}
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(*request.Params, &p) != nil {
		return ""
	}
	if p.Name == mcppkg.CodeModeToolExecute && len(p.Arguments) > 0 {
		var args struct {
			Tool string `json:"tool"`
		}
		if json.Unmarshal(p.Arguments, &args) == nil && args.Tool != "" {
			return boundedLogString(args.Tool, maxMCPLogIdentifier)
		}
	}
	return boundedLogString(p.Name, maxMCPLogIdentifier)
}
