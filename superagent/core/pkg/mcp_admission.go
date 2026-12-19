package core

import (
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
)

const (
	mcpModernProtocolVersion = "2026-07-28"
	mcpProtocolVersionHeader = "MCP-Protocol-Version"
	mcpMethodHeader          = "Mcp-Method"
	mcpNameHeader            = "Mcp-Name"
)

type mcpAdmissionRejection struct {
	status int
	err    *rpc2.Error
}

func admitModernMCPRequest(headers http.Header, request mcpHTTPRequest) *mcpAdmissionRejection {
	headerVersion := headers.Get(mcpProtocolVersionHeader)
	if headerVersion == "" || len(headers.Values(mcpProtocolVersionHeader)) != 1 {
		return mcpHeaderMismatch(mcpProtocolVersionHeader + " header must have one value")
	}
	if headerVersion != mcpModernProtocolVersion {
		err := &rpc2.Error{Code: mcp.CodeUnsupportedProtocolVersion, Message: "Unsupported protocol version"}
		err.SetError(mcp.UnsupportedProtocolVersionData{
			Supported: []string{mcpModernProtocolVersion},
			Requested: headerVersion,
		})
		return &mcpAdmissionRejection{status: http.StatusBadRequest, err: err}
	}
	if headers.Get(mcpMethodHeader) != request.Method || len(headers.Values(mcpMethodHeader)) != 1 {
		return mcpHeaderMismatch(mcpMethodHeader + " header must match the request method")
	}
	if request.ID == nil {
		return &mcpAdmissionRejection{
			status: http.StatusBadRequest,
			err:    &rpc2.Error{Code: rpc2.CodeInvalidRequest, Message: "Invalid Request"},
		}
	}

	switch request.Method {
	case "server/discover", "tools/list":
	case "tools/call":
		headerName, valid := decodeMCPNameHeader(headers.Get(mcpNameHeader))
		if !valid || headerName == "" || len(headers.Values(mcpNameHeader)) != 1 || headerName != mcpToolName(request.Params) {
			return mcpHeaderMismatch(mcpNameHeader + " header must match the request tool name")
		}
	default:
		err := &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"}
		if request.Method == "initialize" {
			err.Message += ". Supported protocol version: " + mcpModernProtocolVersion
		}
		return &mcpAdmissionRejection{status: http.StatusNotFound, err: err}
	}
	return validateMCPMetadata(request.Params, headerVersion)
}

func validateMCPMetadata(params *json.RawMessage, headerVersion string) *mcpAdmissionRejection {
	var fields struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if params == nil || jsonv2.Unmarshal(*params, &fields) != nil || fields.Meta == nil {
		return mcpInvalidMetadata("params._meta must be an object")
	}

	var version string
	if json.Unmarshal(fields.Meta[mcp.MetaKeyProtocolVersion], &version) != nil || version == "" {
		return mcpInvalidMetadata(mcp.MetaKeyProtocolVersion + " is required")
	}
	if version != headerVersion {
		return mcpHeaderMismatch(mcpProtocolVersionHeader + " header does not match request metadata")
	}
	var capabilityFields map[string]json.RawMessage
	if json.Unmarshal(fields.Meta[mcp.MetaKeyClientCapabilities], &capabilityFields) != nil || capabilityFields == nil {
		return mcpInvalidMetadata(mcp.MetaKeyClientCapabilities + " must be an object")
	}
	return nil
}

func mcpToolName(params *json.RawMessage) string {
	var call struct {
		Name string `json:"name"`
	}
	if params == nil || jsonv2.Unmarshal(*params, &call) != nil {
		return ""
	}
	return call.Name
}

func decodeMCPNameHeader(value string) (string, bool) {
	if encoded, ok := strings.CutPrefix(value, "=?base64?"); ok {
		if payload, ok := strings.CutSuffix(encoded, "?="); ok {
			decoded, err := base64.StdEncoding.Strict().DecodeString(payload)
			return string(decoded), err == nil && utf8.Valid(decoded)
		}
	}
	for _, char := range value {
		if char != '\t' && (char < ' ' || char > '~') {
			return "", false
		}
	}
	return value, true
}

func mcpHeaderMismatch(message string) *mcpAdmissionRejection {
	return &mcpAdmissionRejection{
		status: http.StatusBadRequest,
		err:    &rpc2.Error{Code: mcp.CodeHeaderMismatch, Message: message},
	}
}

func mcpInvalidMetadata(message string) *mcpAdmissionRejection {
	return &mcpAdmissionRejection{
		status: http.StatusBadRequest,
		err:    &rpc2.Error{Code: rpc2.CodeInvalidParams, Message: message},
	}
}
