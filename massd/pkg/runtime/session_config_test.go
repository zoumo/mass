package runtime_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestMCPServerSDKServerMapsAndCopiesConfiguration(t *testing.T) {
	server := runtime.MCPServer{
		Name:              "remote",
		Type:              runtime.MCPTransportHTTP,
		Args:              []string{"--unused"},
		Env:               []mcp.NamedValue{mcp.Literal("ENV_TOKEN", "${ENV_TOKEN}")},
		URL:               "https://example.invalid/mcp",
		Headers:           []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}")},
		EnvHeaders:        map[string]string{"X-API-Key": "API_KEY"},
		BearerTokenEnvVar: "TOKEN",
	}

	converted := server.SDKServer()
	require.Equal(t, mcp.Server{
		Name:              "remote",
		Transport:         mcp.TransportHTTP,
		Args:              []string{"--unused"},
		Env:               []mcp.NamedValue{mcp.Literal("ENV_TOKEN", "${ENV_TOKEN}")},
		URL:               "https://example.invalid/mcp",
		Headers:           []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}")},
		EnvHeaders:        map[string]string{"X-API-Key": "API_KEY"},
		BearerTokenEnvVar: "TOKEN",
	}, converted)

	converted.Args[0] = "--changed"
	*converted.Env[0].Value = "changed"
	*converted.Headers[0].Value = "changed"
	converted.EnvHeaders["X-API-Key"] = "changed"
	require.Equal(t, []string{"--unused"}, server.Args)
	require.Equal(t, "${ENV_TOKEN}", *server.Env[0].Value)
	require.Equal(t, "Bearer ${TOKEN}", *server.Headers[0].Value)
	require.Equal(t, "API_KEY", server.EnvHeaders["X-API-Key"])
}

func TestValidateSessionDefaults(t *testing.T) {
	servers := []runtime.MCPServer{{
		Name:    "runtime",
		Type:    "stdio",
		Command: "/mcp-server",
		Args:    []string{"--mode", "strict"},
		Env:     []mcp.NamedValue{mcp.Literal("TOKEN", "${TOKEN}")},
	}}
	defaults := runtime.SessionDefaults{
		Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(false)},
		MCPServers: &servers,
	}
	err := defaults.Validate()
	require.NoError(t, err)
	require.False(t, *defaults.Tools.Elicitation)
	require.NotNil(t, defaults.MCPServers)
	require.Equal(t, "runtime", (*defaults.MCPServers)[0].Name)
	require.Equal(t, []string{"--mode", "strict"}, (*defaults.MCPServers)[0].Args)
}

func TestValidateSessionDefaultsRejectsInvalidServers(t *testing.T) {
	for _, servers := range [][]runtime.MCPServer{
		{{Type: "stdio", Command: "/one"}},
		{{Name: "one", Type: "stdio"}},
		{
			{Name: "same", Type: "stdio", Command: "/one"},
			{Name: "same", Type: "stdio", Command: "/two"},
		},
		{{Name: "one", Type: "websocket", URL: "https://example.invalid"}},
	} {
		err := (runtime.SessionDefaults{MCPServers: &servers}).Validate()
		require.Error(t, err)
	}
}

func TestValidateMCPServersRejectsUnsafeRemoteConfiguration(t *testing.T) {
	for _, test := range []struct {
		name   string
		server runtime.MCPServer
		want   string
	}{
		{
			name:   "plaintext remote",
			server: runtime.MCPServer{Name: "remote", Type: "http", URL: "http://example.invalid/mcp"},
			want:   "non-loopback http",
		},
		{
			name:   "url credentials",
			server: runtime.MCPServer{Name: "remote", Type: "http", URL: "https://user:secret@example.invalid/mcp"},
			want:   "url without credentials",
		},
		{
			name:   "literal env token",
			server: runtime.MCPServer{Name: "local", Type: "stdio", Command: "/mcp", Env: []mcp.NamedValue{mcp.Literal("GITHUB_TOKEN", "literal-token")}},
			want:   `env "GITHUB_TOKEN" must reference a secret`,
		},
		{
			name:   "invalid env header name",
			server: runtime.MCPServer{Name: "remote", Type: "http", URL: "https://example.invalid/mcp", EnvHeaders: map[string]string{"Authorization": "TOKEN=bad"}},
			want:   "must name an environment variable",
		},
		{
			name:   "sse bearer reference",
			server: runtime.MCPServer{Name: "events", Type: "sse", URL: "https://example.invalid/sse", BearerTokenEnvVar: "TOKEN"},
			want:   "sse does not allow envHeaders or bearerTokenEnvVar",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			servers := []runtime.MCPServer{test.server}
			require.ErrorContains(t, runtime.ValidateMCPServers(servers), test.want)
		})
	}
}

func TestValidateMCPServersAcceptsSafeRemoteConfiguration(t *testing.T) {
	for _, server := range []runtime.MCPServer{
		{
			Name:    "remote",
			Type:    "http",
			URL:     "https://example.invalid/mcp",
			Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}"), mcp.Literal("Content-Type", "application/json")},
			EnvHeaders: map[string]string{
				"X-API-Key": "API_KEY",
			},
			BearerTokenEnvVar: "TOKEN",
		},
		{Name: "literal", Type: "http", URL: "https://example.invalid/mcp", Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer literal-token")}},
		{Name: "local", Type: "http", URL: "http://127.0.0.1:8080/mcp"},
		{Name: "local6", Type: "http", URL: "http://[::1]:8080/mcp"},
		{Name: "local-name", Type: "http", URL: "http://localhost:8080/mcp"},
		{Name: "events", Type: "sse", URL: "https://example.invalid/sse", Headers: []mcp.NamedValue{mcp.Literal("Authorization", "${TOKEN}")}},
	} {
		require.NoError(t, runtime.ValidateMCPServers([]runtime.MCPServer{server}))
	}
}

func TestResolveSessionSpecClonesAndMergesDisableSubagents(t *testing.T) {
	for _, defaultValue := range []bool{false, true} {
		defaults := runtime.SessionDefaults{Tools: &runtime.ToolOptions{DisableSubagents: runtime.Bool(defaultValue)}}
		override := runtime.Bool(!defaultValue)
		spec := runtime.SessionSpec{Tools: &runtime.ToolOptions{DisableSubagents: override}}
		inherited := defaults.ResolveSessionSpec(runtime.SessionSpec{Tools: &runtime.ToolOptions{}})
		overridden := defaults.ResolveSessionSpec(spec)

		*defaults.Tools.DisableSubagents = !defaultValue
		*override = defaultValue
		require.Equal(t, defaultValue, inherited.SDKOpenOptions().Tools.DisableSubagents)
		require.Equal(t, !defaultValue, overridden.SDKOpenOptions().Tools.DisableSubagents)
		require.Equal(t, defaultValue, *inherited.Tools.DisableSubagents)
		require.Equal(t, !defaultValue, *overridden.Tools.DisableSubagents)
	}
}

func TestResolveSessionSpecMergesToolsByFieldAndMCPServersByName(t *testing.T) {
	defaultElicitation := runtime.Bool(false)
	defaultServers := []runtime.MCPServer{
		{Name: "runtime", Type: "http", URL: "https://example.invalid/runtime"},
		{Name: "shared", Type: "http", URL: "https://example.invalid/shared"},
	}
	defaults := runtime.SessionDefaults{
		Tools:      &runtime.ToolOptions{Elicitation: defaultElicitation},
		MCPServers: &defaultServers,
	}

	inherited := defaults.ResolveSessionSpec(runtime.SessionSpec{Cwd: "/work"})
	require.False(t, *inherited.Tools.Elicitation)
	require.Equal(t, defaultServers, *inherited.MCPServers)

	overrides := []runtime.MCPServer{
		{Name: "runtime", Type: "stdio", Command: "/session-runtime"},
		{Name: "session", Type: "http", URL: "https://example.invalid/session"},
	}
	overridden := defaults.ResolveSessionSpec(runtime.SessionSpec{
		Cwd:        "/work",
		Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(true)},
		MCPServers: &overrides,
	})
	require.True(t, *overridden.Tools.Elicitation)
	require.Equal(t, []runtime.MCPServer{
		{Name: "runtime", Type: "stdio", Command: "/session-runtime"},
		{Name: "shared", Type: "http", URL: "https://example.invalid/shared"},
		{Name: "session", Type: "http", URL: "https://example.invalid/session"},
	}, *overridden.MCPServers)

	emptyTools := defaults.ResolveSessionSpec(runtime.SessionSpec{
		Cwd:   "/work",
		Tools: &runtime.ToolOptions{},
	})
	require.False(t, *emptyTools.Tools.Elicitation)
	require.Equal(t, defaultServers, *emptyTools.MCPServers)

	empty := []runtime.MCPServer{}
	emptyMCPSession := defaults.ResolveSessionSpec(runtime.SessionSpec{Cwd: "/work", MCPServers: &empty})
	require.Equal(t, defaultServers, *emptyMCPSession.MCPServers)

	(*defaults.MCPServers)[0].Name = "mutated"
	(*defaultElicitation) = true
	require.False(t, *inherited.Tools.Elicitation)
	require.Equal(t, "runtime", (*inherited.MCPServers)[0].Name)
}

func TestMergeSessionMCPServersTreatsSessionEmptyAsNoOverride(t *testing.T) {
	empty := []runtime.MCPServer{}
	require.Nil(t, runtime.MergeSessionMCPServers(nil, nil))

	explicitEmpty := runtime.MergeSessionMCPServers(nil, &empty)
	require.Nil(t, explicitEmpty)

	defaultEmpty := runtime.MergeSessionMCPServers(&empty, nil)
	require.NotNil(t, defaultEmpty)
	require.Empty(t, *defaultEmpty)

	overriddenEmpty := runtime.MergeSessionMCPServers(&empty, &empty)
	require.NotNil(t, overriddenEmpty)
	require.Empty(t, *overriddenEmpty)
}

func TestResolveMCPServersReadsLocalAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.env")
	require.NoError(t, os.WriteFile(path, []byte("AUTH='fixture'\n"), 0o600))
	reference := &mcp.FileKeyRef{Path: path, Key: "AUTH"}
	servers := []runtime.MCPServer{{
		Name: "remote", Type: "http", URL: "http://127.0.0.1/mcp",
		Headers: []mcp.NamedValue{{Name: "Authorization", ValueFrom: &mcp.ValueSource{FileKeyRef: reference}}},
	}}
	require.NoError(t, runtime.ValidateMCPServers(servers))
	resolved, err := runtime.ResolveMCPServers(servers)
	require.NoError(t, err)
	require.Equal(t, []mcp.NamedValue{mcp.Literal("Authorization", "fixture")}, resolved[0].Headers)
	for _, path := range []string{"auth.env", filepath.Join(dir, "missing.env")} {
		reference.Path = path
		_, err := runtime.ResolveMCPServers(servers)
		require.Error(t, err)
		require.NotContains(t, err.Error(), dir)
	}
}
