package core

import (
	"errors"

	rpc2 "github.com/sourcegraph/jsonrpc2"
)

func objectSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	return map[string]any{"type": "object", "properties": props, "required": append([]string{}, required...), "additionalProperties": false}
}
func stringSchema() map[string]any { return map[string]any{"type": "string", "minLength": 1} }

const (
	mcpPath        = "/apis/mcp/core_tools"
	cuaMCPPath     = "/apis/mcp/cua"
	mcpBindingMeta = "mass.dev/session-binding"
)

func mcpBindingIdentity(b SessionBinding) map[string]any {
	identity := map[string]any{
		"id": b.ID, "role": b.Role, "ownerId": b.OwnerID, "generation": b.Generation,
	}
	if b.IssueID != "" {
		identity["issueId"] = b.IssueID
	}
	if b.TicketID != "" {
		identity["ticketId"] = b.TicketID
	}
	return identity
}

func mcpInvalidParams() *rpc2.Error {
	return &rpc2.Error{Code: rpc2.CodeInvalidParams, Message: "Invalid params"}
}

func mcpRPCError(err error) *rpc2.Error {
	var rpcErr *rpc2.Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	var e *Error
	if !errors.As(err, &e) {
		e = problem("unavailable", "MCP operation failed")
	}
	rpcErr = &rpc2.Error{Code: -32000, Message: e.Message}
	rpcErr.SetError(e)
	return rpcErr
}
