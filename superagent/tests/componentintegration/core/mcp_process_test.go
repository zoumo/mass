package core_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func discoverMCP(t *testing.T, endpoint, token string) json.RawMessage {
	t.Helper()
	req, err := corefixture.NewMCPRequest(t.Context(), endpoint, token, "server/discover", "discover", nil)
	require.NoError(t, err)
	status, body := corefixture.SendMCPRequest(t, req)
	require.Equal(t, http.StatusOK, status, string(body))
	response := corefixture.DecodeMCPResponse(t, body, `"discover"`)
	require.Nil(t, response.Error)
	var result struct {
		ResultType        string                     `json:"resultType"`
		SupportedVersions []string                   `json:"supportedVersions"`
		Capabilities      map[string]json.RawMessage `json:"capabilities"`
		TTLMs             int                        `json:"ttlMs"`
		CacheScope        string                     `json:"cacheScope"`
		Meta              map[string]json.RawMessage `json:"_meta"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &result))
	require.Equal(t, "complete", result.ResultType)
	require.Equal(t, []string{corefixture.MCPTestProtocolVersion}, result.SupportedVersions)
	require.Contains(t, result.Capabilities, "tools")
	require.Zero(t, result.TTLMs)
	require.Equal(t, "private", result.CacheScope)
	require.NotContains(t, string(response.Result), token)
	require.Contains(t, result.Meta, "mass.dev/session-binding")
	require.Contains(t, result.Meta, "io.modelcontextprotocol/serverInfo")
	return result.Meta["mass.dev/session-binding"]
}
