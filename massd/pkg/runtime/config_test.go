package runtime_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
)

var _ interface {
	ResolveExecutable(string) (string, error)
	Environment(string) []string
	LookupEnv(string) (string, bool)
} = runtime.ProcessConfig{}

func TestRealRuntimeConfigurationDoesNotRequireSyntheticScenario(t *testing.T) {
	for name, factory := range map[string]runtime.Factory{"codex": codex.Factory{}, "claude": claude.Factory{}} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, factory.Validate(runtime.Config{"executable": "/opt/agents/" + name, "envPolicy": "inherit", "env": testpeer.RuntimeEnv(map[string]string{"MASS_TEST": "explicit"})}))
		})
	}
}

func TestRuntimeConfigurationRejectsInvalidLaunchInputs(t *testing.T) {
	for name, factory := range map[string]runtime.Factory{"codex": codex.Factory{}, "claude": claude.Factory{}} {
		for _, config := range []runtime.Config{
			{"executable": "relative"},
			{"executable": "/agent", "scenario": "/scenario\x00.json"},
			{"executable": "/agent", "envPolicy": "implicit"},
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
			t.Run(name, func(t *testing.T) { require.Error(t, factory.Validate(config)) })
		}
	}
	require.Error(t, (claude.Factory{}).Validate(runtime.Config{"executable": "/agent", "args": []string{"--ignored"}}))
}

func TestContextSamplingAcceptsOnlyDisabled(t *testing.T) {
	config, err := runtime.ParseProcessConfig(runtime.Config{
		"executable":      "/agent",
		"contextSampling": runtime.ContextSamplingDisabled,
	})
	require.NoError(t, err)
	require.Equal(t, runtime.ContextSamplingDisabled, config.ContextSampling)

	config, err = runtime.ParseProcessConfig(runtime.Config{"executable": "/agent"})
	require.NoError(t, err)
	require.Empty(t, config.ContextSampling)
}

func TestRuntimeEnvironmentPolicyIsExplicit(t *testing.T) {
	t.Setenv("MASS_CONFIG_INHERITED", "parent")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "synthetic-daemon-header")
	for _, policy := range []string{"inherit", "replace"} {
		config, err := runtime.ParseProcessConfig(runtime.Config{"executable": "/agent", "envPolicy": policy, "env": testpeer.RuntimeEnv(map[string]string{"MASS_CONFIG_OVERRIDE": "configured"})})
		require.NoError(t, err)
		env := config.Environment("codex")
		require.Contains(t, env, "MASS_CONFIG_OVERRIDE=configured")
		require.NotContains(t, env, "OTEL_EXPORTER_OTLP_HEADERS=synthetic-daemon-header")
		_, hasDaemonHeaders := config.LookupEnv("OTEL_EXPORTER_OTLP_HEADERS")
		require.False(t, hasDaemonHeaders)
		if policy == "inherit" {
			require.Contains(t, env, "MASS_CONFIG_INHERITED=parent")
			value, ok := config.LookupEnv("MASS_CONFIG_INHERITED")
			require.True(t, ok)
			require.Equal(t, "parent", value)
		} else {
			require.Equal(t, []string{"MASS_CONFIG_OVERRIDE=configured"}, env)
			_, ok := config.LookupEnv("MASS_CONFIG_INHERITED")
			require.False(t, ok)
		}
		value, ok := config.LookupEnv("MASS_CONFIG_OVERRIDE")
		require.True(t, ok)
		require.Equal(t, "configured", value)
	}
	config, err := runtime.ParseProcessConfig(runtime.Config{"executable": "/agent", "envPolicy": "replace"})
	require.NoError(t, err)
	require.NotNil(t, config.Environment("claude"), "nil would silently inherit the environment in the SDK")
	config, err = runtime.ParseProcessConfig(runtime.Config{
		"executable": "/agent",
		"env":        testpeer.RuntimeEnv(map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "explicit-native-header"}),
	})
	require.NoError(t, err)
	require.Contains(t, config.Environment("claude"), "OTEL_EXPORTER_OTLP_HEADERS=explicit-native-header")
}
