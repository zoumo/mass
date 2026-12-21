package core_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func TestRuntimeDeclarationLoaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "core.yaml")
	for _, tc := range []struct{ raw, field string }{
		{"runtimes: null", "runtimes"},
		{"runtimes: {}", "runtimes"},
		{"runtimes: []\nRuntimes: []", "runtimes"},
		{"runtimes: [null]", "runtimes[0]"},
		{"runtimes: [{type: codex, config: {}}]", "runtimes[0].name"},
		{"runtimes: [{name: abc, type: 123, config: {}}]", "runtimes[0].type"},
		{"runtimes: [{name: abc, type: codex}]", "runtimes[0].config"},
		{"runtimes: [{name: abc, type: codex, config: null}]", "runtimes[0].config"},
		{"runtimes: [{name: abc, type: codex, config: []}]", "runtimes[0].config"},
		{"runtimes: [{name: abc, type: codex, config: {}, extra: secret}]", "runtimes[0]"},
		{"runtimes: []\nmassd: {endpoint: ws://127.0.0.1:9090/jsonrpc}", "mutually exclusive"},
		{"runtimes: [{name: abc, type: codex, config: {launch: {contextSampling: disabled}}}]", ""},
	} {
		require.NoError(t, os.WriteFile(path, []byte(tc.raw), 0o600))
		standalone, standaloneErr := coreserver.LoadConfig(path)
		compose, composeErr := coreserver.LoadComposeConfig(path, strings.NewReader(tc.raw))
		if tc.field == "" {
			require.NoError(t, standaloneErr)
			require.NoError(t, composeErr)
			require.Len(t, standalone.Runtimes, 1)
			require.Equal(t, map[string]any{"contextSampling": "disabled"}, standalone.Runtimes[0].Config["launch"])
			require.Equal(t, standalone.Runtimes, compose.Runtimes)
			continue
		}
		for _, err := range []error{standaloneErr, composeErr} {
			require.ErrorContains(t, err, tc.field)
			require.NotContains(t, err.Error(), "secret")
		}
	}
}
