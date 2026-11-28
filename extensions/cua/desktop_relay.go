package cua

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "embed"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/zoumo/mass/extensions/cua/internal/driverpb"
)

// The macOS input schemas come from cua-driver 0.63.1's describe command.
// Keep discovery independent of whether any computers are online.
//
//go:embed desktop_tools.json
var desktopToolsJSON []byte

type desktopTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema struct {
		Type                 string         `json:"type"`
		AdditionalProperties bool           `json:"additionalProperties"`
		Properties           map[string]any `json:"properties"`
		Required             []string       `json:"required,omitempty"`
	} `json:"inputSchema"`
}

func (r *StaticRelay) registerDesktopTools(server *mcp.Server) {
	var tools []desktopTool
	if err := json.Unmarshal(desktopToolsJSON, &tools); err != nil {
		panic("invalid embedded Cua Driver tool schemas")
	}
	for _, tool := range tools {
		tool.InputSchema.Properties["computer_id"] = map[string]any{
			"type":        "string",
			"description": "ID of an online computer from list_computers. May be omitted when only one computer is online.",
		}
		server.AddTool(&mcp.Tool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, args, err := parseDesktopArguments(req.Params.Arguments, tool.InputSchema.Properties)
			if err != nil {
				return toolError(err), nil
			}
			target, err := r.resolveComputer(ctx, id)
			if err != nil {
				return toolError(err), nil
			}
			return r.callDesktopTool(ctx, target, tool.Name, args), nil
		})
	}
}

func parseDesktopArguments(raw json.RawMessage, properties map[string]any) (*string, map[string]json.RawMessage, error) {
	args := make(map[string]json.RawMessage)
	if len(raw) > 0 && (json.Unmarshal(raw, &args) != nil || args == nil) {
		return nil, nil, errors.New("arguments to Cua Driver must be an object")
	}
	for key := range args {
		if _, known := properties[key]; !known {
			return nil, nil, errors.New("unknown argument for Cua Driver tool")
		}
	}
	var id *string
	if value, exists := args["computer_id"]; exists && (json.Unmarshal(value, &id) != nil || id == nil) {
		return nil, nil, errors.New("computer_id must be a string")
	}
	// Keep Driver arguments in their original JSON form so IDs and nested selectors reach it unchanged.
	delete(args, "computer_id")
	return id, args, nil
}

func (r *StaticRelay) callDesktopTool(ctx context.Context, target *computer, name string, args map[string]json.RawMessage) *mcp.CallToolResult {
	arguments, err := json.Marshal(args)
	if err != nil {
		return toolError(errors.New("cannot encode Cua Driver arguments"))
	}
	const (
		// Allow get_window_state its full tree-walk budget (120 seconds) plus capture and transport time.
		driverCallTimeout = 150 * time.Second
		maxDriverResponse = 64 << 20 // Matches cua-spacesd's DriverService send limit.
	)
	ctx, cancel := context.WithTimeout(ctx, driverCallTimeout)
	defer cancel()
	client := connect.NewClient[pb.CallToolRequest, pb.CallToolResponse](r.client,
		target.url.JoinPath("cua.env.v1.DriverService", "CallTool").String(),
		connect.WithGRPCWeb(), connect.WithReadMaxBytes(maxDriverResponse))
	request := connect.NewRequest(&pb.CallToolRequest{
		Name: name, ArgumentsJson: string(arguments), Timeout: durationpb.New(driverCallTimeout),
	})
	request.Header().Set("Authorization", "Bearer "+target.token)
	response, err := client.CallUnary(ctx, request)
	if err != nil {
		return toolError(driverRPCError(ctx, err))
	}
	result, err := desktopResult(response.Msg, r.adminToken, target.token, target.url.String())
	if err != nil {
		return toolError(err)
	}
	return result
}

func driverRPCError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	code := connect.CodeOf(err)
	switch code {
	case connect.CodeUnimplemented, connect.CodeFailedPrecondition:
		return errors.New("the selected computer does not provide Cua DriverService")
	case connect.CodeNotFound:
		return errors.New("the selected computer's Cua Driver does not provide this tool")
	case connect.CodePermissionDenied:
		return errors.New("permission denied for desktop access on the selected computer")
	case connect.CodeUnauthenticated:
		return errors.New("the selected computer rejected the Relay access credential")
	case connect.CodeUnavailable:
		return errors.New("the selected computer is offline or unreachable through the Relay")
	case connect.CodeDeadlineExceeded:
		return errors.New("the Cua Driver tool call timed out")
	}
	// Upstream status details can contain arguments, paths, or credentials.
	return fmt.Errorf("request to Cua DriverService failed (%s)", code)
}

func desktopResult(response *pb.CallToolResponse, protected ...string) (*mcp.CallToolResult, error) {
	invalid := errors.New("received an unsafe or unusable result from DriverService")
	result := &mcp.CallToolResult{
		Content: make([]mcp.Content, 0, len(response.GetContent())),
		IsError: response.GetIsError(),
	}
	if structured := response.GetStructuredJson(); structured != "" {
		decoder := json.NewDecoder(strings.NewReader(structured))
		decoder.UseNumber()
		if !json.Valid([]byte(structured)) || decoder.Decode(&result.StructuredContent) != nil ||
			!safeResponse(result.StructuredContent, protected...) {
			return nil, invalid
		}
	}
	for _, part := range response.GetContent() {
		var content mcp.Content
		switch wire := part.GetContent().(type) {
		case *pb.ToolContent_Text:
			if !safeResponse(wire.Text, protected...) {
				return nil, invalid
			}
			content = &mcp.TextContent{Text: wire.Text}
		case *pb.ToolContent_Image:
			image := wire.Image
			if len(image.GetData()) == 0 || image.GetMimeType() == "" || !safeResponse(image.GetMimeType(), protected...) {
				return nil, invalid
			}
			content = &mcp.ImageContent{Data: image.GetData(), MIMEType: image.GetMimeType()}
		case *pb.ToolContent_Json:
			// Other MCP block kinds are carried in the JSON variant.
			raw := json.RawMessage(wire.Json)
			var decoded mcp.CallToolResult
			if !json.Valid(raw) || json.Unmarshal([]byte(`{"content":[`+wire.Json+`]}`), &decoded) != nil ||
				len(decoded.Content) != 1 || !safeResponse(decoded.Content[0], protected...) {
				return nil, invalid
			}
			content = decoded.Content[0]
		default:
			return nil, invalid
		}
		result.Content = append(result.Content, content)
	}
	return result, nil
}
