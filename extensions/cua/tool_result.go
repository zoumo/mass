package cua

import (
	"bytes"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func safeResponse(response any, protected ...string) bool {
	encoded, err := json.Marshal(response)
	if err != nil {
		return false
	}
	for _, value := range protected {
		quoted, err := json.Marshal(value)
		if err != nil || bytes.Contains(encoded, quoted[1:len(quoted)-1]) {
			return false
		}
	}
	return true
}

func toolError(err error) *mcp.CallToolResult {
	var result mcp.CallToolResult
	result.SetError(err)
	return &result
}
