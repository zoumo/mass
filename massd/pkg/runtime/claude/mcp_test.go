package claude

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/mcp"
	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestClaudeMCPConfigurationMapping(t *testing.T) {
	servers := []runtime.MCPServer{
		{
			Name:    "local",
			Type:    "stdio",
			Command: "/mcp-server",
			Args:    []string{"--stdio"},
			Env:     []mcp.NamedValue{mcp.Literal("TOKEN", "${TOKEN}")},
		},
		{
			Name:    "remote",
			Type:    "http",
			URL:     "https://example.invalid/http",
			Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}")},
		},
	}
	process := claudeMCPSnapshot(t, "TOKEN=secret-value")
	converted, err := claudeMCPServers(&servers, process)
	require.NoError(t, err)
	require.Len(t, converted.servers, 2)
	require.Equal(t, mcp.TransportStdio, converted.servers[0].Transport)
	require.Equal(t, mcp.TransportHTTP, converted.servers[1].Transport)
	require.Equal(t, "${TOKEN}", *converted.servers[0].Env[0].Value)
	require.Equal(t, "Bearer ${TOKEN}", *converted.servers[1].Headers[0].Value)
}

func TestClaudeMCPEmptyAndAbsentListsAreSDKEquivalent(t *testing.T) {
	empty := []runtime.MCPServer{}
	converted, err := claudeMCPServers(&empty, processenv.Snapshot{})
	require.NoError(t, err)
	require.Empty(t, converted.servers)
	converted, err = claudeMCPServers(nil, processenv.Snapshot{})
	require.NoError(t, err)
	require.Nil(t, converted.servers)
}

func TestClaudeMCPRejectsSSEBeforeNativeEffects(t *testing.T) {
	servers := []runtime.MCPServer{{Name: "events", Type: "sse", URL: "https://example.invalid/sse"}}
	_, err := claudeMCPServers(&servers, processenv.Snapshot{})
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "unsupported", public.Code)
}

func TestClaudeMCPConfigurationRejectsCodexOnlyFields(t *testing.T) {
	for _, server := range []runtime.MCPServer{
		{Name: "local", Type: "stdio", Command: "/mcp-server", Cwd: "/work"},
		{Name: "remote", Type: "http", URL: "https://example.invalid/mcp", EnvHeaders: map[string]string{"X-Token": "TOKEN"}},
		{Name: "remote", Type: "http", URL: "https://example.invalid/mcp", BearerTokenEnvVar: "TOKEN"},
	} {
		servers := []runtime.MCPServer{server}
		_, err := claudeMCPServers(&servers, processenv.Snapshot{})
		require.Error(t, err)
		var public *runtime.OperationError
		require.ErrorAs(t, err, &public)
		require.Equal(t, "unsupported", public.Code)
	}
}

func TestClaudeMCPConfigurationClassifiesPublicValidation(t *testing.T) {
	servers := []runtime.MCPServer{{
		Type:    "stdio",
		Command: "/mcp-server",
	}}
	_, err := claudeMCPServers(&servers, processenv.Snapshot{})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
}

func TestClaudeMCPEnvironmentReferencesFailBeforeOpen(t *testing.T) {
	for _, test := range []struct {
		name  string
		env   []string
		value string
	}{
		{name: "missing", value: "Bearer ${MISSING}"},
		{name: "empty", env: []string{"TOKEN="}, value: "Bearer ${TOKEN}"},
		{name: "unresolved", env: []string{"TOKEN=sensitive-value"}, value: "Bearer ${TOKEN:-fallback}"},
	} {
		t.Run(test.name, func(t *testing.T) {
			servers := []runtime.MCPServer{{
				Name:    "remote",
				Type:    "http",
				URL:     "https://example.invalid/mcp",
				Headers: []mcp.NamedValue{mcp.Literal("Authorization", test.value)},
			}}
			_, err := claudeMCPServers(&servers, claudeMCPSnapshot(t, test.env...))
			require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			require.NotContains(t, err.Error(), "sensitive-value")
		})
	}
}

func TestClaudeMCPStdioEnvReferenceFailsBeforeOpen(t *testing.T) {
	servers := []runtime.MCPServer{{
		Name:    "local",
		Type:    "stdio",
		Command: "/mcp-server",
		Env:     []mcp.NamedValue{mcp.Literal("TOKEN", "${MISSING}")},
	}}
	_, err := claudeMCPServers(&servers, processenv.Snapshot{})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	require.NotContains(t, err.Error(), "${MISSING}")
}

func TestClaudeMCPResolvedHeaderRejectsNewlines(t *testing.T) {
	for _, value := range []string{"a\rb", "a\nb", "a\r\nb"} {
		servers := []runtime.MCPServer{{
			Name:    "remote",
			Type:    "http",
			URL:     "https://example.invalid/mcp",
			Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}")},
		}}
		_, err := claudeMCPServers(&servers, claudeMCPSnapshot(t, "TOKEN="+value))
		require.ErrorIs(t, err, runtime.ErrInvalidArgument)
		require.NotContains(t, err.Error(), value)
	}
}

func TestClaudeMCPSecretReferenceRejectedBeforeNativeOpen(t *testing.T) {
	driver, err := (Factory{}).New("agent", runtime.Config{"launch": map[string]any{
		"executable": "/nonexistent/claude",
	}})
	require.NoError(t, err)
	_, err = driver.Start(t.Context())
	require.NoError(t, err)

	servers := []runtime.MCPServer{{
		Name:    "remote",
		Type:    "http",
		URL:     "https://example.invalid/mcp",
		Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${MISSING}")},
	}}
	_, err = driver.NewSession(runtime.Address{Namespace: "one", SessionName: "session"}).Open(t.Context(), runtime.OpenRequest{Spec: runtime.SessionSpec{
		Cwd: "/work", MCPServers: &servers,
	}})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
}

func TestClaudeSessionDefaultsAreNotRuntimeConfig(t *testing.T) {
	config := runtime.Config{"launch": map[string]any{
		"executable": "/agent",
		"tools":      map[string]any{"elicitation": false},
	}}
	require.ErrorContains(t, (Factory{}).Validate(config), `unknown process config "tools"`)
}

func TestClaudeMCPRejectsInterpolationInFileValues(t *testing.T) {
	const sensitive = "fixture-${DO_NOT_EXPAND}"
	authFile := filepath.Join(t.TempDir(), "auth.env")
	require.NoError(t, os.WriteFile(authFile, []byte("MCP_AUTH='"+sensitive+"'\n"), 0o600))
	servers := []runtime.MCPServer{{
		Name: "file", Type: runtime.MCPTransportHTTP, URL: "http://127.0.0.1/mcp",
		Headers: []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{FileKeyRef: &mcp.FileKeyRef{Path: authFile, Key: "MCP_AUTH"}}}},
	}}
	_, err := claudeMCPServers(&servers, processenv.Snapshot{})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	require.ErrorContains(t, err, "file-backed header contains Claude interpolation syntax")
	require.NotContains(t, err.Error(), sensitive)
}

func claudeMCPSnapshot(t *testing.T, entries ...string) processenv.Snapshot {
	t.Helper()
	snapshot, err := (processenv.Declaration{}).Resolve(append([]string{}, entries...))
	require.NoError(t, err)
	return snapshot
}
