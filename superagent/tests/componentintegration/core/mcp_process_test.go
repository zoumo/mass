package core_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
)

func initializeMCP(t *testing.T, endpoint, token string) json.RawMessage {
	t.Helper()
	req, err := corefixture.NewMCPRequest(t.Context(), endpoint, token, "initialize", "initialize", map[string]any{
		"protocolVersion": corefixture.MCPTestProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "core-test", "version": "1"},
	})
	require.NoError(t, err)
	status, body := corefixture.SendMCPRequest(t, req)
	require.Equal(t, http.StatusOK, status, string(body))
	response := corefixture.DecodeMCPResponse(t, body, `"initialize"`)
	require.Nil(t, response.Error)
	var result struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		Meta            map[string]json.RawMessage `json:"_meta"`
	}
	require.NoError(t, json.Unmarshal(response.Result, &result))
	require.Equal(t, corefixture.MCPTestProtocolVersion, result.ProtocolVersion)
	require.Contains(t, result.Capabilities, "tools")
	require.NotContains(t, string(response.Result), token)
	require.Contains(t, result.Meta, "mass.dev/session-binding")
	return result.Meta["mass.dev/session-binding"]
}
