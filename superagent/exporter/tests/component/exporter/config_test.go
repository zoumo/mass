package component_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	pkg "github.com/zoumo/mass/superagent/exporter/pkg/exporter"
)

func TestConfigRequiresMulticaWorkspace(t *testing.T) {
	config := pkg.DefaultConfig()
	config.OperatorTokenFile = "/example/operator.token"
	require.ErrorContains(t, config.Validate(), "multica.workspace is required")
	config.Multica.Workspace = "example-workspace"
	require.NoError(t, config.Validate())
	config.Multica.Project = "Example Project"
	require.NoError(t, config.Validate())
}

func TestOldConfigFieldsGetMigrationGuidance(t *testing.T) {
	for _, tc := range []struct{ config, message string }{
		{`{"coreId":"retired"}`, "remove coreId"},
		{`{"multica":{"serverUrl":"https://retired.example.test"}}`, "remove multica.serverUrl"},
		{`{"coreId":"retired","topicCreatedAtFrom":"retired"}`, "old Topic/Issue configuration"},
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
		_, err := pkg.LoadConfig(path)
		require.ErrorContains(t, err, tc.message)
	}
}
