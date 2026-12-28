package core_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func TestCoreRejectsRuntimeDeclarations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "core.yaml")
	for _, raw := range []string{
		"runtimes: null",
		"runtimes: {}",
		"runtimes: []",
		"Runtimes: []",
		"runtimes: []\nRuntimes: []",
		"runtimes: [{name: abc, type: codex, config: {launch: {executable: secret}}}]",
		"runtimes: []\nmassd: {endpoint: ws://127.0.0.1:1/jsonrpc}",
	} {
		require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
		_, standaloneErr := coreserver.LoadConfig(path)
		_, managedErr := coreserver.LoadSupervisorConfig(path, strings.NewReader(raw), "http://127.0.0.1:24370", filepath.Join(dir, "core"), "")
		for _, err := range []error{standaloneErr, managedErr} {
			require.ErrorContains(t, err, "configure them in massd")
			require.NotContains(t, err.Error(), "secret")
		}
		require.NoDirExists(t, filepath.Join(dir, "core"))
		require.NoDirExists(t, filepath.Join(dir, "superagent-core-data"))
	}
}
