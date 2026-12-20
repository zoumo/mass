package mcp

import (
	"bytes"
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
	ModernProtocolVersion = "2026-07-28"
	ProtocolVersionHeader = "MCP-Protocol-Version"
	MethodHeader          = "Mcp-Method"
	NameHeader            = "Mcp-Name"
)

type AdmissionRejection struct {
	StatusCode int
	RPCError   *rpc2.Error
}

func AdmitModernMCPRequest(headers http.Header, request Request) *AdmissionRejection {
	headerVersion := headers.Get(ProtocolVersionHeader)
	if headerVersion == "" || len(headers.Values(ProtocolVersionHeader)) != 1 {
		return HeaderMismatch(ProtocolVersionHeader + " header must have one value")
	}
	if headerVersion != ModernProtocolVersion {
		err := &rpc2.Error{Code: mcp.CodeUnsupportedProtocolVersion, Message: "Unsupported protocol version"}
		err.SetError(mcp.UnsupportedProtocolVersionData{
			Supported: []string{ModernProtocolVersion},
			Requested: headerVersion,
		})
		return &AdmissionRejection{StatusCode: http.StatusBadRequest, RPCError: err}
	}
	if headers.Get(MethodHeader) != request.Method || len(headers.Values(MethodHeader)) != 1 {
		return HeaderMismatch(MethodHeader + " header must match the request method")
	}
	if len(request.ID) == 0 {
		return &AdmissionRejection{
			StatusCode: http.StatusBadRequest,
			RPCError:   &rpc2.Error{Code: rpc2.CodeInvalidRequest, Message: "Invalid Request"},
		}
	}

	switch request.Method {
	case "server/discover", "tools/list":
	case "tools/call":
		headerName, valid := DecodeMCPNameHeader(headers.Get(NameHeader))
		if !valid || headerName == "" || len(headers.Values(NameHeader)) != 1 || headerName != ToolName(request.Params) {
			return HeaderMismatch(NameHeader + " header must match the request tool name")
		}
	default:
		err := &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"}
		if request.Method == "initialize" {
			err.Message += ". Supported protocol version: " + ModernProtocolVersion
		}
		return &AdmissionRejection{StatusCode: http.StatusNotFound, RPCError: err}
	}
	return ValidateMCPMetadata(request.Params, headerVersion)
}

func ValidateMCPMetadata(params *json.RawMessage, headerVersion string) *AdmissionRejection {
	var fields struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if params == nil || jsonv2.Unmarshal(*params, &fields) != nil || fields.Meta == nil {
		return InvalidMetadata("params._meta must be an object")
	}

	var version string
	if json.Unmarshal(fields.Meta[mcp.MetaKeyProtocolVersion], &version) != nil || version == "" {
		return InvalidMetadata(mcp.MetaKeyProtocolVersion + " is required")
	}
	if version != headerVersion {
		return HeaderMismatch(ProtocolVersionHeader + " header does not match request metadata")
	}
	var capabilityFields map[string]json.RawMessage
	if json.Unmarshal(fields.Meta[mcp.MetaKeyClientCapabilities], &capabilityFields) != nil || capabilityFields == nil {
		return InvalidMetadata(mcp.MetaKeyClientCapabilities + " must be an object")
	}
	return nil
}

func ToolName(params *json.RawMessage) string {
	var call struct {
		Name string `json:"name"`
	}
	if params == nil || jsonv2.Unmarshal(*params, &call) != nil {
		return ""
	}
	return call.Name
}

func DecodeMCPNameHeader(value string) (string, bool) {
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

func HeaderMismatch(message string) *AdmissionRejection {
	return &AdmissionRejection{
		StatusCode: http.StatusBadRequest,
		RPCError:   &rpc2.Error{Code: mcp.CodeHeaderMismatch, Message: message},
	}
}

func InvalidMetadata(message string) *AdmissionRejection {
	return &AdmissionRejection{
		StatusCode: http.StatusBadRequest,
		RPCError:   &rpc2.Error{Code: rpc2.CodeInvalidParams, Message: message},
	}
}

type Request struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id,omitempty"`
	Method  string           `json:"method"`
	Params  *json.RawMessage `json:"params,omitempty"`
}

func Valid(request Request) bool {
	if request.JSONRPC != "2.0" || request.Method == "" {
		return false
	}
	if len(request.ID) == 0 {
		return true
	}
	first := request.ID[0]
	if first == '"' {
		return true
	}
	return (first == '-' || (first >= '0' && first <= '9')) && !bytes.ContainsAny(request.ID, ".eE")
}
