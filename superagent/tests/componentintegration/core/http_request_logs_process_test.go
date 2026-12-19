package core_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

func TestHTTPAccessLogProcess(t *testing.T) {
	f := corefixture.New(t)
	p := f.Start()
	const (
		querySentinel    = "access-log-query-sentinel"
		authSentinel     = "access-log-auth-sentinel"
		cookieSentinel   = "access-log-cookie-sentinel"
		userAgent        = "access-log-process-test"
		validTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
		validTraceparent = "00-" + validTraceID + "-00f067aa0ba902b7-01"
	)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.Endpoint+"/readyz?probe="+querySentinel, http.NoBody)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+authSentinel)
	request.Header.Set("Cookie", "session="+cookieSentinel)
	request.Header.Set("Traceparent", validTraceparent)
	request.Header.Set("User-Agent", userAgent)
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))

	rejected, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.Endpoint+"/readyz", http.NoBody)
	require.NoError(t, err)
	rejected.Host = "foreign.example.test"
	rejectedResponse, err := (&http.Client{Timeout: 5 * time.Second}).Do(rejected)
	require.NoError(t, err)
	require.NoError(t, rejectedResponse.Body.Close())
	require.Equal(t, http.StatusForbidden, rejectedResponse.StatusCode)

	logs := processLogs(t, p)
	received := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["phase"] == "received" && entry["path"] == "/readyz" && entry["traceId"] == validTraceID
	})
	finished := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["phase"] == "finished" && entry["path"] == "/readyz" && logNumber(entry, "status") == http.StatusOK
	})
	requestID := logString(received, "requestId")
	require.Regexp(t, requestIDPattern, requestID)
	require.Equal(t, requestID, logString(finished, "requestId"))
	require.Equal(t, http.MethodGet, logString(received, "method"))
	require.Equal(t, "HTTP/1.1", logString(received, "protocol"))
	require.NotEmpty(t, logString(received, "remoteAddr"))
	require.Equal(t, userAgent, logString(received, "userAgent"))
	require.Equal(t, validTraceID, logString(received, "traceId"))
	require.Equal(t, http.MethodGet, logString(finished, "method"))
	require.Contains(t, logString(finished, "route"), "/readyz")
	require.Equal(t, len(body), int(logNumber(finished, "responseBytes")))
	require.GreaterOrEqual(t, logNumber(finished, "durationMs"), float64(0))
	require.Equal(t, "completed", logString(finished, "outcome"))
	require.Equal(t, false, finished["hijacked"])

	rejectedFinished := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["phase"] == "finished" && entry["path"] == "/readyz" && logNumber(entry, "status") == http.StatusForbidden
	})
	rejectedID := logString(rejectedFinished, "requestId")
	require.Regexp(t, requestIDPattern, rejectedID)
	require.NotEqual(t, requestID, rejectedID)
	rejectedReceived := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["phase"] == "received" && entry["requestId"] == rejectedID
	})
	require.Equal(t, rejectedID, logString(rejectedReceived, "requestId"))
	require.Equal(t, http.StatusForbidden, int(logNumber(rejectedFinished, "status")))

	stderr := p.Stderr.String()
	require.NotContains(t, stderr, querySentinel)
	require.NotContains(t, stderr, authSentinel)
	require.NotContains(t, stderr, cookieSentinel)
}

func TestMCPRequestLifecycleLogs(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	token := corefixture.RoleToken(t, f, router)
	const (
		jsonrpcID      = 424242
		bodySentinel   = "mcp-body-sentinel"
		unauthorizedID = "unauthorized-body-sentinel"
		cookieSentinel = "mcp-cookie-sentinel"
		traceID        = "5bf92f3577b34da6a3ce929d0e0e4736"
	)

	request, err := corefixture.NewMCPRequest(t.Context(), p.Endpoint, token, "tools/call", jsonrpcID, map[string]any{
		"name":      "list_issues",
		"arguments": map[string]any{"query": bodySentinel, "limit": 1},
	})
	require.NoError(t, err)
	request.Header.Set("Traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	request.Header.Set("Cookie", "session="+cookieSentinel)
	status, responseBody := corefixture.SendMCPRequest(t, request)
	require.Equal(t, http.StatusOK, status, string(responseBody))

	unauthorizedToken := strings.Repeat("x", 48)
	unauthorized, err := corefixture.NewMCPRequestAt(t.Context(), p.Endpoint+"/apis/mcp/router", unauthorizedToken, "tools/call", unauthorizedID, map[string]any{
		"name":      "list_issues",
		"arguments": map[string]any{"query": unauthorizedID},
	})
	require.NoError(t, err)
	unauthorized.Header.Set("Cookie", "session="+cookieSentinel)
	status, responseBody = corefixture.SendMCPRequest(t, unauthorized)
	require.Equal(t, http.StatusUnauthorized, status, string(responseBody))

	logs := processLogs(t, p)
	decoded := requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
		return entry["phase"] == "decoded" && entry["jsonrpcId"] == "424242" && entry["tool"] == "list_issues"
	})
	requestID := logString(decoded, "requestId")
	require.Regexp(t, requestIDPattern, requestID)
	for _, phase := range []string{"received", "authenticated", "decoded", "tool_finished", "response_ready", "response_written", "finished"} {
		requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
			return entry["requestId"] == requestID && entry["phase"] == phase
		})
	}
	authenticated := requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
		return entry["requestId"] == requestID && entry["phase"] == "authenticated"
	})
	require.Equal(t, router.Role, logString(authenticated, "role"))
	require.Equal(t, router.ID, logString(authenticated, "sessionBindingId"))
	require.Equal(t, router.OwnerID, logString(authenticated, "ownerId"))
	require.Equal(t, router.Generation, int(logNumber(authenticated, "generation")))
	require.Equal(t, router.State, logString(authenticated, "state"))
	require.GreaterOrEqual(t, logNumber(authenticated, "authMs"), float64(0))
	require.Equal(t, "tools/call", logString(decoded, "rpcMethod"))
	require.Equal(t, "424242", logString(decoded, "jsonrpcId"))
	require.Equal(t, "list_issues", logString(decoded, "tool"))
	require.Greater(t, logNumber(decoded, "bodyBytes"), float64(0))
	require.GreaterOrEqual(t, logNumber(decoded, "bodyMs"), float64(0))
	toolFinished := requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
		return entry["requestId"] == requestID && entry["phase"] == "tool_finished"
	})
	require.Equal(t, "ok", logString(toolFinished, "outcome"))
	require.NotContains(t, toolFinished, "errorCode")
	require.GreaterOrEqual(t, logNumber(toolFinished, "toolMs"), float64(0))

	mcpReceived := requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
		return entry["requestId"] == requestID && entry["phase"] == "received"
	})
	require.Equal(t, corefixture.MCPTestProtocolVersion, logString(mcpReceived, "protocolVersion"))
	require.Equal(t, traceID, logString(mcpReceived, "traceId"))
	httpReceived := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["requestId"] == requestID && entry["phase"] == "received"
	})
	require.Equal(t, "/apis/mcp/router", logString(httpReceived, "path"))
	require.Equal(t, traceID, logString(httpReceived, "traceId"))
	httpFinished := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["requestId"] == requestID && entry["phase"] == "finished"
	})
	require.Equal(t, http.StatusOK, int(logNumber(httpFinished, "status")))
	require.Greater(t, logNumber(httpFinished, "responseBytes"), float64(0))

	unauthorizedHTTP := requireSingleLog(t, logs, "Core HTTP request", func(entry map[string]any) bool {
		return entry["phase"] == "finished" && entry["path"] == "/apis/mcp/router" && logNumber(entry, "status") == http.StatusUnauthorized
	})
	unauthorizedRequestID := logString(unauthorizedHTTP, "requestId")
	require.Regexp(t, requestIDPattern, unauthorizedRequestID)
	require.NotEqual(t, requestID, unauthorizedRequestID)
	requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
		return entry["requestId"] == unauthorizedRequestID && entry["phase"] == "received"
	})
	unauthorizedFinished := requireSingleLog(t, logs, "Core MCP request", func(entry map[string]any) bool {
		return entry["requestId"] == unauthorizedRequestID && entry["phase"] == "finished"
	})
	require.Equal(t, http.StatusUnauthorized, int(logNumber(unauthorizedFinished, "status")))
	require.Equal(t, "unauthorized", logString(unauthorizedFinished, "outcome"))
	require.Equal(t, "authentication_failed", logString(unauthorizedFinished, "reason"))
	for _, entry := range logs {
		if entry["requestId"] == unauthorizedRequestID && entry["msg"] == "Core MCP request" {
			require.NotEqual(t, "authenticated", entry["phase"])
			require.NotEqual(t, "decoded", entry["phase"])
		}
	}

	stderr := p.Stderr.String()
	require.NotContains(t, stderr, token)
	require.NotContains(t, stderr, unauthorizedToken)
	require.NotContains(t, stderr, bodySentinel)
	require.NotContains(t, stderr, unauthorizedID)
	require.NotContains(t, stderr, cookieSentinel)
}

func processLogs(t *testing.T, process *corefixture.Process) []map[string]any {
	t.Helper()
	process.Stop(t, false)
	scanner := bufio.NewScanner(bytes.NewBufferString(process.Stderr.String()))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var logs []map[string]any
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil {
			logs = append(logs, entry)
		}
	}
	require.NoError(t, scanner.Err())
	return logs
}

func requireSingleLog(t *testing.T, logs []map[string]any, message string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, entry := range logs {
		if entry["msg"] == message && match(entry) {
			found = append(found, entry)
		}
	}
	require.Len(t, found, 1, "matching %s logs: %v", message, found)
	return found[0]
}

func logString(entry map[string]any, key string) string {
	value, _ := entry[key].(string)
	return value
}

func logNumber(entry map[string]any, key string) float64 {
	value, _ := entry[key].(float64)
	return value
}
