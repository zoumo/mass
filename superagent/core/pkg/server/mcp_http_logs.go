package server

import (
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

const maxMCPLogIdentifier = 128

type mcpRequestLogger struct {
	logger          *slog.Logger
	requestID       string
	remoteAddr      string
	protocolVersion string
	contentLength   int64
	traceID         string
	start           time.Time
	outcome         string
	reason          string
}

func newMCPRequestLogger(s *Server, r *http.Request, serverName string) *mcpRequestLogger {
	return &mcpRequestLogger{
		logger:          s.httpLog().With("mcpServer", serverName),
		requestID:       requestIDFromContext(r.Context()),
		remoteAddr:      r.RemoteAddr,
		protocolVersion: boundedLogString(r.Header.Get(mcppkg.ProtocolVersionHeader), maxMCPLogIdentifier),
		contentLength:   r.ContentLength,
		traceID:         requestTraceIDFromContext(r.Context()),
		start:           time.Now(),
		outcome:         "completed",
	}
}

func (l *mcpRequestLogger) log(phase string, args ...any) {
	args = append([]any{"phase", phase, "requestId", l.requestID}, args...)
	l.logger.Info("Core MCP request", args...)
}

func (l *mcpRequestLogger) received() {
	l.log("received",
		"remoteAddr", l.remoteAddr,
		"protocolVersion", l.protocolVersion,
		"contentLength", l.contentLength,
		"traceId", l.traceID,
	)
}

func (l *mcpRequestLogger) authenticated(binding sessionpkg.SessionBinding) {
	l.log("authenticated", append(mcpBindingLogArgs(binding), "authMs", time.Since(l.start).Milliseconds())...)
}

func (l *mcpRequestLogger) decoded(request mcppkg.Request, tool string, bodyBytes int, bodyMs int64) {
	args := []any{"rpcMethod", request.Method, "bodyBytes", bodyBytes, "bodyMs", bodyMs}
	if id := mcpJSONRPCID(request.ID); id != "" {
		args = append(args, "jsonrpcId", id)
	}
	if tool != "" {
		args = append(args, "tool", tool)
	}
	l.log("decoded", args...)
}

func (l *mcpRequestLogger) toolFinished(start time.Time, err error) {
	outcome := mcpOutcome(err)
	l.outcome = outcome
	args := []any{"outcome", outcome, "toolMs", time.Since(start).Milliseconds()}
	if err != nil {
		args = append(args, "errorCode", outcome)
	}
	l.log("tool_finished", args...)
}

func (l *mcpRequestLogger) responseReady(status int) {
	l.log("response_ready", "status", status, "totalMs", time.Since(l.start).Milliseconds())
}

func (l *mcpRequestLogger) responseWritten(status int) {
	l.log("response_written", "status", status, "totalMs", time.Since(l.start).Milliseconds())
}

func (l *mcpRequestLogger) finished(status int) {
	if status == 0 {
		status = http.StatusOK
	}
	args := []any{"status", status, "outcome", l.outcome, "totalMs", time.Since(l.start).Milliseconds()}
	if l.reason != "" {
		args = append(args, "reason", l.reason)
	}
	l.log("finished", args...)
}

func (l *mcpRequestLogger) rejected(outcome, reason string) {
	l.outcome = outcome
	l.reason = reason
}

func mcpBindingLogArgs(binding sessionpkg.SessionBinding) []any {
	args := []any{
		"role", binding.Role,
		"sessionBindingId", binding.ID,
		"ownerId", binding.OwnerID,
		"generation", binding.Generation,
		"issueId", binding.IssueID,
		"ticketId", binding.TicketID,
		"state", binding.State,
	}
	return args
}

func mcpJSONRPCID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return ""
	}
	var id string
	switch typed := value.(type) {
	case string:
		id = typed
	case json.Number:
		id = typed.String()
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		id = string(encoded)
	}
	return boundedLogString(id, maxMCPLogIdentifier)
}

func mcpRequestToolName(request mcppkg.Request) string {
	if request.Method != "tools/call" {
		return ""
	}
	return boundedLogString(mcppkg.ToolName(request.Params), maxMCPLogIdentifier)
}

type mcpResponseStatusWriter struct {
	http.ResponseWriter
	status int
}

var _ http.ResponseWriter = (*mcpResponseStatusWriter)(nil)

func (w *mcpResponseStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *mcpResponseStatusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mcpResponseStatusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *mcpResponseStatusWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
