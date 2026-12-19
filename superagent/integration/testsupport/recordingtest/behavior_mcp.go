package recordingtest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest/mcpfixture"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func makePrivateDir(dir string) error { return os.MkdirAll(dir, 0o700) }

func startBehaviorMCP(t *testing.T, h *harness, root string, plan *behaviorPlan) func() {
	t.Helper()
	if plan.Case != "tools.call-external-mcp" {
		return func() {}
	}
	plan.Marker = "mass-tool-" + uuid.NewString()
	evidence := filepath.Join(root, "mcp-call.jsonl")
	server := &runtime.MCPServer{Name: behaviorMCPName}
	plan.MCP = server
	var stop func()
	switch plan.Variant {
	case "stdio":
		server.Type = runtime.MCPTransportStdio
		launcher := filepath.Join(root, "mcp-stdio")
		executable := quote(h.peer) + " mcp-fixture " + quote(plan.Marker) + " " + quote(evidence)
		require.NoError(t, os.WriteFile(launcher, []byte("#!/bin/sh\nexec "+executable+"\n"), 0o700))
		server.Command = launcher
		stop = func() {
			if _, err := os.Stat(evidence); os.IsNotExist(err) {
				return
			}
			for _, call := range readMCPCalls(t, evidence) {
				require.Equal(t, "stdio", call.Transport)
				require.Positive(t, call.PID)
				require.Eventually(t, func() bool { return processGone(call.PID) }, 2*time.Second, 20*time.Millisecond)
			}
		}
	case "streamable-http":
		server.Type = runtime.MCPTransportHTTP
		var listenConfig net.ListenConfig
		listener, err := listenConfig.Listen(t.Context(), "tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		fixture := mcpfixture.New(plan.Marker, evidence, plan.Variant)
		handle := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fixture }, &mcp.StreamableHTTPOptions{Stateless: true})
		httpServer := &http.Server{Handler: handle, ReadHeaderTimeout: 5 * time.Second}
		done := make(chan error, 1)
		go func() { done <- httpServer.Serve(listener) }()
		server.URL = "http://" + listener.Addr().String() + "/mcp"
		stop = func() {
			require.NoError(t, httpServer.Close())
			require.ErrorIs(t, <-done, http.ErrServerClosed)
			dialer := net.Dialer{Timeout: time.Second}
			conn, err := dialer.DialContext(context.Background(), "tcp4", listener.Addr().String())
			if conn != nil {
				_ = conn.Close()
			}
			require.Error(t, err, "MCP listener still accepts connections")
		}
	default:
		t.Fatalf("unsupported MCP transport %s", plan.Variant)
	}
	stopped := false
	cleanup := func() {
		if stopped {
			return
		}
		stopped = true
		stop()
	}
	t.Cleanup(cleanup)
	return func() {
		cleanup()
		validateMCPCalls(t, evidence, *plan)
		writeJSON(t, filepath.Join(root, "mcp-cleanup.json"), mcpCleanup{Transport: plan.Variant, Closed: true})
	}
}

type mcpCleanup struct {
	Transport string `json:"transport"`
	Closed    bool   `json:"closed"`
}

func readMCPCalls(t *testing.T, path string) []mcpfixture.Call {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	decoder := json.NewDecoder(file)
	var calls []mcpfixture.Call
	for decoder.More() {
		var call mcpfixture.Call
		require.NoError(t, decoder.Decode(&call))
		calls = append(calls, call)
	}
	return calls
}

func validateMCPCalls(t *testing.T, path string, plan behaviorPlan) {
	t.Helper()
	calls := readMCPCalls(t, path)
	require.Len(t, calls, 1)
	require.Equal(t, plan.Variant, calls[0].Transport)
	require.Equal(t, behaviorToolArgument, calls[0].Value)
	require.Equal(t, plan.Marker, calls[0].Marker)
	require.Equal(t, behaviorToolName, calls[0].Tool)
	require.NotEmpty(t, calls[0].CallID, plan.Variant+" MCP service call ID")
}

func validateBehaviorMCP(t *testing.T, plan behaviorPlan) {
	t.Helper()
	if plan.Case != "tools.call-external-mcp" {
		require.Nil(t, plan.MCP, "unexpected external server in behavior export")
		return
	}
	require.NotNil(t, plan.MCP, "MCP behavior requires a server")
	require.Equal(t, behaviorMCPName, plan.MCP.Name)
	_, err := uuid.Parse(strings.TrimPrefix(plan.Marker, "mass-tool-"))
	require.NoError(t, err, "MCP behavior requires a per-run marker")
	require.True(t, strings.HasPrefix(plan.Marker, "mass-tool-"))
	switch plan.Variant {
	case "stdio":
		require.Equal(t, runtime.MCPTransportStdio, plan.MCP.Type)
		require.True(t, filepath.IsAbs(plan.MCP.Command))
		require.Empty(t, plan.MCP.URL)
	case "streamable-http":
		require.Equal(t, runtime.MCPTransportHTTP, plan.MCP.Type)
		require.Empty(t, plan.MCP.Command)
		target, err := url.Parse(plan.MCP.URL)
		require.NoError(t, err)
		require.Equal(t, "http", target.Scheme)
		require.Equal(t, "127.0.0.1", target.Hostname())
		require.NotEmpty(t, target.Port())
	}
}
