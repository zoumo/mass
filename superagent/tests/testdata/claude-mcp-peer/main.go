// Exercises the HTTP MCP supplied to a controlled Claude CLI.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
)

const roleMCPVersion = "2026-07-28"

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
	State    string `json:"state"`
	ID       string `json:"id"`
	Role     string `json:"role"`
	IssueID  string `json:"issueId"`
	TicketID string `json:"ticketId"`
}

type roleMCP struct {
	server  mcpServer
	client  *http.Client
	nextID  int
	binding roleBinding
}

func (m *roleMCP) request(method string, params map[string]any, result any) {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = mcp.Meta{
		mcp.MetaKeyProtocolVersion:    roleMCPVersion,
		mcp.MetaKeyClientCapabilities: mcp.ClientCapabilities{},
		mcp.MetaKeyClientInfo:         mcp.Implementation{Name: "controlled-native", Version: "1"},
	}
	m.nextID++
	payload := map[string]any{"jsonrpc": "2.0", "id": m.nextID, "method": method, "params": params}
	body, err := json.Marshal(payload)
	check(err)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, m.server.URL, bytes.NewReader(body))
	check(err)
	for name, value := range m.server.Headers {
		request.Header.Set(name, os.ExpandEnv(value))
	}
	request.Header.Set("MCP-Protocol-Version", roleMCPVersion)
	request.Header.Set("Mcp-Method", method)
	if method == "tools/call" {
		request.Header.Set("Mcp-Name", params["name"].(string))
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := m.client.Do(request)
	check(err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		check(fmt.Errorf("native HTTP MCP %s returned %d", method, resp.StatusCode))
	}
	if resp.Header.Get("Mcp-Session-Id") != "" {
		check(fmt.Errorf("native HTTP MCP %s returned a legacy session ID", method))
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
	var envelope struct{ ResultType string }
	check(json.Unmarshal(response.Result, &envelope))
	if envelope.ResultType != "complete" {
		check(fmt.Errorf("native HTTP MCP %s returned result type %q", method, envelope.ResultType))
	}
	check(json.Unmarshal(response.Result, result))
}

func (m *roleMCP) discover() json.RawMessage {
	var response struct {
		SupportedVersions []string
		Meta              map[string]json.RawMessage `json:"_meta"`
	}
	m.request("server/discover", nil, &response)
	if !slices.Equal(response.SupportedVersions, []string{roleMCPVersion}) {
		check(fmt.Errorf("native HTTP MCP discovery returned versions %q", response.SupportedVersions))
	}
	binding := response.Meta["mass.dev/session-binding"]
	check(json.Unmarshal(binding, &m.binding))
	return binding
}

func (m *roleMCP) discoverVersions() []string {
	var response struct {
		SupportedVersions []string
	}
	m.request("server/discover", nil, &response)
	if !slices.Contains(response.SupportedVersions, roleMCPVersion) {
		check(fmt.Errorf("native HTTP MCP discovery returned versions %q", response.SupportedVersions))
	}
	return response.SupportedVersions
}

func credentialFingerprint(headers map[string]string) string {
	sum := sha256.Sum256([]byte(os.ExpandEnv(headers["Authorization"])))
	return hex.EncodeToString(sum[:])
}

func (m *roleMCP) cuaEvidence() map[string]any {
	versions := m.discoverVersions()
	var response struct {
		IsError           bool
		StructuredContent json.RawMessage
	}
	m.request("tools/call", map[string]any{
		"name": "list_computers", "arguments": map[string]any{},
	}, &response)
	if response.IsError || len(response.StructuredContent) == 0 {
		check(fmt.Errorf("native HTTP MCP list_computers failed: %s", response.StructuredContent))
	}
	endpoint, err := url.Parse(m.server.URL)
	check(err)
	return map[string]any{
		"server": "cua-mcp", "mcpUrl": m.server.URL, "mcpPath": endpoint.Path,
		"protocolVersion": roleMCPVersion, "supportedVersions": versions,
		"tool": "list_computers", "credentialSha256": credentialFingerprint(m.server.Headers),
		"structuredContent": response.StructuredContent,
	}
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
	native.Stdout, native.Stderr = os.Stdout, os.Stderr
	if slices.Contains(args, "--version") {
		native.Stdin = os.Stdin
		check(native.Run())
		return
	}
	reader := bufio.NewReader(os.Stdin)
	first, err := reader.ReadBytes('\n')
	check(err)
	var initialize struct {
		Type    string `json:"type"`
		Request struct {
			Subtype string               `json:"subtype"`
			Servers map[string]mcpServer `json:"mcpServers"`
		} `json:"request"`
	}
	check(json.Unmarshal(first, &initialize))
	expect(initialize.Type == "control_request" && initialize.Request.Subtype == "initialize", "expected Claude initialize request")
	input := io.MultiReader(bytes.NewReader(first), reader)
	var disallowed []string
	resumed := false
	for _, arg := range args {
		if tools, ok := strings.CutPrefix(arg, "--disallowedTools="); ok {
			disallowed = strings.Split(tools, ",")
		}
		if strings.HasPrefix(arg, "--resume=") {
			resumed = true
		}
	}
	servers := initialize.Request.Servers
	var server mcpServer
	for _, role := range []string{"router", "issue", "ticket"} {
		if candidate, ok := servers["superagent-"+role]; ok {
			if server.URL != "" || !strings.HasSuffix(candidate.URL, "/apis/mcp/"+role) {
				check(errors.New("unexpected role MCP configuration"))
			}
			server = candidate
		}
	}
	if server.Type != "http" || server.Headers["Authorization"] == "" {
		check(errors.New("native HTTP MCP configuration missing"))
	}
	endpoint, err := url.Parse(server.URL)
	check(err)
	mcp := &roleMCP{server: server, client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}}
	if systemDir != "" {
		runSystemPeer(input, mcp, systemDir)
		return
	}
	binding := mcp.discover()
	tool := map[string]string{"router": "list_issues", "issue": "get_issue", "ticket": "get_ticket"}[mcp.binding.Role]
	if tool == "" {
		check(errors.New("native HTTP MCP discovery returned an unexpected role"))
	}
	record, err := os.OpenFile(filepath.Join(os.Getenv("PEER_DIR"), "mcp.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	check(err)
	stdin, err := native.StdinPipe()
	check(err)
	check(native.Start())
	go func() {
		defer stdin.Close()
		_, _ = io.Copy(stdin, input)
	}()
	// Complete the native handshake before invoking a role tool.
	deadline := time.Now().Add(10 * time.Second)
	for mcp.binding.State != "ready" && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
		binding = mcp.discover()
	}
	toolResult[json.RawMessage](mcp, tool, map[string]any{})
	log := json.NewEncoder(record)
	check(log.Encode(map[string]any{
		"method": "opened", "nativePid": native.Process.Pid, "binding": binding,
		"questionsDisabled": slices.Contains(disallowed, "AskUserQuestion"), "disallowed": disallowed, "mcpPath": endpoint.Path, "tool": tool,
		"protocolVersion": roleMCPVersion, "resumed": resumed,
		"credentialSha256": credentialFingerprint(server.Headers),
	}))
	if cua, ok := servers["cua-mcp"]; ok {
		evidence := (&roleMCP{
			server: cua, client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}},
		}).cuaEvidence()
		evidence["method"] = "cua_mcp"
		evidence["nativePid"] = native.Process.Pid
		evidence["binding"] = binding
		evidence["resumed"] = resumed
		check(log.Encode(evidence))
	}
	nativeErr := native.Wait()
	check(log.Encode(map[string]any{"method": "released", "nativePid": native.Process.Pid, "binding": binding}))
	check(record.Close())
	check(nativeErr)
}
