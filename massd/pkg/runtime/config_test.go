package runtime_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

var _ interface {
	ResolveExecutable(string, func(context.Context, agent.DiscoverOptions) (agent.Installation, error)) (string, error)
	ResolveEnvironment() (processenv.Snapshot, error)
} = runtime.ProcessConfig{}

func TestRealRuntimeConfigurationDoesNotRequireSyntheticScenario(t *testing.T) {
	for name, factory := range map[string]runtime.CoreFactory{"codex": codex.Factory{}, "claude": claude.Factory{}} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, factory.Validate(runtime.Config{"launch": map[string]any{"executable": "/opt/agents/" + name, "env": testpeer.RuntimeEnv(map[string]string{"MASS_TEST": "explicit"})}}))
		})
	}
}

func TestRuntimeConfigurationRejectsInvalidLaunchInputs(t *testing.T) {
	for name, factory := range map[string]runtime.CoreFactory{"codex": codex.Factory{}, "claude": claude.Factory{}} {
		for _, config := range []runtime.Config{
			{"executable": "relative"},
			{"executable": "/agent", "scenario": "/scenario\x00.json"},
			{"executable": "/agent", "envPolicy": "inherit"},
			{"executable": "/agent", "envPolicy": "replace"},
			{"executable": "/agent", "contextSampling": "enabled"},
			{"executable": "/agent", "contextSampling": true},
			{"executable": "/agent", "env": map[string]any{"TOKEN": "legacy"}},
			{"executable": "/agent", "env": testpeer.RuntimeEnv(map[string]string{"BAD=KEY": "value"})},
			{"executable": "/agent", "env": []any{map[string]any{"name": "MISSING"}}},
			{"executable": "/agent", "env": []any{map[string]any{"name": "BOTH", "value": "", "valueFrom": map[string]any{}}}},
			{"executable": "/agent", "env": []any{map[string]any{"name": "TYPO", "value": "", "unknown": ""}}},
			{"executable": "/agent", "env": []any{map[string]any{"name": "DUP", "value": "first"}, map[string]any{"name": "DUP", "value": "second"}}},
			{"executable": "/agent", "env": []any{map[string]any{"name": "TOKEN", "valueFrom": map[string]any{"fileKeyRef": map[string]any{"path": "relative.env", "key": "TOKEN"}}}}},
			{"executable": "/agent", "envFrom": []any{map[string]any{"fileRef": map[string]any{"path": "relative.env"}}}},
			{"executable": "/agent", "envFrom": []any{nil}},
			{"executable": "/agent", "args": []any{123}},
			{"executable": "/agent", "args": []string{"bad\x00arg"}},
			{"executable": "/agent", "unknown": true},
		} {
			t.Run(name, func(t *testing.T) {
				require.Error(t, factory.Validate(runtime.Config{"launch": map[string]any(config)}))
			})
		}
	}
	require.NoError(t, (claude.Factory{}).Validate(runtime.Config{"launch": map[string]any{"executable": "/agent", "args": []string{"--ignored"}}}))
}

func TestRuntimeConnectionValidation(t *testing.T) {
	factory := codex.Factory{}
	for _, address := range []string{"unix:///tmp/agent.sock", "ws://localhost:3425", "wss://example.org/rpc"} {
		config := runtime.Config{"connect": map[string]any{"url": address}}
		require.NoError(t, factory.Validate(config))
		require.Error(t, (claude.Factory{}).Validate(config))
		config["launch"] = map[string]any{}
		require.Error(t, factory.Validate(config))
	}
	for _, address := range []string{"", "unix://relative", "ws://remote:1234", "ws://localhost:0", "wss://user@example.org", "ws://localhost?token", "https://example.org"} {
		require.Error(t, factory.Validate(runtime.Config{"connect": map[string]any{"url": address}}))
	}
	for _, address := range []string{"", "ws://localhost:1234", "ws://127.0.0.1", "ws://127.0.0.1:1234/path", "wss://example.org"} {
		require.Error(t, factory.Validate(runtime.Config{"launch": map[string]any{"listen": address}}))
	}
	for _, arg := range []string{"--listen=x", "--stdio", "--ws-port"} {
		require.Error(t, factory.Validate(runtime.Config{"launch": map[string]any{"args": []string{arg}}}))
	}
	for _, provider := range []runtime.CoreFactory{factory, claude.Factory{}} {
		require.NoError(t, provider.Validate(runtime.Config{}))
		require.Error(t, provider.Validate(runtime.Config{"executable": "/agent"}))
		require.Error(t, provider.Validate(runtime.Config{"launch": nil}))
		for _, policy := range []string{"inherit", "replace"} {
			require.Error(t, provider.Validate(runtime.Config{"envPolicy": policy}))
			require.Error(t, provider.Validate(runtime.Config{
				"envPolicy": policy,
				"launch":    map[string]any{"executable": "/agent"},
			}))
		}
	}
	require.Error(t, (claude.Factory{}).Validate(runtime.Config{"launch": map[string]any{"listen": "unix:///tmp/agent.sock"}}))
}

func TestContextSamplingAcceptsOnlyDisabled(t *testing.T) {
	config, err := runtime.ParseProcessConfig(runtime.Config{"launch": map[string]any{
		"executable":      "/agent",
		"contextSampling": runtime.ContextSamplingDisabled,
	}})
	require.NoError(t, err)
	require.Equal(t, runtime.ContextSamplingDisabled, config.ContextSampling)

	config, err = runtime.ParseProcessConfig(runtime.Config{"launch": map[string]any{"executable": "/agent"}})
	require.NoError(t, err)
	require.Empty(t, config.ContextSampling)
}

func TestRuntimeEnvironmentUsesSDKSnapshot(t *testing.T) {
	t.Setenv("MASS_CONFIG_INHERITED", "parent")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "synthetic-daemon-header")
	scenario := filepath.Join(t.TempDir(), "peer.json")
	config, err := runtime.ParseProcessConfig(runtime.Config{"launch": map[string]any{
		"executable": "/agent",
		"scenario":   scenario,
		"env":        testpeer.RuntimeEnv(map[string]string{"MASS_CONFIG_OVERRIDE": "configured", "CLAUDE_MOCK_SCENARIO": "earlier"}),
	}})
	require.NoError(t, err)
	snapshot, err := config.ResolveEnvironment()
	require.NoError(t, err)
	t.Setenv("MASS_CONFIG_INHERITED", "changed")
	value, ok := snapshot.LookupEnv("MASS_CONFIG_INHERITED")
	require.True(t, ok)
	require.Equal(t, "parent", value)
	env := config.LaunchEnvironment(snapshot, "claude")
	require.True(t, env.IsComplete())
	require.Contains(t, env.Entries(), "MASS_CONFIG_INHERITED=parent")
	require.Contains(t, env.Entries(), "OTEL_EXPORTER_OTLP_HEADERS=synthetic-daemon-header")
	require.Contains(t, env.Entries(), "MASS_CONFIG_OVERRIDE=configured")
	effective, err := env.Resolve(nil)
	require.NoError(t, err)
	value, ok = effective.LookupEnv("CLAUDE_MOCK_SCENARIO")
	require.True(t, ok)
	require.Equal(t, scenario, value)
}
