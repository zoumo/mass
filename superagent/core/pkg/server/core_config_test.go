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

func TestSupervisorMASSConnectionChangeKeepsRouterBinding(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	coreDir := filepath.Join(dir, "core")
	load := func(raw string) Config {
		config, err := LoadSupervisorConfig(filepath.Join(coreDir, "core.yaml"), strings.NewReader(raw),
			"http://127.0.0.1:24370", coreDir, "test-generation")
		require.NoError(t, err)
		return config
	}
	const sessions = "sessions: {router: {runtimeRef: claude}}\n"
	shared := load(sessions)
	require.Nil(t, shared.Massd)
	require.Regexp(t, "^sa-[0-9a-f]{20}$", shared.Sessions.Namespace)
	original, binding := openCreationRecoveryStore(t, shared)
	require.NoError(t, original.store.Close())

	var reachable Config
	newBindingCreationPeer(t, &reachable)
	massd := "massd: {endpoint: " + reachable.Massd.Endpoint + "}\n"
	external := load(sessions + massd)
	require.Equal(t, reachable.Massd.Endpoint, external.Massd.Endpoint)
	require.NoError(t, external.Massd.Probe(t.Context()))
	reopened, persisted := openCreationRecoveryStore(t, external)
	t.Cleanup(func() { require.NoError(t, reopened.store.Close()) })
	require.Equal(t, shared.Sessions.Namespace, external.Sessions.Namespace)
	require.Equal(t, shared.Sessions.Namespace+"-router", persisted.Namespace)
	require.Equal(t, binding, persisted)

	const custom = "sessions: {namespace: custom, router: {runtimeRef: claude}}\n"
	require.Equal(t, "custom", load(custom).Sessions.Namespace)
	require.Equal(t, "custom", load(custom+massd).Sessions.Namespace)
	standalone, err := loadCoreYAMLForTest(filepath.Join(dir, "standalone.yaml"), strings.NewReader(sessions+massd))
	require.NoError(t, err)
	require.Equal(t, "superagent", standalone.Sessions.Namespace)
}
