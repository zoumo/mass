package codex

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
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	protocolmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	sdk "github.com/zoumo/agent-sdk-go/client/codex"
	ct "github.com/zoumo/agent-sdk-go/client/codex/types"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// TestCodexDriverTestPeer is a synthetic app-server peer. It is inert unless
// the parent test launches this test binary with MASS_CODEX_DRIVER_PEER=1.
func TestCodexDriverTestPeer(t *testing.T) {
	if os.Getenv("MASS_CODEX_DRIVER_PEER") != "1" {
		return
	}
	if path := os.Getenv("MASS_CODEX_DRIVER_ARGS"); path != "" {
		raw, err := json.Marshal(os.Args)
		if err != nil {
			os.Exit(7)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			os.Exit(8)
		}
	}
	trace := os.Getenv("MASS_CODEX_DRIVER_TRACE")
	cwd := os.Getenv("MASS_CODEX_DRIVER_CWD")
	enc := json.NewEncoder(os.Stdout)
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 4096), 1<<20)
	var title string
	for scan.Scan() {
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.Unmarshal(scan.Bytes(), &envelope); err != nil {
			os.Exit(2)
		}
		switch envelope.Method {
		case "initialize":
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": map[string]any{
				"userAgent": "synthetic", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux",
			}}); err != nil {
				os.Exit(3)
			}
		case "initialized":
		case "config/read":
			if err := appendCodexPeerTrace(trace, envelope.Method, envelope.Params); err != nil {
				os.Exit(4)
			}
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": map[string]any{
				"config": map[string]any{"features": map[string]any{"multi_agent_v2": false}},
			}}); err != nil {
				os.Exit(5)
			}
		case "thread/start", "thread/resume":
			if err := appendCodexPeerTrace(trace, envelope.Method, envelope.Params); err != nil {
				os.Exit(4)
			}
			if err := codexPeerWireProbe(envelope.Method, envelope.Params); err != nil {
				_ = os.WriteFile(trace+".wire.error", []byte(err.Error()), 0o600)
				os.Exit(9)
			}
			result := map[string]any{
				"thread":         codexPeerThread(cwd),
				"approvalPolicy": "on-request", "approvalsReviewer": "auto_review", "cwd": cwd,
				"model": "synthetic", "modelProvider": "synthetic", "sandbox": map[string]any{"type": "workspaceWrite"},
			}
			if envelope.Params["sandbox"] == "danger-full-access" {
				result["approvalPolicy"] = "never"
				result["approvalsReviewer"] = "user"
				result["sandbox"] = map[string]any{"type": "dangerFullAccess"}
			}
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": result}); err != nil {
				os.Exit(5)
			}
		case "thread/inject_items":
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": map[string]any{}}); err != nil {
				os.Exit(5)
			}
		case "thread/turns/list":
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": map[string]any{"data": []any{}, "nextCursor": nil}}); err != nil {
				os.Exit(5)
			}
		case "thread/name/set":
			name, ok := envelope.Params["name"].(string)
			if !ok || len(envelope.Params) != 2 || envelope.Params["threadId"] != "native-thread" {
				os.Exit(4)
			}
			if err := appendCodexPeerTrace(trace, envelope.Method, envelope.Params); err != nil {
				os.Exit(4)
			}
			response := map[string]any{"id": envelope.ID}
			switch name {
			case "unsupported fixture":
				response["error"] = map[string]any{"code": -32601, "message": "Method not found"}
			case "rejected fixture":
				response["error"] = map[string]any{"code": -32602, "message": "Invalid name"}
			case "timeout fixture":
				continue
			default:
				title = name
				response["result"] = map[string]any{}
			}
			if err := enc.Encode(response); err != nil {
				os.Exit(5)
			}
		case "thread/read":
			thread := codexPeerThread(cwd)
			if title != "" {
				thread["name"] = title
			}
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": map[string]any{"thread": thread}}); err != nil {
				os.Exit(5)
			}
		case "thread/unsubscribe":
			if err := enc.Encode(map[string]any{"id": envelope.ID, "result": map[string]any{"status": "unsubscribed"}}); err != nil {
				os.Exit(6)
			}
		}
	}
	os.Exit(0)
}

func codexPeerThread(cwd string) map[string]any {
	return map[string]any{
		"id": "native-thread", "sessionId": "native-session", "cliVersion": "synthetic",
		"createdAt": 1, "updatedAt": 2, "cwd": cwd, "ephemeral": false,
		"modelProvider": "synthetic", "preview": "", "projectId": nil, "source": "appServer",
		"status": map[string]any{"type": "idle"}, "turns": []any{},
	}
}

func appendCodexPeerTrace(path, method string, params map[string]any) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(map[string]any{"method": method, "params": params})
}

type codexWireResult struct {
	ResultType        string          `json:"resultType"`
	SupportedVersions []string        `json:"supportedVersions"`
	StructuredContent json.RawMessage `json:"structuredContent"`
}

func codexPeerWireRequest(client *http.Client, serverURL string, headers map[string]string, method, tool string, args map[string]any) (codexWireResult, error) {
	params := map[string]any{"_meta": protocolmcp.Meta{
		protocolmcp.MetaKeyProtocolVersion:    "2026-07-28",
		protocolmcp.MetaKeyClientCapabilities: protocolmcp.ClientCapabilities{},
		protocolmcp.MetaKeyClientInfo:         protocolmcp.Implementation{Name: "controlled-codex", Version: "1"},
	}}
	if tool != "" {
		params["name"] = tool
		params["arguments"] = args
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return codexWireResult{}, err
	}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, serverURL, bytes.NewReader(body))
	if err != nil {
		return codexWireResult{}, err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	request.Header.Set("Mcp-Method", method)
	if tool != "" {
		request.Header.Set("Mcp-Name", tool)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := client.Do(request)
	if err != nil {
		return codexWireResult{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return codexWireResult{}, fmt.Errorf("wire MCP %s returned %d", method, response.StatusCode)
	}
	var envelope struct {
		ID     int
		Error  json.RawMessage
		Result json.RawMessage
	}
	if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
		return codexWireResult{}, err
	}
	if envelope.ID != 1 || len(envelope.Error) != 0 || len(envelope.Result) == 0 {
		return codexWireResult{}, fmt.Errorf("wire MCP %s returned an invalid response", method)
	}
	var result codexWireResult
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return codexWireResult{}, err
	}
	if result.ResultType != "complete" {
		return codexWireResult{}, fmt.Errorf("wire MCP %s returned result type %q", method, result.ResultType)
	}
	return result, nil
}

func codexPeerWireProbe(phase string, params map[string]any) error {
	name := os.Getenv("MASS_CODEX_DRIVER_WIRE")
	if name == "" {
		return nil
	}
	config, ok := params["config"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := config["mcp_servers."+name]
	if !ok {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	var server struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"http_headers"`
	}
	if err := json.Unmarshal(data, &server); err != nil {
		return err
	}
	if server.URL == "" || server.Headers["Authorization"] == "" {
		return fmt.Errorf("wire MCP server %q is missing its injected URL or Authorization", name)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	discover, err := codexPeerWireRequest(client, server.URL, server.Headers, "server/discover", "", nil)
	if err != nil {
		return err
	}
	if !slices.Contains(discover.SupportedVersions, "2026-07-28") {
		return fmt.Errorf("wire MCP discovery returned versions %q", discover.SupportedVersions)
	}
	result, err := codexPeerWireRequest(client, server.URL, server.Headers, "tools/call", "wire_probe", map[string]any{})
	if err != nil {
		return err
	}
	if len(result.StructuredContent) == 0 {
		return errors.New("wire MCP tools/call returned no structured content")
	}
	sum := sha256.Sum256([]byte(server.Headers["Authorization"]))
	trace, err := os.OpenFile(os.Getenv("MASS_CODEX_DRIVER_TRACE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer trace.Close()
	return json.NewEncoder(trace).Encode(map[string]any{
		"method": "wire_call", "phase": phase, "url": server.URL,
		"protocolVersion": "2026-07-28", "supportedVersions": discover.SupportedVersions,
		"tool": "wire_probe", "credentialSha256": hex.EncodeToString(sum[:]),
		"structuredContent": result.StructuredContent,
	})
}

func TestCodexDriverMCPForwardingOpenResumeAndLoad(t *testing.T) {
	files := t.TempDir()
	authFile, extraFile := filepath.Join(files, "auth.env"), filepath.Join(files, "extra.env")
	configured := []runtime.MCPServer{
		{Name: "local", Type: runtime.MCPTransportStdio, Command: "/mcp-server", Args: []string{"--stdio"}, Env: []mcp.NamedValue{mcp.Literal("TOKEN", "${TOKEN}")}, Cwd: "/mcp-work"},
		{Name: "remote", Type: runtime.MCPTransportHTTP, URL: "https://example.invalid/mcp", Headers: []mcp.NamedValue{mcp.Literal("X-Mode", "fixture"), mcp.Literal("Authorization", "Bearer ${TOKEN}")}, EnvHeaders: map[string]string{"X-Token": "TOKEN"}},
		{Name: "literal", Type: runtime.MCPTransportHTTP, URL: "http://127.0.0.1/mcp", Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer fixture-literal")}},
		{
			Name: "file", Type: runtime.MCPTransportHTTP, URL: "http://127.0.0.1/mcp",
			Headers:     []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{FileKeyRef: &mcp.FileKeyRef{Path: authFile, Key: "MCP_AUTH"}}}},
			HeadersFrom: []mcp.ImportSource{{FileRef: &mcp.FileRef{Path: extraFile}}},
		},
	}
	empty := []runtime.MCPServer{}
	for name, servers := range map[string]*[]runtime.MCPServer{"omitted": nil, "empty": &empty, "stdio and http": &configured} {
		t.Run(name, func(t *testing.T) {
			driver, cwd, trace, openedID := newCodexMCPDriverTestPeer(t)
			const openAuth = "Bearer fixture-open-${UNDEFINED}"
			const resumeAuth = "Bearer fixture-resume"
			const loadAuth = "Bearer fixture-load"
			rotate := func(value string) {
				t.Helper()
				next := filepath.Join(files, "next.env")
				require.NoError(t, os.WriteFile(next, []byte("MCP_AUTH='"+value+"'\n"), 0o600))
				require.NoError(t, os.Rename(next, authFile))
			}
			require.NoError(t, os.WriteFile(extraFile, []byte("authorization='must lose to explicit source'\nX-Mode='from-file'\n"), 0o600))
			rotate(openAuth)
			address := runtime.Address{Namespace: "one", SessionName: "mcp"}
			spec := runtime.SessionSpec{Cwd: cwd, MCPServers: servers}
			if name == "empty" {
				spec.Config = &runtime.InitialSessionConfig{PermissionPreset: agent.PermissionPresetAutoReview}
			}
			restrictLocal := name == "stdio and http"
			if restrictLocal {
				spec.Tools = &runtime.ToolOptions{RestrictLocal: runtime.Bool(true)}
			}
			opened, err := driver.OpenSession(t.Context(), address, spec)
			*openedID = opened.SessionID
			require.NoError(t, err)
			require.Equal(t, restrictLocal, opened.EffectiveTools.RestrictLocal)
			require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
			*openedID = ""
			rotate(resumeAuth)
			resumed, err := driver.ResumeSession(t.Context(), opened.SessionID, address, spec)
			*openedID = resumed.SessionID
			require.NoError(t, err)
			require.Equal(t, restrictLocal, resumed.EffectiveTools.RestrictLocal)
			require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
			*openedID = ""
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				assert.NoError(t, driver.CancelHistoryLoad(cleanup, opened.SessionID, "mcp-load"), "cleanup must release the native history load")
			})
			rotate(loadAuth)
			*openedID = opened.SessionID
			require.NoError(t, driver.LoadSession(t.Context(), opened.SessionID, address, spec, "mcp-load"))
			require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
			*openedID = ""
			require.NoError(t, driver.Stop(t.Context()))
			launch, err := os.ReadFile(trace + ".args")
			require.NoError(t, err)
			var args []string
			require.NoError(t, json.Unmarshal(launch, &args))
			require.Equal(t, []string{
				"-test.run=^TestCodexDriverTestPeer$", "app-server", "--enable", "mcp_2026_07_28",
			}, args[1:])
			data, err := os.ReadFile(trace)
			require.NoError(t, err)
			methods := []string{}
			fileValues := []string{openAuth, resumeAuth, loadAuth}
			for line := range bytes.SplitSeq(data, []byte{'\n'}) {
				var record struct {
					Method string
					Params map[string]any
				}
				if json.Unmarshal(line, &record) != nil || record.Method == "config/read" {
					continue
				}
				methods = append(methods, record.Method)
				if spec.Config != nil {
					require.Equal(t, "on-request", record.Params["approvalPolicy"])
					require.Equal(t, "auto_review", record.Params["approvalsReviewer"])
					require.Equal(t, "workspace-write", record.Params["sandbox"])
				} else {
					require.Equal(t, "never", record.Params["approvalPolicy"])
					require.NotContains(t, record.Params, "approvalsReviewer")
					require.Equal(t, "danger-full-access", record.Params["sandbox"])
				}
				if servers == nil || len(*servers) == 0 {
					require.NotContains(t, record.Params, "config", "omitted/empty lists do not disable native ambient servers")
					continue
				}
				require.Equal(t, map[string]any{
					"features.shell_tool":       false,
					"features.view_image":       false,
					"features.image_generation": false,
					"mcp_servers.local":         map[string]any{"command": "/mcp-server", "args": []any{"--stdio"}, "env": map[string]any{"TOKEN": "fixture-secret"}, "cwd": "/mcp-work"},
					"mcp_servers.remote":        map[string]any{"url": "https://example.invalid/mcp", "http_headers": map[string]any{"X-Mode": "fixture"}, "env_http_headers": map[string]any{"X-Token": "TOKEN"}, "bearer_token_env_var": "TOKEN"},
					"mcp_servers.literal":       map[string]any{"url": "http://127.0.0.1/mcp", "http_headers": map[string]any{"Authorization": "Bearer fixture-literal"}},
					"mcp_servers.file":          map[string]any{"url": "http://127.0.0.1/mcp", "http_headers": map[string]any{"Authorization": fileValues[len(methods)-1], "X-Mode": "from-file"}},
				}, record.Params["config"], "SDK emits only declared per-server overrides; native ambient fields remain provider-owned")
			}
			require.Equal(t, []string{"thread/start", "thread/resume", "thread/resume"}, methods)
		})
	}
}

type codexWireObservation struct {
	Method  string
	Tool    string
	Version string
	Auth    string
}

func TestCodexDriverMCPWireCallUsesInjectedConfig(t *testing.T) {
	authFile := filepath.Join(t.TempDir(), "wire.env")
	const openAuth = "Bearer fixture-wire-open"
	const resumeAuth = "Bearer fixture-wire-resume"
	writeAuth := func(value string) {
		t.Helper()
		require.NoError(t, os.WriteFile(authFile, []byte("MCP_AUTH='"+value+"'\n"), 0o600))
	}
	writeAuth(openAuth)

	var mu sync.Mutex
	var observed []codexWireObservation
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read wire request: %v", err)
			http.Error(w, "read request", http.StatusBadRequest)
			return
		}
		var request struct {
			Method string
			Params struct {
				Name string `json:"name"`
			}
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode wire request: %v", err)
			http.Error(w, "decode request", http.StatusBadRequest)
			return
		}
		version := r.Header.Get("MCP-Protocol-Version")
		if version != "2026-07-28" {
			t.Errorf("wire request version = %q", version)
		}
		if r.Header.Get("Mcp-Method") != request.Method {
			t.Errorf("wire method header %q does not match %q", r.Header.Get("Mcp-Method"), request.Method)
		}
		if request.Method == "tools/call" && (r.Header.Get("Mcp-Name") != "wire_probe" || request.Params.Name != "wire_probe") {
			t.Errorf("wire tools/call did not name wire_probe")
		}
		mu.Lock()
		observed = append(observed, codexWireObservation{
			Method: request.Method, Tool: request.Params.Name, Version: version, Auth: r.Header.Get("Authorization"),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch request.Method {
		case "server/discover":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","supportedVersions":["2026-07-28"],"serverInfo":{"name":"wire","version":"1"}}}`))
		case "tools/call":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","content":[{"type":"text","text":"wire ok"}],"structuredContent":{"probe":"codex-wire","ok":true}}}`))
		default:
			t.Errorf("unexpected wire method %q", request.Method)
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer endpoint.Close()

	driver, cwd, trace, openedID := newCodexMCPDriverTestPeer(t)
	servers := []runtime.MCPServer{{
		Name: "wire", Type: runtime.MCPTransportHTTP, URL: endpoint.URL,
		Headers: []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{
			FileKeyRef: &mcp.FileKeyRef{Path: authFile, Key: "MCP_AUTH"},
		}}},
	}}
	address := runtime.Address{Namespace: "one", SessionName: "wire"}
	spec := runtime.SessionSpec{Cwd: cwd, MCPServers: &servers}
	opened, err := driver.OpenSession(t.Context(), address, spec)
	require.NoError(t, err)
	*openedID = opened.SessionID
	require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
	*openedID = ""

	writeAuth(resumeAuth)
	resumed, err := driver.ResumeSession(t.Context(), opened.SessionID, address, spec)
	require.NoError(t, err)
	*openedID = resumed.SessionID
	require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
	*openedID = ""
	require.NoError(t, driver.Stop(t.Context()))

	mu.Lock()
	got := append([]codexWireObservation(nil), observed...)
	mu.Unlock()
	require.Equal(t, []codexWireObservation{
		{Method: "server/discover", Version: "2026-07-28", Auth: openAuth},
		{Method: "tools/call", Tool: "wire_probe", Version: "2026-07-28", Auth: openAuth},
		{Method: "server/discover", Version: "2026-07-28", Auth: resumeAuth},
		{Method: "tools/call", Tool: "wire_probe", Version: "2026-07-28", Auth: resumeAuth},
	}, got)

	raw, err := os.ReadFile(trace)
	require.NoError(t, err)
	type wireCall struct {
		Method            string
		Phase             string
		URL               string
		ProtocolVersion   string
		SupportedVersions []string `json:"supportedVersions"`
		Tool              string
		CredentialSHA256  string          `json:"credentialSha256"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	var calls []wireCall
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		var call wireCall
		if json.Unmarshal(line, &call) == nil && call.Method == "wire_call" {
			calls = append(calls, call)
		}
	}
	require.Len(t, calls, 2)
	fingerprint := func(value string) string {
		sum := sha256.Sum256([]byte(value))
		return hex.EncodeToString(sum[:])
	}
	for i, want := range []struct{ phase, credential string }{
		{"thread/start", openAuth}, {"thread/resume", resumeAuth},
	} {
		require.Equal(t, "wire_call", calls[i].Method)
		require.Equal(t, want.phase, calls[i].Phase)
		require.Equal(t, endpoint.URL, calls[i].URL)
		require.Equal(t, "2026-07-28", calls[i].ProtocolVersion)
		require.Equal(t, []string{"2026-07-28"}, calls[i].SupportedVersions)
		require.Equal(t, "wire_probe", calls[i].Tool)
		require.Equal(t, fingerprint(want.credential), calls[i].CredentialSHA256)
		require.JSONEq(t, `{"probe":"codex-wire","ok":true}`, string(calls[i].StructuredContent))
	}
}

func TestCodexDriverDisableSubagentsOnOpenResumeAndLoad(t *testing.T) {
	driver, cwd, trace, openedID := newCodexMCPDriverTestPeer(t)
	address := runtime.Address{Namespace: "one", SessionName: "tools"}
	spec := runtime.SessionSpec{Cwd: cwd, Tools: &runtime.ToolOptions{DisableSubagents: runtime.Bool(true)}}

	opened, err := driver.OpenSession(t.Context(), address, spec)
	*openedID = opened.SessionID
	require.NoError(t, err)
	require.Equal(t, agent.EffectiveTools{Elicitation: true}, opened.EffectiveTools)
	require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
	*openedID = ""

	resumed, err := driver.ResumeSession(t.Context(), opened.SessionID, address, spec)
	*openedID = resumed.SessionID
	require.NoError(t, err)
	require.Equal(t, opened.EffectiveTools, resumed.EffectiveTools)
	require.Equal(t, opened.Capabilities, resumed.Capabilities)
	require.NoError(t, driver.CloseSession(t.Context(), resumed.SessionID))
	*openedID = ""

	const loadID = "disable-subagents-load"
	*openedID = opened.SessionID
	require.NoError(t, driver.LoadSession(t.Context(), opened.SessionID, address, spec, loadID))
	require.NoError(t, driver.CloseSession(t.Context(), opened.SessionID))
	*openedID = ""
	require.NoError(t, driver.Stop(t.Context()))

	data, err := os.ReadFile(trace)
	require.NoError(t, err)
	var methods []string
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var record struct {
			Method string
			Params struct {
				Config map[string]any
			}
		}
		require.NoError(t, json.Unmarshal(line, &record))
		require.NotEqual(t, "config/read", record.Method)
		require.Equal(t, false, record.Params.Config["features.multi_agent"], record.Method)
		require.Equal(t, false, record.Params.Config["features.multi_agent_v2.enabled"], record.Method)
		methods = append(methods, record.Method)
	}
	require.Equal(t, []string{"thread/start", "thread/resume", "thread/resume"}, methods)
}

func TestCodexToolCapabilityFollowsHandshakeAndExplicitRequest(t *testing.T) {
	for _, test := range []struct {
		name         string
		experimental bool
		elicitation  bool
	}{
		{name: "explicitly disabled", experimental: true, elicitation: false},
		{name: "enabled request degrades", experimental: false, elicitation: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver, cwd, trace, openedID := newCodexMCPDriverTestPeer(t, test.experimental)
			core, err := driver.Start(t.Context())
			require.NoError(t, err)
			require.Equal(t, test.experimental, core.Supports(agent.CapabilityToolElicitation))
			require.True(t, core.Supports(agent.CapabilityToolRestrictLocal))
			core.Tools.RestrictLocal = false
			next, err := driver.Start(t.Context())
			require.NoError(t, err)
			require.True(t, next.Supports(agent.CapabilityToolRestrictLocal))

			session, err := driver.OpenSession(t.Context(), runtime.Address{Namespace: "one", SessionName: "tools"}, runtime.SessionSpec{
				Cwd: cwd, Tools: &runtime.ToolOptions{Elicitation: &test.elicitation},
			})
			require.NoError(t, err)
			*openedID = session.SessionID
			require.Equal(t, agent.EffectiveTools{}, session.EffectiveTools)
			require.False(t, session.Capabilities.Supports(agent.CapabilityToolElicitation))
			require.True(t, session.Capabilities.Supports(agent.CapabilityElicitationForm))
			require.True(t, session.Capabilities.Supports(agent.CapabilityElicitationURL))
			params := waitCodexPeerTrace(t, trace, "thread/start")["params"].(map[string]any)
			require.Equal(t, map[string]any{"tools.experimental_request_user_input.enabled": false}, params["config"])
		})
	}
}

func TestCodexDriverRejectsInvalidMCPBeforeNativeOpenResumeAndLoad(t *testing.T) {
	address := runtime.Address{Namespace: "one", SessionName: "mcp"}
	for name, server := range map[string]runtime.MCPServer{
		"unsupported SSE": {Name: "remote", Type: runtime.MCPTransportSSE, URL: "https://example.invalid/mcp"},
		"missing secret":  {Name: "local", Type: runtime.MCPTransportStdio, Command: "/mcp-server", Env: []mcp.NamedValue{mcp.Literal("TOKEN", "${MISSING_TOKEN}")}},
	} {
		t.Run(name, func(t *testing.T) {
			driver, cwd, trace, openedID := newCodexMCPDriverTestPeer(t)
			servers := []runtime.MCPServer{server}
			spec := runtime.SessionSpec{Cwd: cwd, MCPServers: &servers}
			opened, openErr := driver.OpenSession(t.Context(), address, spec)
			*openedID = opened.SessionID
			resumed, resumeErr := driver.ResumeSession(t.Context(), "native-thread", address, spec)
			t.Cleanup(func() {
				if resumed.SessionID != "" && resumed.SessionID != opened.SessionID {
					cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					assert.NoError(t, driver.CloseSession(cleanup, resumed.SessionID), "cleanup must release the unexpectedly resumed session")
				}
			})
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				// Preflight rejection can leave no load; accept only that exact absence.
				if cancelErr := driver.CancelHistoryLoad(cleanup, "native-thread", "invalid-mcp-load"); cancelErr != nil &&
					(!errors.Is(cancelErr, runtime.ErrFailedPrecondition) || cancelErr.Error() != runtime.FailedPrecondition("original native load unavailable").Error()) {
					t.Errorf("release attempted rejected history load: %v", cancelErr)
				}
			})
			loadErr := driver.LoadSession(t.Context(), "native-thread", address, spec, "invalid-mcp-load")
			for _, err := range []error{openErr, resumeErr, loadErr} {
				if server.Type == runtime.MCPTransportSSE {
					var public *runtime.OperationError
					require.ErrorAs(t, err, &public)
					require.Equal(t, "unsupported", public.Code)
					require.Equal(t, "mcp_transport_unsupported", public.Reason)
				} else {
					require.ErrorIs(t, err, runtime.ErrInvalidArgument)
					require.ErrorContains(t, err, "MISSING_TOKEN")
				}
			}
			require.NoFileExists(t, trace, "MCP validation must precede native thread/start or thread/resume")
		})
	}
}

func newCodexMCPDriverTestPeer(t *testing.T, experimental ...bool) (*Driver, string, string, *string) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	cwd := t.TempDir()
	trace := filepath.Join(t.TempDir(), "peer.jsonl")
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[mcp_servers.ambient]\ncommand = \"/ambient\"\n"), 0o600))
	created, err := (Factory{RecoveryDir: t.TempDir()}).New("agent", runtime.Config{
		"executable": executable, "args": []string{"-test.run=^TestCodexDriverTestPeer$", "app-server"},
		"env": testpeer.RuntimeEnv(map[string]string{
			"MASS_CODEX_DRIVER_PEER": "1", "MASS_CODEX_DRIVER_TRACE": trace, "MASS_CODEX_DRIVER_ARGS": trace + ".args",
			"MASS_CODEX_DRIVER_CWD": cwd, "MASS_CODEX_DRIVER_WIRE": "wire", "CODEX_HOME": home, "HOME": t.TempDir(), "TMPDIR": t.TempDir(),
			"TOKEN": "fixture-secret",
		}),
	})
	require.NoError(t, err)
	driver := created.(*Driver)
	if len(experimental) > 0 {
		provider := agentcodex.New(agentcodex.Config{Stdio: sdk.StdioOptions{Executable: executable, Args: driver.options.Args, Env: driver.options.LaunchEnvironment(driver.environment, "codex"), Initialize: ct.InitializeParams{ClientInfo: ct.ClientInfo{Name: "mass-config-test", Version: "2"}, Capabilities: ct.Some(ct.InitializeCapabilities{ExperimentalAPI: ct.Some(experimental[0])})}}})
		driver.provider = provider
		driver.nativeClient = func() (codexReadClient, error) { return provider.NativeClient() }
	}
	stream, err := driver.Events()
	require.NoError(t, err)
	readCtx, stopRead := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	var openedID string
	t.Cleanup(func() {
		if openedID != "" {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			assert.NoError(t, driver.CloseSession(cleanup, openedID), "cleanup must release the native session")
			cancel()
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		assert.NoError(t, driver.Stop(cleanup), "cleanup must release the provider even if session close failed")
		cancel()
		stopRead()
		select {
		case <-readDone:
		case <-time.After(time.Second):
			t.Error("MCP event reader cleanup did not finish")
		}
	})
	go func() {
		defer close(readDone)
		for {
			if _, err := stream.Next(readCtx); err != nil {
				return
			}
		}
	}()
	_, err = driver.Start(t.Context())
	require.NoError(t, err)
	return driver, cwd, trace, &openedID
}

func waitCodexPeerTrace(t *testing.T, path, method string) map[string]any {
	t.Helper()
	var found map[string]any
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		for line := range bytes.SplitSeq(data, []byte{'\n'}) {
			var entry map[string]any
			if json.Unmarshal(line, &entry) == nil && entry["method"] == method {
				found = entry
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	return found
}
