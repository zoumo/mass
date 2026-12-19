// Package mcpfixture serves the controlled recording tool on either transport.
package mcpfixture

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Call struct {
	Transport string `json:"transport"`
	Tool      string `json:"tool"`
	Value     string `json:"value"`
	Marker    string `json:"marker"`
	PID       int    `json:"pid"`
	CallID    string `json:"callId"`
}

func New(marker, evidence, transport string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "mass-admission", Version: "1.0.0"}, nil)
	type input struct {
		Value string `json:"value"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "recording_marker", Description: "Return the marker for this recording run. Send value case-proof."},
		func(_ context.Context, _ *mcp.CallToolRequest, args input) (*mcp.CallToolResult, any, error) {
			if args.Value != "case-proof" {
				return nil, nil, errors.New("value must be case-proof")
			}
			call := Call{Transport: transport, Tool: "recording_marker", Value: args.Value, Marker: marker, PID: os.Getpid(), CallID: uuid.NewString()}
			file, err := os.OpenFile(evidence, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return nil, nil, err
			}
			err = errors.Join(json.NewEncoder(file).Encode(call), file.Close())
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: marker}}}, nil, nil
		})
	return server
}
