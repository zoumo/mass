package core_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestRemoteComputerConfig(t *testing.T) {
	f := corefixture.New(t)
	corefixture.RemoteComputerFixtureFiles(t, f)
	base, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	loaders := map[string]func(string) (coreserver.Config, error){
		"standalone": func(addition string) (coreserver.Config, error) {
			corefixture.WriteFile(t, f.Config, string(base)+addition)
			return coreserver.LoadConfig(f.Config)
		},
		"supervised": func(addition string) (coreserver.Config, error) {
			return coreserver.LoadSupervisorConfig(f.Config, strings.NewReader(strings.Replace(string(base), "dataDir: "+f.Data, "dataDir: ./core", 1)+addition), "http://127.0.0.1:24370", filepath.Join(f.Dir, "core"), "")
		},
	}
	relay := httptest.NewTLSServer(http.NotFoundHandler())
	defer relay.Close()
	corefixture.WriteTestCA(t, f, relay.Certificate())
	config := fmt.Sprintf(corefixture.RemoteComputerFixture, relay.URL) + "    caFile: ./relay-ca.pem\n"
	for name, load := range loaders {
		t.Run(name, func(t *testing.T) {
			c, err := load("")
			require.NoError(t, err)
			require.Nil(t, c.RemoteComputer)
			c, err = load(config)
			require.NoError(t, err)
			require.Equal(t, &coreserver.RemoteComputerConfig{CUA: coreserver.CUAConfig{
				RelayURL: relay.URL + "/proxy/cua/", CAFile: filepath.Join(f.Dir, "relay-ca.pem"),
				Auth: coreserver.CUAAuthConfig{
					Mode: "static", AdminTokenFile: filepath.Join(f.Dir, "relay-admin.token"),
					AccessTokenFile: filepath.Join(f.Dir, "relay-access.token"),
				},
			}}, c.RemoteComputer)
			for _, tc := range []struct{ input, message string }{
				{"remoteComputer: null\n", "remoteComputer must be a mapping"},
				{"remoteComputer: {other: {}}\n", "unknown field"},
				{"remoteComputer: {cua: null}\n", "cua must be a mapping"},
				{"remoteComputer: {cua: {command: ./cua-mcp, configFile: ./cua.yaml}}\n", "in place of command and configFile"},
				{strings.Replace(config, "mode: static", "mode: account", 1), "mode must be static"},
				{strings.Replace(config, "mode: static", "mode: mock", 1), "mode must be static"},
				{strings.Replace(config, "mode: static", "mode: 5", 1), "auth.mode must be a nonempty string"},
				{strings.Replace(config, "      mode: static\n", "", 1), "auth.mode must be a nonempty string"},
				{strings.Replace(config, "mode: static", "mode: static\n      Mode: account", 1), "duplicate field"},
				{strings.Replace(config, "      accessTokenFile: ./relay-access.token\n", "", 1), "auth.accessTokenFile"},
				{strings.Replace(config, "./relay-admin.token", "./missing.token", 1), "auth.adminTokenFile"},
				{strings.Replace(config, "caFile: ./relay-ca.pem", "caFile: ./relay-admin.token", 1), "no PEM certificate"},
				{strings.Replace(config, "caFile: ./relay-ca.pem", "caFile: null", 1), "caFile must be a nonempty string"},
				{strings.Replace(config, relay.URL, "http://relay.example", 1), "HTTPS outside loopback"},
				{strings.Replace(config, "/cua/", "/cua/?secret=ignored", 1), "without credentials, a query, or a fragment"},
				{strings.Replace(config, "relayURL:", "command:", 1), "in place of command and configFile"},
				{config + strings.ReplaceAll(config, "remoteComputer", "RemoteComputer"), "duplicate remoteComputer"},
			} {
				_, err := load(tc.input)
				var configErr *model.Error
				require.ErrorAs(t, err, &configErr, "input %q", tc.input)
				require.Equal(t, "invalid_argument", configErr.Code)
				require.ErrorContains(t, err, tc.message)
			}
			tokenPath := filepath.Join(f.Dir, "relay-access.token")
			require.NoError(t, os.Chmod(tokenPath, 0o644))
			_, err = load(config)
			require.ErrorContains(t, err, "owner-only permissions")
			require.NoError(t, os.Chmod(tokenPath, 0o600))
		})
	}
}
