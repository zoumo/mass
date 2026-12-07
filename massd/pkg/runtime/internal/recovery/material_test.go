package recovery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestLoadRequiresConfirmedMaterialAbsence(t *testing.T) {
	vault := Vault{Dir: t.TempDir(), Kind: "codex", Owner: "agent", Executable: "/agent"}
	address := runtime.Address{Namespace: "one", SessionName: "demo"}
	spec := runtime.SessionSpec{Cwd: "/work"}
	path, err := vault.path("native")
	require.NoError(t, err)

	_, err = vault.Load("native", address, spec)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotErrorIs(t, err, runtime.ErrRecoveryMaterialMissing)

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	_, err = vault.Load("native", address, spec)
	require.ErrorIs(t, err, runtime.ErrRecoveryMaterialMissing)

	require.NoError(t, os.Symlink("missing", path))
	_, err = vault.Load("native", address, spec)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotErrorIs(t, err, runtime.ErrRecoveryMaterialMissing)
}

func TestSaveKeepsExistingRecoveryMaterial(t *testing.T) {
	v := Vault{Dir: t.TempDir(), Kind: "codex", Owner: "agent", Executable: "/agent"}
	address := runtime.Address{Namespace: "one", SessionName: "demo"}
	spec := runtime.SessionSpec{Cwd: "/work"}
	native := map[string]string{"id": "native"}
	require.NoError(t, v.Save("native", address, spec, native))
	path, err := v.path("native")
	require.NoError(t, err)
	first, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), first.Mode().Perm())

	require.NoError(t, v.Save("native", address, spec, native))
	repeated, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(first, repeated))

	require.ErrorContains(t, v.Save("native", address, spec, map[string]string{"id": "other"}), "existing recovery material conflicts")
	saved, err := v.Load("native", address, spec)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"native"}`, string(saved.Context))
}

func TestSessionOnlyOptionsDoNotPinRecoveryTargeting(t *testing.T) {
	v := Vault{Dir: t.TempDir(), Kind: "codex", Owner: "agent", Executable: "/agent"}
	address := runtime.Address{Namespace: "one", SessionName: "demo"}
	empty := []runtime.MCPServer{}
	initial := runtime.SessionSpec{
		Cwd:          "/work",
		SystemPrompt: "saved",
		Tools:        &runtime.ToolOptions{Elicitation: runtime.Bool(false)},
		MCPServers:   &empty,
	}
	require.NoError(t, v.Save("native", address, initial, map[string]string{"id": "native"}))

	changed := initial
	changed.SystemPrompt = "override"
	changed.Tools = &runtime.ToolOptions{Elicitation: runtime.Bool(true)}
	changed.MCPServers = &[]runtime.MCPServer{{Name: "remote", Type: "http", URL: "https://example.invalid/mcp"}}
	_, err := v.Load("native", address, changed)
	require.NoError(t, err)

	changed.Cwd = "/different"
	_, err = v.Load("native", address, changed)
	require.Error(t, err)
}

func TestRecoveryReadsLegacySpecWithSessionOptions(t *testing.T) {
	v := Vault{Dir: t.TempDir(), Kind: "codex", Owner: "agent", Executable: "/agent"}
	address := runtime.Address{Namespace: "one", SessionName: "demo"}
	servers := []runtime.MCPServer{{Name: "legacy", Type: "stdio", Command: "/mcp"}}
	context, err := json.Marshal(map[string]string{"id": "native"})
	require.NoError(t, err)
	material, err := json.Marshal(Material{
		Format:     1,
		Kind:       v.Kind,
		Owner:      v.Owner,
		ID:         "native",
		Executable: v.Executable,
		Address:    address,
		Spec: runtime.SessionSpec{
			Cwd:        "/work",
			Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(false)},
			MCPServers: &servers,
		},
		Context: context,
	})
	require.NoError(t, err)
	path, err := v.path("native")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, material, 0o600))

	_, err = v.Load("native", address, runtime.SessionSpec{Cwd: "/work"})
	require.NoError(t, err)
}

func TestSaveNormalizesLegacySpecWithSessionOptions(t *testing.T) {
	v := Vault{Dir: t.TempDir(), Kind: "codex", Owner: "agent", Executable: "/agent"}
	address := runtime.Address{Namespace: "one", SessionName: "demo"}
	servers := []runtime.MCPServer{{Name: "legacy", Type: "stdio", Command: "/mcp"}}
	context, err := json.Marshal(map[string]string{"id": "native"})
	require.NoError(t, err)
	material, err := json.Marshal(Material{
		Format:     1,
		Kind:       v.Kind,
		Owner:      v.Owner,
		ID:         "native",
		Executable: v.Executable,
		Address:    address,
		Spec: runtime.SessionSpec{
			Cwd:        "/work",
			Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(false)},
			MCPServers: &servers,
		},
		Context: context,
	})
	require.NoError(t, err)
	path, err := v.path("native")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, material, 0o600))

	native := map[string]string{"id": "native"}
	require.NoError(t, v.Save("native", address, runtime.SessionSpec{Cwd: "/work"}, native))

	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	var normalized Material
	require.NoError(t, json.Unmarshal(saved, &normalized))
	require.Nil(t, normalized.Spec.Tools)
	require.Nil(t, normalized.Spec.MCPServers)

	require.ErrorContains(t, v.Save("native", address, runtime.SessionSpec{Cwd: "/different"}, native), "existing recovery material conflicts")
}

func TestInitialSessionConfigurationDoesNotChangeRecoveryIdentity(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			v := Vault{Dir: t.TempDir(), Kind: kind, Owner: "account", Executable: "/agent"}
			address := runtime.Address{Namespace: "one", SessionName: "configured"}
			legacy := runtime.SessionSpec{Cwd: "/work"}
			require.NoError(t, v.Save("native", address, legacy, map[string]string{"id": "native", "account": "account"}))
			changed := legacy
			changed.Config = &runtime.InitialSessionConfig{Model: "new", Effort: "MAX"}
			_, err := v.Load("native", address, changed)
			require.NoError(t, err)
			require.NoError(t, v.Save("native", address, changed, map[string]string{"id": "native", "account": "account"}))
			_, err = v.Load("other-id", address, changed)
			require.Error(t, err)
			changed.Cwd = "/wrong"
			_, err = v.Load("native", address, changed)
			require.Error(t, err)
			v.Owner = "other-account"
			_, err = v.Load("native", address, legacy)
			require.Error(t, err)
		})
	}
}
