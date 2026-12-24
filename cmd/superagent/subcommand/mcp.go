package subcommand

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/httpaddress"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	mcpBridgeVersion            = "v1"
	mcpBridgeLegacyProtocol     = "2025-06-18"
	mcpBridgeRequestTimeout     = 60 * time.Second
	mcpBridgeMaxTokenFileBytes  = 64 << 10
	mcpBridgeMaxConfigFileBytes = 64 << 10
	mcpBridgeMaxLineBytes       = corehttp.MaxRequestBytes
	claudeCodeSessionEnvVar     = "CLAUDE_CODE_SESSION_ID"
)

var mcpBridgeSupportedVersions = map[string]bool{
	mcppkg.ModernProtocolVersion: true,
	"2025-11-25":                 true,
	"2025-06-18":                 true,
	"2025-03-26":                 true,
	"2024-11-05":                 true,
}

func newMCP() *cobra.Command {
	var bridgeFile string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve the global Superagent Code Mode MCP bridge over stdio",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := validateBridgeFilePath(bridgeFile)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			bridge := newMCPBridge(path, os.Getenv(claudeCodeSessionEnvVar))
			return bridge.serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&bridgeFile, "bridge-file", "", "Path to the dynamic Core mcp-bridge.json discovery file")
	_ = cmd.MarkFlagRequired("bridge-file")
	return cmd
}

func validateBridgeFilePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &model.Error{Code: "invalid_argument", Message: "bridge-file is required"}
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", &model.Error{Code: "invalid_argument", Message: "bridge-file must not contain NUL bytes"}
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", &model.Error{Code: "invalid_argument", Message: "bridge-file path cannot be resolved"}
	}
	return abs, nil
}

type mcpBridge struct {
	bridgeFile      string
	claudeSessionID string
	client          *http.Client
}

func newMCPBridge(bridgeFile, claudeSessionID string) *mcpBridge {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return &mcpBridge{
		bridgeFile:      bridgeFile,
		claudeSessionID: strings.TrimSpace(claudeSessionID),
		client: &http.Client{
			Timeout:   mcpBridgeRequestTimeout,
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

type mcpBridgeTarget struct {
	endpoint string
	token    string
}

type mcpWireResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpc2.Error     `json:"error,omitempty"`
}

type readLineResult struct {
	line     []byte
	tooLarge bool
	err      error
}

func (b *mcpBridge) serve(ctx context.Context, in io.Reader, out io.Writer) error {
	done := make(chan struct{})
	defer close(done)
	lines := make(chan readLineResult)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(in)
		for {
			line, tooLarge, err := readJSONRPCLine(reader, mcpBridgeMaxLineBytes)
			select {
			case lines <- readLineResult{line: line, tooLarge: tooLarge, err: err}:
			case <-ctx.Done():
				return
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		select {
		case <-ctx.Done():
			return nil
		case res, ok := <-lines:
			if !ok {
				return nil
			}
			if res.tooLarge {
				if writeErr := writeJSONRPCFrame(out, mcpWireResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &rpc2.Error{Code: rpc2.CodeInvalidRequest, Message: "Request frame exceeds maximum size"},
				}); writeErr != nil {
					return writeErr
				}
				continue
			}
			if len(bytes.TrimSpace(res.line)) > 0 {
				resp := b.handleLine(ctx, res.line)
				if resp != nil {
					if writeErr := writeJSONRPCFrame(out, *resp); writeErr != nil {
						return writeErr
					}
				}
			}
			if res.err != nil {
				if errors.Is(res.err, io.EOF) {
					return nil
				}
				return res.err
			}
		}
	}
}

func readJSONRPCLine(r *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > maxBytes {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice('\n')
			}
			return nil, true, nil
		}
		buf = append(buf, chunk...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf, false, err
		}
	}
}

func writeJSONRPCFrame(w io.Writer, frame mcpWireResponse) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

func (b *mcpBridge) handleLine(ctx context.Context, line []byte) *mcpWireResponse {
	var req mcppkg.Request
	if err := json.Unmarshal(line, &req); err != nil {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpc2.Error{Code: rpc2.CodeParseError, Message: "Parse error"},
		}
	}
	if !mcppkg.Valid(req) {
		id := json.RawMessage("null")
		if len(req.ID) > 0 && validResponseID(req.ID) {
			id = req.ID
		}
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpc2.Error{Code: rpc2.CodeInvalidRequest, Message: "Invalid Request"},
		}
	}
	// Notifications carry no id and must never receive a response frame.
	if len(req.ID) == 0 {
		return nil
	}

	switch req.Method {
	case "server/discover":
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: bridgePrivateResult(map[string]any{
				"supportedVersions": []string{mcppkg.ModernProtocolVersion},
				"capabilities":      mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
			}),
		}
	case "initialize":
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  bridgeInitializeResult(req.Params),
		}
	case "tools/list":
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: bridgePrivateResult(map[string]any{
				"tools": mcppkg.CodeModeTools(),
			}),
		}
	case "resources/list":
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"resources": []any{}},
		}
	case "resources/templates/list":
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"resourceTemplates": []any{}},
		}
	case "ping":
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}
	case "tools/call":
		return b.handleToolsCall(ctx, req)
	default:
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"},
		}
	}
}

func validResponseID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	first := trimmed[0]
	if first == '"' {
		return json.Valid(trimmed)
	}
	return (first == '-' || (first >= '0' && first <= '9')) && !bytes.ContainsAny(trimmed, ".eE") && json.Valid(trimmed)
}

func bridgeServerInfo() mcp.Implementation {
	return mcp.Implementation{Name: mcppkg.BridgeServerName, Version: mcpBridgeVersion}
}

func bridgeCompleteResult(fields map[string]any) map[string]any {
	fields["resultType"] = "complete"
	fields["_meta"] = map[string]any{
		mcp.MetaKeyServerInfo: bridgeServerInfo(),
	}
	return fields
}

func bridgePrivateResult(fields map[string]any) map[string]any {
	fields["ttlMs"] = 0
	fields["cacheScope"] = "private"
	return bridgeCompleteResult(fields)
}

func bridgeInitializeResult(params *json.RawMessage) map[string]any {
	version := mcpBridgeLegacyProtocol
	if params != nil && len(bytes.TrimSpace(*params)) > 0 {
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(*params, &p) == nil && mcpBridgeSupportedVersions[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		"serverInfo":      bridgeServerInfo(),
	}
}

func bridgeToolErrorResult(problem *model.Error, secret string) map[string]any {
	safe := *problem
	if secret != "" {
		safe.Message = strings.ReplaceAll(safe.Message, secret, "[redacted]")
	}
	raw, err := json.Marshal(map[string]*model.Error{"error": &safe})
	if err != nil {
		raw = []byte(`{"error":{"code":"internal","message":"MCP bridge error could not be encoded"}}`)
	}
	return bridgeCompleteResult(map[string]any{
		"content":           []*mcp.TextContent{{Text: string(raw)}},
		"structuredContent": json.RawMessage(raw),
		"isError":           true,
	})
}

type preparedToolCall struct {
	name   string
	params json.RawMessage
}

func (b *mcpBridge) prepareToolCall(rawParams *json.RawMessage) (preparedToolCall, error) {
	var p struct {
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments,omitempty"`
		Meta      map[string]json.RawMessage `json:"_meta,omitempty"`
	}
	if rawParams == nil || jsonv2.Unmarshal(*rawParams, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.Name == "" {
		return preparedToolCall{}, mcppkg.InvalidParams()
	}
	meta := make(map[string]json.RawMessage, len(p.Meta)+3)
	maps.Copy(meta, p.Meta)
	if !hasAnySessionMetaKey(meta) && b.claudeSessionID != "" {
		encoded, err := json.Marshal(b.claudeSessionID)
		if err != nil {
			return preparedToolCall{}, mcppkg.InvalidParams()
		}
		meta[mcppkg.ClaudeSessionMetaKey] = encoded
	}
	versionJSON, err := json.Marshal(mcppkg.ModernProtocolVersion)
	if err != nil {
		return preparedToolCall{}, mcppkg.InvalidParams()
	}
	meta[mcp.MetaKeyProtocolVersion] = versionJSON
	if !isJSONObject(meta[mcp.MetaKeyClientCapabilities]) {
		meta[mcp.MetaKeyClientCapabilities] = json.RawMessage(`{}`)
	}

	forward := struct {
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments,omitempty"`
		Meta      map[string]json.RawMessage `json:"_meta"`
	}{
		Name:      p.Name,
		Arguments: ensureReplyIssueOperationID(p.Name, p.Arguments),
		Meta:      meta,
	}
	encoded, err := json.Marshal(forward)
	if err != nil {
		return preparedToolCall{}, mcppkg.InvalidParams()
	}
	return preparedToolCall{name: p.Name, params: encoded}, nil
}

func ensureReplyIssueOperationID(toolName string, rawArgs json.RawMessage) json.RawMessage {
	if toolName != mcppkg.CodeModeToolExecute {
		return rawArgs
	}
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rawArgs
	}
	var execArgs map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &execArgs); err != nil || execArgs == nil {
		return rawArgs
	}
	var targetTool string
	if rawTool, ok := execArgs["tool"]; !ok || json.Unmarshal(rawTool, &targetTool) != nil || targetTool != "reply_issue" {
		return rawArgs
	}
	rawNested, ok := execArgs["arguments"]
	if !ok {
		return rawArgs
	}
	nestedTrimmed := bytes.TrimSpace(rawNested)
	if len(nestedTrimmed) == 0 || nestedTrimmed[0] != '{' {
		return rawArgs
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(nestedTrimmed, &nested); err != nil || nested == nil {
		return rawArgs
	}
	if rawOpID, hasOpID := nested["operationId"]; hasOpID {
		var opID string
		if err := json.Unmarshal(rawOpID, &opID); err != nil || opID != "" {
			return rawArgs
		}
	}
	encodedOpID, err := json.Marshal(model.NewID("reply"))
	if err != nil {
		return rawArgs
	}
	nested["operationId"] = encodedOpID
	updatedNested, err := json.Marshal(nested)
	if err != nil {
		return rawArgs
	}
	execArgs["arguments"] = updatedNested
	updatedExecArgs, err := json.Marshal(execArgs)
	if err != nil {
		return rawArgs
	}
	return updatedExecArgs
}

func hasAnySessionMetaKey(meta map[string]json.RawMessage) bool {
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
			// Preserve invalid non-string session identity so Core rejects it instead of masking it.
			return true
		}
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal(trimmed, &obj) == nil && obj != nil
}

func encodeMCPNameHeader(name string) string {
	if strings.HasPrefix(name, "=?base64?") && strings.HasSuffix(name, "?=") {
		return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
	}
	for _, char := range name {
		if char != '\t' && (char < ' ' || char > '~') {
			return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
		}
	}
	return name
}

func (b *mcpBridge) handleToolsCall(ctx context.Context, req mcppkg.Request) *mcpWireResponse {
	call, err := b.prepareToolCall(req.Params)
	if err != nil {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   mcppkg.RPCError(err),
		}
	}
	body, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      req.ID,
		Method:  "tools/call",
		Params:  call.params,
	})
	if err != nil {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  bridgeToolErrorResult(model.Problem("invalid_argument", "cannot encode MCP request"), ""),
		}
	}

	target, err := b.loadTarget()
	if err != nil {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  bridgeToolErrorResult(asModelProblem(err, "unavailable", "MCP bridge configuration is unavailable"), ""),
		}
	}

	resp, err := b.doCoreRequest(ctx, target, call.name, body)
	if err != nil && ctx.Err() == nil {
		// Core may have restarted on a new port or rotated its token; reload once and retry only if target changed.
		if refreshed, loadErr := b.loadTarget(); loadErr == nil && refreshed != target {
			target = refreshed
			resp, err = b.doCoreRequest(ctx, target, call.name, body)
		}
	} else if err == nil && resp.StatusCode == http.StatusUnauthorized && ctx.Err() == nil {
		// Token may have rotated in place on the same port; reload once and retry only if target changed.
		if refreshed, loadErr := b.loadTarget(); loadErr == nil && refreshed != target {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			target = refreshed
			resp, err = b.doCoreRequest(ctx, target, call.name, body)
		}
	}
	if err != nil {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  bridgeToolErrorResult(&model.Error{Code: "unavailable", Message: "Superagent Core is unreachable", Retryable: true}, target.token),
		}
	}
	defer func() { _ = resp.Body.Close() }()

	return b.decodeCoreResponse(req.ID, resp, target.token)
}

func (b *mcpBridge) loadTarget() (mcpBridgeTarget, error) {
	cfgBytes, err := readPrivateRegularFile(b.bridgeFile, mcpBridgeMaxConfigFileBytes, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge file is missing")
		}
		return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge file cannot be read")
	}
	var cfg mcppkg.BridgeConfig
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge file is invalid JSON")
	}
	origin, err := httpaddress.ParseOrigin(strings.TrimSpace(cfg.CoreURL))
	if err != nil {
		return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge coreURL is invalid")
	}
	tokenPath := strings.TrimSpace(cfg.TokenFile)
	if tokenPath == "" || strings.ContainsRune(tokenPath, 0) {
		return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge tokenFile is missing")
	}
	tokenBytes, err := readPrivateRegularFile(tokenPath, mcpBridgeMaxTokenFileBytes, true)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge token file is missing")
		}
		return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge token file must be a readable private regular file")
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return mcpBridgeTarget{}, model.Problem("unavailable", "MCP bridge token is empty or invalid")
	}
	return mcpBridgeTarget{
		endpoint: strings.TrimRight(origin.String(), "/") + mcppkg.CodeModePath,
		token:    token,
	}, nil
}

func readPrivateRegularFile(path string, maxBytes int64, requirePrivate bool) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if requirePrivate && info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("file permissions are too open")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

func (b *mcpBridge) doCoreRequest(ctx context.Context, target mcpBridgeTarget, toolName string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+target.token)
	req.Header.Set(mcppkg.ProtocolVersionHeader, mcppkg.ModernProtocolVersion)
	req.Header.Set(mcppkg.MethodHeader, "tools/call")
	req.Header.Set(mcppkg.NameHeader, encodeMCPNameHeader(toolName))
	return b.client.Do(req)
}

func (b *mcpBridge) decodeCoreResponse(id json.RawMessage, resp *http.Response, secret string) *mcpWireResponse {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, corehttp.MaxRequestBytes+1))
	if err != nil || int64(len(raw)) > corehttp.MaxRequestBytes {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  bridgeToolErrorResult(&model.Error{Code: "unavailable", Message: "Core response could not be read", Retryable: true}, secret),
		}
	}
	if resp.StatusCode != http.StatusOK {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  bridgeToolErrorResult(httpProblem(resp.StatusCode, raw), secret),
		}
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "" && mediaType != "application/json" {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  bridgeToolErrorResult(&model.Error{Code: "unavailable", Message: "Core returned an unexpected content type", Retryable: true}, secret),
		}
	}
	var rpcResp struct {
		JSONRPC string          `json:"jsonrpc"`
		Result  json.RawMessage `json:"result"`
		Error   *rpc2.Error     `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  bridgeToolErrorResult(&model.Error{Code: "unavailable", Message: "Core returned an invalid MCP response", Retryable: true}, secret),
		}
	}
	if rpcResp.Error != nil {
		if secret != "" {
			rpcResp.Error.Message = strings.ReplaceAll(rpcResp.Error.Message, secret, "[redacted]")
		}
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   rpcResp.Error,
		}
	}
	if len(bytes.TrimSpace(rpcResp.Result)) == 0 {
		return &mcpWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  bridgeToolErrorResult(&model.Error{Code: "unavailable", Message: "Core returned an empty MCP response", Retryable: true}, secret),
		}
	}
	return &mcpWireResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  rpcResp.Result,
	}
}

func httpProblem(status int, body []byte) *model.Error {
	var problemBody struct {
		Error model.Error `json:"error"`
	}
	if json.Unmarshal(body, &problemBody) == nil && problemBody.Error.Code != "" {
		if problemBody.Error.Message == "" {
			problemBody.Error.Message = http.StatusText(status)
		}
		return &problemBody.Error
	}
	var rpcErrBody struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &rpcErrBody) == nil && rpcErrBody.Error.Code != 0 && rpcErrBody.Error.Message != "" {
		code := "unavailable"
		if status == http.StatusBadRequest {
			code = "invalid_argument"
		}
		return &model.Error{Code: code, Message: rpcErrBody.Error.Message, Retryable: status >= 500}
	}
	switch status {
	case http.StatusUnauthorized:
		return &model.Error{Code: "unauthorized", Message: "MCP bridge authentication failed"}
	case http.StatusForbidden:
		return &model.Error{Code: "forbidden", Message: "MCP bridge request was forbidden"}
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return &model.Error{Code: "unavailable", Message: "Superagent Core is unavailable", Retryable: true}
	default:
		return &model.Error{Code: "unavailable", Message: http.StatusText(status), Retryable: status >= 500}
	}
}

func asModelProblem(err error, fallbackCode, fallbackMessage string) *model.Error {
	if problem, ok := errors.AsType[*model.Error](err); ok {
		return problem
	}
	return model.Problem(fallbackCode, fallbackMessage)
}
