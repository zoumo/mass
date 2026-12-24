package server

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestLoadConfigFeaturesCodeModeCoreTools(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "core.yaml")
	t.Run("default false", func(t *testing.T) {
		cfg, err := LoadComposeConfig(configPath, strings.NewReader("{}"))
		require.NoError(t, err)
		require.False(t, cfg.Features.CodeModeCoreTools)
	})
	t.Run("empty features mapping", func(t *testing.T) {
		cfg, err := LoadComposeConfig(configPath, strings.NewReader("features: {}\n"))
		require.NoError(t, err)
		require.False(t, cfg.Features.CodeModeCoreTools)
	})
	t.Run("explicit true", func(t *testing.T) {
		cfg, err := LoadComposeConfig(configPath, strings.NewReader("features:\n  codeModeCoreTools: true\n"))
		require.NoError(t, err)
		require.True(t, cfg.Features.CodeModeCoreTools)
	})
	t.Run("explicit false", func(t *testing.T) {
		cfg, err := LoadComposeConfig(configPath, strings.NewReader("features:\n  codeModeCoreTools: false\n"))
		require.NoError(t, err)
		require.False(t, cfg.Features.CodeModeCoreTools)
	})
	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{"null features", "features: null\n", "features must be a mapping"},
		{"non-mapping features", "features: true\n", "features must be a mapping"},
		{"list features", "features: []\n", "features must be a mapping"},
		{"unknown field", "features:\n  unknownFlag: true\n", "unknown field"},
		{"duplicate features case-insensitive", "features:\n  codeModeCoreTools: true\nFeatures:\n  codeModeCoreTools: false\n", "duplicate features"},
		{"duplicate field case-insensitive", "features:\n  codeModeCoreTools: true\n  codemodecoretools: false\n", "duplicate field"},
		{"string value", "features:\n  codeModeCoreTools: \"true\"\n", "must be a boolean"},
		{"integer value", "features:\n  codeModeCoreTools: 1\n", "must be a boolean"},
		{"null value", "features:\n  codeModeCoreTools: null\n", "must be a boolean"},
		{"mapping value", "features:\n  codeModeCoreTools: {}\n", "must be a boolean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadComposeConfig(configPath, strings.NewReader(tc.yaml))
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestMCPBridgeTokenCredentialsAndIsolation(t *testing.T) {
	cfg := testStoreConfig(t)
	require.NoError(t, os.MkdirAll(cfg.DataDir, 0o700))

	creds, err := cfg.loadCredentials(true)
	require.NoError(t, err)
	require.NotEmpty(t, creds.mcpBridgeToken)
	require.NotEqual(t, creds.adminToken, creds.mcpBridgeToken)
	require.NotEqual(t, creds.triggerToken, creds.mcpBridgeToken)

	info, err := os.Stat(cfg.MCPBridgeTokenPath())
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	reloaded, err := cfg.loadCredentials(false)
	require.NoError(t, err)
	require.Equal(t, creds.mcpBridgeToken, reloaded.mcpBridgeToken)

	require.Error(t, cfg.CheckUpstreamToken(creds.mcpBridgeToken, creds.triggerToken))

	// Collision with admin.token is rejected.
	colliding := testStoreConfig(t)
	require.NoError(t, os.MkdirAll(colliding.credentialsPath(), 0o700))
	const shared = "shared-credential-value-at-least-32-bytes-long"
	require.NoError(t, os.WriteFile(colliding.AdminTokenPath(), []byte(shared+"\n"), 0o600))
	require.NoError(t, os.WriteFile(colliding.MCPBridgeTokenPath(), []byte(shared+"\n"), 0o600))
	_, err = colliding.loadCredentials(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "distinct tokens")

	// Collision with triggers.token is rejected.
	collidingTrigger := testStoreConfig(t)
	require.NoError(t, os.MkdirAll(collidingTrigger.credentialsPath(), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(collidingTrigger.credentialsPath(), triggerTokenFile), []byte(shared+"\n"), 0o600))
	require.NoError(t, os.WriteFile(collidingTrigger.MCPBridgeTokenPath(), []byte(shared+"\n"), 0o600))
	_, err = collidingTrigger.loadCredentials(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "distinct tokens")

	// Collision with external massd token is rejected.
	collidingExternal := testStoreConfig(t)
	collidingExternal.Massd = &MassdConfig{token: shared}
	require.NoError(t, os.MkdirAll(collidingExternal.credentialsPath(), 0o700))
	require.NoError(t, os.WriteFile(collidingExternal.MCPBridgeTokenPath(), []byte(shared+"\n"), 0o600))
	_, err = collidingExternal.loadCredentials(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "distinct from role MCP and external MASS credentials")

	// Role token prefix cap_ is rejected.
	rolePrefixed := testStoreConfig(t)
	require.NoError(t, os.MkdirAll(rolePrefixed.credentialsPath(), 0o700))
	require.NoError(t, os.WriteFile(rolePrefixed.MCPBridgeTokenPath(), []byte("cap_fake-role-token-value-with-enough-entropy\n"), 0o600))
	_, err = rolePrefixed.loadCredentials(true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "distinct from role MCP and external MASS credentials")

	// ReadTriggerToken succeeds on pre-upgrade dataDir without mcp-bridge.token.
	preUpgrade := testStoreConfig(t)
	require.NoError(t, os.MkdirAll(preUpgrade.credentialsPath(), 0o700))
	const adminTok = "pre-upgrade-admin-token-at-least-32-bytes-long"
	const triggerTok = "pre-upgrade-trigger-token-at-least-32-bytes-long"
	require.NoError(t, os.WriteFile(preUpgrade.AdminTokenPath(), []byte(adminTok+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(preUpgrade.credentialsPath(), triggerTokenFile), []byte(triggerTok+"\n"), 0o600))
	gotTrigger, err := preUpgrade.ReadTriggerToken()
	require.NoError(t, err)
	require.Equal(t, triggerTok, gotTrigger)
	_, statErr := os.Stat(preUpgrade.MCPBridgeTokenPath())
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// When mcp-bridge.token does exist, read-only loadCredentials(false) still validates it.
	require.NoError(t, os.WriteFile(preUpgrade.MCPBridgeTokenPath(), []byte(triggerTok+"\n"), 0o600))
	_, err = preUpgrade.ReadTriggerToken()
	require.Error(t, err)
	require.Contains(t, err.Error(), "distinct tokens")

	// responseJSON redacts mcpBridgeToken.
	store, err := OpenStore(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	srv := &Server{store: store, config: cfg, credentials: creds}
	body, err := srv.responseJSON(t.Context(), map[string]string{"echo": creds.mcpBridgeToken})
	require.NoError(t, err)
	require.NotContains(t, body, creds.mcpBridgeToken)
	require.Contains(t, body, "[redacted]")
}

func TestMCPBridgeOriginAndAtomicUpdate(t *testing.T) {
	isolateHostEnv(t, t.TempDir())
	for _, tc := range []struct {
		name        string
		externalURL string
		addr        net.Addr
		want        string
	}{
		{"loopback ipv4", "", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 24371}, "http://127.0.0.1:24371"},
		{"wildcard ipv4", "", &net.TCPAddr{IP: net.IPv4zero, Port: 24372}, "http://127.0.0.1:24372"},
		{"wildcard ipv6", "", &net.TCPAddr{IP: net.IPv6unspecified, Port: 24373}, "http://[::1]:24373"},
		{"loopback ipv6", "", &net.TCPAddr{IP: net.IPv6loopback, Port: 24374}, "http://[::1]:24374"},
		{"external url overrides listener", "https://core.example.com/", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 24375}, "https://core.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testStoreConfig(t)
			cfg.ExternalURL = tc.externalURL
			require.NoError(t, os.MkdirAll(cfg.DataDir, 0o700))

			require.NoError(t, cfg.writeMCPBridgeConfig(tc.addr))
			info, err := os.Stat(cfg.MCPBridgeConfigPath())
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

			raw, err := os.ReadFile(cfg.MCPBridgeConfigPath())
			require.NoError(t, err)
			var bridge mcppkg.BridgeConfig
			require.NoError(t, json.Unmarshal(raw, &bridge))
			require.Equal(t, tc.want, bridge.CoreURL)
			require.True(t, filepath.IsAbs(bridge.TokenFile))
			require.Equal(t, cfg.MCPBridgeTokenPath(), bridge.TokenFile)
		})
	}

	// Verify StartWithContext writes mcp-bridge.json and updates it when Core restarts on a new port.
	firstListener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port1 := firstListener.Addr().String()
	require.NoError(t, firstListener.Close())

	secondListener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port2 := secondListener.Addr().String()
	require.NoError(t, secondListener.Close())

	dir := t.TempDir()
	extToken := filepath.Join(dir, "external.token")
	require.NoError(t, os.WriteFile(extToken, []byte("external-massd-token-at-least-32-bytes-long\n"), 0o600))
	cfg := testStoreConfig(t)
	cfg.Massd = &MassdConfig{Endpoint: "ws://127.0.0.1:1/jsonrpc", TokenFile: extToken}
	cfg.Listen = port1

	s1, err := StartWithContext(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	bridgePath := cfg.MCPBridgeConfigPath()
	readBridge := func() mcppkg.BridgeConfig {
		t.Helper()
		info, err := os.Stat(bridgePath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		raw, err := os.ReadFile(bridgePath)
		require.NoError(t, err)
		var bridge mcppkg.BridgeConfig
		require.NoError(t, json.Unmarshal(raw, &bridge))
		return bridge
	}
	b1 := readBridge()
	require.Equal(t, "http://"+port1, b1.CoreURL)
	require.Equal(t, cfg.MCPBridgeTokenPath(), b1.TokenFile)
	require.NoError(t, s1.Shutdown(t.Context()))

	cfg.Listen = port2
	s2, err := StartWithContext(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, s2.Shutdown(ctx))
	})
	b2 := readBridge()
	require.Equal(t, "http://"+port2, b2.CoreURL)
	require.Equal(t, cfg.MCPBridgeTokenPath(), b2.TokenFile)
}

func TestCodeModeSessionSpecMatrixAndMismatchReason(t *testing.T) {
	remote := &RemoteComputerConfig{
		CUA: CUAConfig{RelayURL: "https://relay.example.com", Auth: CUAAuthConfig{Mode: "static"}},
	}
	for _, codeMode := range []bool{false, true} {
		for _, withRemote := range []bool{false, true} {
			cfg := testStoreConfig(t)
			cfg.ExternalURL = "https://core.example.com"
			cfg.Features.CodeModeCoreTools = codeMode
			if withRemote {
				cfg.RemoteComputer = remote
			}
			for _, role := range []string{"router", "issue", "ticket"} {
				b := sessionpkg.SessionBinding{
					ID: role + "-b", Role: role, OwnerID: role + "-owner", IssueID: "issue-1", TicketID: "ticket-1",
					Namespace: "ns", Name: role, Generation: 1, RuntimeRef: "codex", Workspace: "/tmp/ws",
				}
				spec, err := makeSpec(cfg, b)
				require.NoError(t, err)
				require.True(t, cfg.matchesSessionTools(b, spec))

				// Verify JSON round-trip preserves empty non-nil MCPServers slice.
				encoded, err := json.Marshal(spec)
				require.NoError(t, err)
				var decoded resource.SessionSpec
				require.NoError(t, json.Unmarshal(encoded, &decoded))
				require.True(t, cfg.matchesSessionTools(b, decoded))

				var names []string
				for _, srv := range *spec.MCPServers {
					names = append(names, srv.Name)
				}
				var want []string
				if !codeMode {
					want = append(want, "superagent-"+role)
				}
				if withRemote && cuaRole(role) {
					want = append(want, cuaMCPName)
				}
				require.Equal(t, want, names)
				if len(want) == 0 {
					require.NotNil(t, *spec.MCPServers)
				}

				restrictLocal := spec.Tools != nil && spec.Tools.RestrictLocal != nil && *spec.Tools.RestrictLocal
				require.Equal(t, withRemote, restrictLocal)

				basePrompt := bindingSystemPrompt(b)
				require.Contains(t, spec.SystemPrompt, basePrompt)
				if codeMode {
					require.Contains(t, spec.SystemPrompt, mcppkg.BridgeServerName)
					require.Contains(t, spec.SystemPrompt, "search_tools")
					require.Contains(t, spec.SystemPrompt, "describe")
					require.Contains(t, spec.SystemPrompt, "execute")
					require.True(t, hasCodeModePrompt(spec.SystemPrompt))
				} else {
					require.False(t, hasCodeModePrompt(spec.SystemPrompt))
					require.NotContains(t, spec.SystemPrompt, codeModePromptHeading)
				}

				// Flipping codeModeCoreTools reports code_mode_configuration_changed.
				flipped := cfg
				flipped.Features.CodeModeCoreTools = !codeMode
				require.False(t, flipped.matchesSessionTools(b, spec))
				require.Equal(t, codeModeConfigurationChanged, flipped.sessionToolsMismatchReason(b, spec))

				// Flipping only RemoteComputer keeps remote_computer_configuration_changed.
				remoteFlipped := cfg
				if withRemote {
					remoteFlipped.RemoteComputer = nil
				} else {
					remoteFlipped.RemoteComputer = remote
				}
				require.False(t, remoteFlipped.matchesSessionTools(b, spec))
				require.Equal(t, remoteComputerConfigurationChanged, remoteFlipped.sessionToolsMismatchReason(b, spec))
			}
		}
	}
}

func TestInitializeRouterAllowsCodeModeToggle(t *testing.T) {
	for _, tc := range []struct {
		name string
		from bool
		to   bool
	}{
		{"false to true", false, true},
		{"true to false", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testStoreConfig(t)
			cfg.Features.CodeModeCoreTools = tc.from
			store, err := OpenStore(t.Context(), cfg, TelemetryOptions{})
			require.NoError(t, err)
			tx, err := store.database().BeginTx(t.Context(), nil)
			require.NoError(t, err)
			var binding sessionpkg.SessionBinding
			require.NoError(t, readJSON(t.Context(), tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
			var originalSpec resource.SessionSpec
			require.NoError(t, readJSON(t.Context(), tx, "SELECT spec FROM session_bindings WHERE id=?", &originalSpec, binding.ID))
			require.NoError(t, tx.Commit())
			require.NoError(t, store.Close())

			toggled := cfg
			toggled.Features.CodeModeCoreTools = tc.to
			reopened, err := OpenStore(t.Context(), toggled, TelemetryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })

			tx, err = reopened.database().BeginTx(t.Context(), nil)
			require.NoError(t, err)
			var persisted resource.SessionSpec
			require.NoError(t, readJSON(t.Context(), tx, "SELECT spec FROM session_bindings WHERE id=?", &persisted, binding.ID))
			require.NoError(t, tx.Commit())
			require.Equal(t, originalSpec, persisted)
			require.False(t, toggled.matchesSessionTools(binding, persisted))
			require.Equal(t, codeModeConfigurationChanged, toggled.sessionToolsMismatchReason(binding, persisted))
		})
	}

	// Non-Code-Mode Router base prompt or profile changes still fail startup.
	cfg := testStoreConfig(t)
	store, err := OpenStore(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	tx, err := store.database().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	var binding sessionpkg.SessionBinding
	require.NoError(t, readJSON(t.Context(), tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	var spec resource.SessionSpec
	require.NoError(t, readJSON(t.Context(), tx, "SELECT spec FROM session_bindings WHERE id=?", &spec, binding.ID))
	spec.SystemPrompt += "\nunexpected drift"
	encoded, err := json.Marshal(spec)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "UPDATE session_bindings SET spec=? WHERE id=?", encoded, binding.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, store.Close())

	toggled := cfg
	toggled.Features.CodeModeCoreTools = true
	_, err = OpenStore(t.Context(), toggled, TelemetryOptions{})
	var problem *model.Error
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "failed_precondition", problem.Code)
}

func TestApplySessionToolsUpdatesSystemPromptIdempotently(t *testing.T) {
	cfg := testStoreConfig(t)
	cfg.Features.CodeModeCoreTools = true
	b := sessionpkg.SessionBinding{ID: "r1", Role: "router", Namespace: "ns", Name: "r1", Generation: 1}
	spec := resource.SessionSpec{SystemPrompt: bindingSystemPrompt(b)}
	require.NoError(t, cfg.applySessionTools(b, &spec))
	first := spec.SystemPrompt
	require.True(t, hasCodeModePrompt(first))
	require.NoError(t, cfg.applySessionTools(b, &spec))
	require.Equal(t, first, spec.SystemPrompt)
	require.True(t, cfg.matchesSessionTools(b, spec))

	cfg.Features.CodeModeCoreTools = false
	require.NoError(t, cfg.applySessionTools(b, &spec))
	require.Equal(t, bindingSystemPrompt(b), spec.SystemPrompt)
	require.True(t, cfg.matchesSessionTools(b, spec))
}
