package mcp

import (
	"errors"

	rpc2 "github.com/sourcegraph/jsonrpc2"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func ObjectSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	return map[string]any{"type": "object", "properties": props, "required": append([]string{}, required...), "additionalProperties": false}
}
func StringSchema() map[string]any { return map[string]any{"type": "string", "minLength": 1} }

const (
	CUAPath             = "/apis/mcp/cua"
	BindingMeta         = "mass.dev/session-binding"
	BridgeServerName    = "mass-superagent"
	BridgeFileName      = "mcp-bridge.json"
	BridgeTokenFileName = "mcp-bridge.token"
)

// BridgeConfig locates the running Core Code Mode MCP endpoint and bearer token.
type BridgeConfig struct {
	CoreURL   string `json:"coreURL"`
	TokenFile string `json:"tokenFile"`
}

func BindingIdentity(b sessionpkg.SessionBinding) map[string]any {
	identity := map[string]any{
		"id": b.ID, "role": b.Role, "ownerId": b.OwnerID, "state": b.State,
	}
	if b.IssueID != "" {
		identity["issueId"] = b.IssueID
	}
	if b.TicketID != "" {
		identity["ticketId"] = b.TicketID
	}
	return identity
}

func InvalidParams() *rpc2.Error {
	return &rpc2.Error{Code: rpc2.CodeInvalidParams, Message: "Invalid params"}
}

func RPCError(err error) *rpc2.Error {
	var rpcErr *rpc2.Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	var e *model.Error
	if !errors.As(err, &e) {
		e = model.Problem("unavailable", "MCP operation failed")
	}
	rpcErr = &rpc2.Error{Code: -32000, Message: e.Message}
	rpcErr.SetError(e)
	return rpcErr
}
