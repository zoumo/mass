// Exercises the HTTP MCP supplied to a controlled Claude CLI.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if dir := os.Getenv("CLAUDE_SYSTEM_PEER_DIR"); dir != "" {
			path := filepath.Join(dir, fmt.Sprintf("%d.error", os.Getpid()))
			_ = os.WriteFile(path, []byte(err.Error()), 0o600)
		}
		os.Exit(1)
	}
}

type mcpServer struct {
	Type    string
	URL     string
	Headers map[string]string
}

type roleBinding struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	TopicID  string `json:"topicId"`
	TicketID string `json:"ticketId"`
}

type roleMCP struct {
	server  mcpServer
	client  *http.Client
	version string
	nextID  int
	binding roleBinding
}

func (m *roleMCP) request(method string, params, result any) {
	payload := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if result != nil {
		m.nextID++
		payload["id"] = m.nextID
	}
	body, err := json.Marshal(payload)
	check(err)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, m.server.URL, bytes.NewReader(body))
	check(err)
	for name, value := range m.server.Headers {
		request.Header.Set(name, os.ExpandEnv(value))
	}
	if m.version != "" {
		request.Header.Set("MCP-Protocol-Version", m.version)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := m.client.Do(request)
	check(err)
	defer resp.Body.Close()
	if result == nil && resp.StatusCode == http.StatusAccepted {
		return
	}
	if resp.StatusCode != http.StatusOK {
		check(fmt.Errorf("native HTTP MCP %s returned %d", method, resp.StatusCode))
	}
	var response struct {
		ID     int
		Error  json.RawMessage
		Result json.RawMessage
	}
	check(json.NewDecoder(resp.Body).Decode(&response))
	if response.ID != m.nextID || response.Error != nil || len(response.Result) == 0 {
		check(fmt.Errorf("native HTTP MCP %s failed: %s", method, response.Error))
	}
	check(json.Unmarshal(response.Result, result))
}

func (m *roleMCP) initialize() json.RawMessage {
	var response struct {
		ProtocolVersion string
		Meta            map[string]json.RawMessage `json:"_meta"`
	}
	m.request("initialize", map[string]any{
		"protocolVersion": "2025-11-25", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "controlled-native", "version": "1"},
	}, &response)
	binding := response.Meta["mass.dev/session-binding"]
	check(json.Unmarshal(binding, &m.binding))
	m.version = response.ProtocolVersion
	m.request("notifications/initialized", map[string]any{}, nil)
	return binding
}

func toolResult[T any](m *roleMCP, tool string, args any) T {
	var response struct {
		IsError           bool
		StructuredContent json.RawMessage
	}
	m.request("tools/call", map[string]any{"name": tool, "arguments": args}, &response)
	if response.IsError || len(response.StructuredContent) == 0 {
		check(fmt.Errorf("native HTTP MCP %s failed: %s", tool, response.StructuredContent))
	}
	var result T
	check(json.Unmarshal(response.StructuredContent, &result))
	return result
}

func main() {
	args := os.Args[1:]
	systemDir := os.Getenv("CLAUDE_SYSTEM_PEER_DIR")
	if systemDir != "" && clipeer.Version() {
		return
	}
	native := exec.CommandContext(context.Background(), os.Getenv("CLAUDE_WIRE_PEER"), args...)
	native.Stdin, native.Stdout, native.Stderr = os.Stdin, os.Stdout, os.Stderr
	if slices.Contains(args, "--version") {
		check(native.Run())
		return
	}
	var config struct {
		Servers map[string]mcpServer `json:"mcpServers"`
	}
	questionsDisabled := false
	for _, arg := range args {
		if raw, ok := strings.CutPrefix(arg, "--mcp-config="); ok {
			check(json.Unmarshal([]byte(raw), &config))
		}
		if tools, ok := strings.CutPrefix(arg, "--disallowedTools="); ok {
			questionsDisabled = slices.Contains(strings.Split(tools, ","), "AskUserQuestion")
		}
	}
	server := config.Servers["superagent"]
	if server.Type != "http" || server.Headers["Authorization"] == "" {
		check(errors.New("native HTTP MCP configuration missing"))
	}
	endpoint, err := url.Parse(server.URL)
	check(err)
	mcp := &roleMCP{server: server, client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}}
	if systemDir != "" {
		runSystemPeer(mcp, systemDir)
		return
	}
	binding := mcp.initialize()
	tool := map[string]string{"router": "list_topics", "topic": "get_topic", "ticket": "get_ticket"}[mcp.binding.Role]
	if tool == "" {
		check(errors.New("native HTTP MCP initialization returned an unexpected role"))
	}
	toolResult[json.RawMessage](mcp, tool, map[string]any{})
	record, err := os.OpenFile(filepath.Join(os.Getenv("PEER_DIR"), "mcp.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	check(err)
	check(native.Start())
	log := json.NewEncoder(record)
	check(log.Encode(map[string]any{
		"method": "opened", "nativePid": native.Process.Pid, "binding": binding,
		"questionsDisabled": questionsDisabled, "mcpPath": endpoint.Path, "tool": tool,
	}))
	nativeErr := native.Wait()
	check(log.Encode(map[string]any{"method": "released", "nativePid": native.Process.Pid, "binding": binding}))
	check(record.Close())
	check(nativeErr)
}
