package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// TestClaudeDriverTestPeer is a synthetic CLI. The launcher records argv; this
// peer completes initialize and claim_session, reports the identity it
// assigned, and never calls a model.
func TestClaudeDriverTestPeer(t *testing.T) {
	if os.Getenv("MASS_CLAUDE_DRIVER_PEER") != "1" {
		return
	}
	answerVersionProbe()
	if !slices.Contains(os.Args[1:], "--await-claim") {
		os.Exit(3)
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		os.Exit(2)
	}
	var initialize controlFrame
	if json.Unmarshal(line, &initialize) != nil || initialize.Type != "control_request" || initialize.Request.Subtype != "initialize" || initialize.RequestID == "" {
		os.Exit(3)
	}
	if err := os.WriteFile(os.Getenv("MASS_CLAUDE_DRIVER_CAPTURE")+".initialize", line, 0o600); err != nil {
		os.Exit(5)
	}
	enc := json.NewEncoder(os.Stdout)
	if err := controlSuccess(enc, initialize.RequestID, map[string]any{
		"current_permission_mode": testpeer.ClaudeFullAccessMode,
		"mcp_servers_applied":     true,
	}); err != nil {
		os.Exit(6)
	}
	line, err = reader.ReadBytes('\n')
	if err != nil {
		os.Exit(2)
	}
	var claim controlFrame
	if json.Unmarshal(line, &claim) != nil || claim.Type != "control_request" || claim.Request.Subtype != "claim_session" || claim.RequestID == "" || claim.Request.CWD == "" {
		os.Exit(3)
	}
	sessionID := uuid.NewString()
	if err := claimSuccess(enc, claim, sessionID); err != nil {
		os.Exit(6)
	}
	line, err = reader.ReadBytes('\n')
	if err != nil || !replyStartupSettings(enc, line) {
		os.Exit(8)
	}
	if err := enc.Encode(map[string]any{
		"type": "system", "subtype": "init", "session_id": sessionID,
		"cwd": claim.Request.CWD, "model": "synthetic", "tools": []any{},
	}); err != nil {
		os.Exit(7)
	}
	_, _ = io.Copy(io.Discard, reader)
	os.Exit(0)
}

func replyStartupSettings(enc *json.Encoder, line []byte) bool {
	var settings controlFrame
	return json.Unmarshal(line, &settings) == nil &&
		settings.Type == "control_request" && settings.Request.Subtype == "get_settings" &&
		settings.RequestID != "" && controlSuccess(enc, settings.RequestID, testpeer.ClaudeSettings(testpeer.ClaudeFullAccessSandbox)) == nil
}

func TestClaudeDriverPassesMCPConfigInNativeInitialize(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	cwd := t.TempDir()
	capture := filepath.Join(t.TempDir(), "argv")
	script := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(script, []byte(
		"#!/bin/sh\n"+
			": > \"$MASS_CLAUDE_DRIVER_CAPTURE\"\n"+
			"for arg in \"$@\"; do printf '%s\\0' \"$arg\" >> \"$MASS_CLAUDE_DRIVER_CAPTURE\"; done\n"+
			"/usr/bin/env > \"$MASS_CLAUDE_DRIVER_CAPTURE.env\"\n"+
			"exec "+shellQuote(executable)+" -test.run '^TestClaudeDriverTestPeer$' -- \"$@\"\n",
	), 0o700))

	authFile := filepath.Join(t.TempDir(), "auth.env")
	const fileAuth = "Bearer fixture-from-file"
	require.NoError(t, os.WriteFile(authFile, []byte("MCP_AUTH='"+fileAuth+"'\n"), 0o600))
	driver, err := (Factory{RecoveryDir: t.TempDir()}).New("agent", runtime.Config{"launch": map[string]any{
		"executable": script,
		"env": testpeer.RuntimeEnv(map[string]string{
			"MASS_CLAUDE_DRIVER_PEER":    "1",
			"MASS_CLAUDE_DRIVER_CAPTURE": capture,
			"MASS_CLAUDE_DRIVER_CWD":     cwd,
			"HOME":                       t.TempDir(),
			"TMPDIR":                     t.TempDir(),
			"TOKEN":                      "fixture-secret",
		}),
	}})
	require.NoError(t, err)
	stream, err := driver.Events()
	require.NoError(t, err)
	_, err = driver.Start(t.Context())
	require.NoError(t, err)
	// CloseSession flushes the event pipe during cleanup, after the test
	// context has been canceled. Keep its consumer alive through Driver.Stop.
	readCtx, stopRead := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, err := stream.Next(readCtx); err != nil {
				return
			}
		}
	}()
	var sessionID string
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if sessionID != "" {
			assert.NoError(t, driver.CloseSession(cleanup, sessionID), "close owned Claude Session")
		}
		assert.NoError(t, driver.Stop(cleanup), "stop owned Claude Runtime")
		stopRead()
		select {
		case <-readDone:
		case <-time.After(time.Second):
			t.Error("owned Claude event consumer did not stop")
		}
	})

	servers := []runtime.MCPServer{
		{
			Name:    "local",
			Type:    runtime.MCPTransportStdio,
			Command: "/mcp-server",
			Args:    []string{"--stdio"},
			Env:     []mcp.NamedValue{mcp.Literal("TOKEN", "${TOKEN}")},
		},
		{
			Name:    "remote",
			Type:    runtime.MCPTransportHTTP,
			URL:     "https://example.invalid/mcp",
			Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}")},
		},
		{Name: "literal", Type: runtime.MCPTransportHTTP, URL: "http://127.0.0.1/mcp", Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer fixture-literal")}},
		{
			Name: "file", Type: runtime.MCPTransportHTTP, URL: "http://127.0.0.1/mcp",
			Headers: []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{FileKeyRef: &mcp.FileKeyRef{Path: authFile, Key: "MCP_AUTH"}}}},
		},
	}
	spec := runtime.SessionSpec{
		Cwd:        cwd,
		Tools:      &runtime.ToolOptions{RestrictLocal: runtime.Bool(true)},
		MCPServers: &servers,
	}
	session, err := driver.OpenSession(t.Context(), runtime.Address{Namespace: "one", SessionName: "demo"}, spec)
	sessionID = session.SessionID
	require.NoError(t, err)
	require.NotEmpty(t, sessionID)
	require.True(t, session.EffectiveTools.RestrictLocal)

	data, err := os.ReadFile(capture)
	require.NoError(t, err)
	argv := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	require.NotContains(t, argv, "--strict-mcp-config")
	require.Contains(t, argv, "--await-initialize")
	require.Contains(t, argv, "--await-claim")
	require.Contains(t, argv, "--disallowedTools=Bash,PowerShell,Read,Glob,Grep,Write,Edit,NotebookEdit,EnterWorktree,ExitWorktree")
	for _, arg := range argv {
		require.False(t, strings.HasPrefix(arg, "--resume"), "new sessions must not resume")
		require.False(t, strings.HasPrefix(arg, "--session-id="), "claimed sessions must not assign an identity")
		require.False(t, strings.HasPrefix(arg, "--mcp-config"), "MCP configuration must travel over stdin")
	}
	raw, err := os.ReadFile(capture + ".initialize")
	require.NoError(t, err)
	var initialize struct {
		Request struct {
			MCPServers map[string]any `json:"mcpServers"`
		} `json:"request"`
	}
	require.NoError(t, json.Unmarshal(raw, &initialize))
	serversByName := initialize.Request.MCPServers
	require.Equal(t, map[string]any{
		"type":    "stdio",
		"command": "/mcp-server",
		"args":    []any{"--stdio"},
		"env":     map[string]any{"TOKEN": "${TOKEN}"},
	}, serversByName["local"])
	require.Equal(t, map[string]any{
		"type":    "http",
		"url":     "https://example.invalid/mcp",
		"headers": map[string]any{"Authorization": "Bearer ${TOKEN}"},
	}, serversByName["remote"])
	require.Equal(t, map[string]any{
		"type":    "http",
		"url":     "http://127.0.0.1/mcp",
		"headers": map[string]any{"Authorization": "Bearer fixture-literal"},
	}, serversByName["literal"])
	require.NotContains(t, string(raw), fileAuth)
	require.NotContains(t, string(data), fileAuth)
	remote := serversByName["file"].(map[string]any)
	headers := remote["headers"].(map[string]any)
	reference, _ := headers["Authorization"].(string)
	_, name, ok := runtime.ParseMCPSecretReference(reference)
	require.True(t, ok)
	require.True(t, strings.HasPrefix(name, "MASS_MCP_VALUE_"))
	processEnv, err := os.ReadFile(capture + ".env")
	require.NoError(t, err)
	require.Contains(t, strings.Split(string(processEnv), "\n"), name+"="+fileAuth)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
