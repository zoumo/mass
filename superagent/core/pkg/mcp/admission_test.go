package mcp

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdmitModernMCPRequestValidatesHeadersAndMetadata(t *testing.T) {
	params := json.RawMessage(`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`)
	request := Request{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/list", Params: &params}
	headers := http.Header{}
	headers.Set(ProtocolVersionHeader, ModernProtocolVersion)
	headers.Set(MethodHeader, request.Method)
	require.Nil(t, AdmitModernMCPRequest(headers, request))

	headers.Set(MethodHeader, "tools/call")
	rejection := AdmitModernMCPRequest(headers, request)
	require.NotNil(t, rejection)
	require.Equal(t, http.StatusBadRequest, rejection.StatusCode)
}

func TestRoleToolsAreScoped(t *testing.T) {
	router := RoleTools("router")
	ticket := RoleTools("ticket")
	require.NotEmpty(t, router)
	require.NotEmpty(t, ticket)
	var hasRouterOnly, hasTicketOnly bool
	for _, tool := range router {
		if tool.Name == "route_trigger_messages" {
			hasRouterOnly = true
		}
	}
	for _, tool := range ticket {
		if tool.Name == "reply_issue" {
			hasTicketOnly = true
		}
	}
	require.True(t, hasRouterOnly)
	require.True(t, hasTicketOnly)
}
