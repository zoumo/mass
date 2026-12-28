package server

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func loadCoreYAMLForTest(path string, input io.Reader) (Config, error) {
	return loadConfig(path, input, "", "")
}

func TestLoadSupervisorConfigExternalURL(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	configPath := filepath.Join(dir, "core.yaml")
	coreDir := filepath.Join(dir, "core")
	const supervisorOrigin = "http://127.0.0.1:32123"
	for _, test := range []struct {
		name   string
		yaml   string
		origin string
		valid  bool
	}{
		{"omitted", "{}", supervisorOrigin, true},
		{"empty", "externalURL: ''", supervisorOrigin, true},
		{"valid input replaced", "externalURL: https://core.example.test", supervisorOrigin, true},
		{"remote cleartext", "externalURL: http://core.example.test", supervisorOrigin, false},
		{"embedded credentials", "externalURL: https://user@core.example.test", supervisorOrigin, false},
		{"endpoint query", "externalURL: https://core.example.test?key=value", supervisorOrigin, false},
		{"endpoint path", "externalURL: https://core.example.test/apis/mcp/issue", supervisorOrigin, false},
		{"invalid supervisor origin", "externalURL: https://core.example.test", "http://supervisor.example.test", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, err := LoadSupervisorConfig(configPath, strings.NewReader(test.yaml), test.origin, coreDir, "")
			if test.valid {
				require.NoError(t, err)
				require.Equal(t, supervisorOrigin, config.ExternalURL)
				require.Equal(t, "127.0.0.1:0", config.Listen)
				return
			}
			var configErr *model.Error
			require.ErrorAs(t, err, &configErr)
			require.Equal(t, "invalid_argument", configErr.Code)
			require.ErrorContains(t, err, "externalURL")
		})
	}
}
