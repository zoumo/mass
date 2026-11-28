package cua

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/zoumo/mass/extensions/cua/internal/processpb"
)

const (
	spaceBashTool              = "space_bash"
	shortCommandDefaultSeconds = 60
	shortCommandMaxSeconds     = 24 * 60 * 60
	shortCommandReplyGrace     = 10 * time.Second
	shortCommandOutputChars    = 16_000
	shortCommandOutputBytes    = shortCommandOutputChars * utf8.UTFMax
	shortCommandMaxMessage     = 1 << 20
)

type shortCommandInput struct {
	ComputerID *string
	Command    string
	Timeout    *uint64
}

func decodeShortCommandArguments(raw json.RawMessage) (shortCommandInput, error) {
	var fields map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &fields) != nil {
		return shortCommandInput{}, errors.New("space_bash arguments must be an object")
	}
	for key := range fields {
		switch key {
		case "computer_id", "command", "timeout":
		default:
			return shortCommandInput{}, errors.New("space_bash only accepts computer_id, command and timeout")
		}
	}
	var input shortCommandInput
	if value, exists := fields["computer_id"]; exists && (json.Unmarshal(value, &input.ComputerID) != nil || input.ComputerID == nil) {
		return shortCommandInput{}, errors.New("computer_id must be a string")
	}
	var command *string
	if json.Unmarshal(fields["command"], &command) != nil || command == nil {
		return shortCommandInput{}, errors.New("command must be a string")
	}
	input.Command = *command
	if value, exists := fields["timeout"]; exists && (json.Unmarshal(value, &input.Timeout) != nil || input.Timeout == nil) {
		return shortCommandInput{}, errors.New("timeout must be an unsigned integer")
	}
	return input, nil
}

type shortCommandResult struct {
	Stdout           string `json:"stdout"`
	Stderr           string `json:"stderr"`
	ExitCode         *int32 `json:"exit_code"`
	Signal           string `json:"signal,omitempty"`
	TimedOut         bool   `json:"timed_out"`
	Error            string `json:"error,omitempty"`
	StdoutTruncated  bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated  bool   `json:"stderr_truncated,omitempty"`
	OutputIncomplete bool   `json:"output_incomplete,omitempty"`
}

func (r *StaticRelay) registerShortCommand(server *mcp.Server) {
	redact := strings.NewReplacer(r.adminToken, "[redacted]", r.accessToken, "[redacted]")
	server.AddTool(&mcp.Tool{
		Name:        spaceBashTool,
		Description: "Run a short shell command on an online computer. Returns stdout, stderr and the exit status.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"command"},
			"properties": map[string]any{
				"computer_id": map[string]any{"type": "string", "description": "Target computer ID. May be omitted when only one computer is online."},
				"command":     map[string]any{"type": "string", "description": "Shell command line."},
				"timeout":     map[string]any{"type": "integer", "minimum": 0, "description": "Timeout in seconds, default 60. Clamped to 1 through 86400."},
			},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := decodeShortCommandArguments(req.Params.Arguments)
		if err != nil {
			return toolError(err), nil
		}
		target, err := r.resolveComputer(ctx, args.ComputerID)
		if err != nil {
			return toolError(err), nil
		}
		client := newProcessClient(r.client, target)
		capabilityContext, cancel := context.WithTimeout(ctx, ptyRPCTimeout)
		command, flag, err := client.shell(capabilityContext)
		cancel()
		if err != nil {
			return toolError(err), nil
		}

		seconds := uint64(shortCommandDefaultSeconds)
		if args.Timeout != nil {
			seconds = min(max(*args.Timeout, 1), shortCommandMaxSeconds)
		}
		timeout := time.Duration(seconds) * time.Second
		result, err := client.runShortCommand(ctx, &pb.ProcessConfig{
			Command: command, Args: []string{flag, args.Command}, Timeout: durationpb.New(timeout),
		}, redact)
		if err != nil {
			return toolError(err), nil
		}
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: result.render()}},
			StructuredContent: result,
		}, nil
	})
}

func (c *processClient) runShortCommand(ctx context.Context, config *pb.ProcessConfig, redact *strings.Replacer) (shortCommandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, config.GetTimeout().AsDuration()+shortCommandReplyGrace)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return shortCommandResult{}, err
	}
	req := processRequest(c, &pb.StartProcessRequest{Config: config, KillOnDisconnect: true})
	stream, err := c.start.CallServerStream(ctx, req)
	if err != nil {
		return shortCommandResult{}, shortCommandStartError(ctx, err)
	}
	defer stream.Close()
	if !stream.Receive() {
		return shortCommandResult{}, shortCommandStartError(ctx, stream.Err())
	}
	start := stream.Msg().GetEvent().GetStart()
	if start == nil {
		return shortCommandResult{}, errors.New("short command outcome unknown: missing start event from Cua")
	}

	var stdout, stderr shortCommandOutput
	var offset uint64
	var incomplete bool
	for stream.Receive() {
		switch payload := stream.Msg().GetEvent().GetEvent().(type) {
		case *pb.ProcessEvent_Data:
			data := payload.Data
			incomplete = incomplete || data.GetOffset() != offset
			var chunk []byte
			switch output := data.GetOutput().(type) {
			case *pb.ProcessData_Stdout:
				chunk = output.Stdout
				stdout.append(chunk)
			case *pb.ProcessData_Stderr:
				chunk = output.Stderr
				stderr.append(chunk)
			default:
				return shortCommandResult{}, errors.New("short command outcome unknown: unexpected output stream from Cua")
			}
			offset = data.GetOffset() + uint64(len(chunk))
		case *pb.ProcessEvent_End:
			end := payload.End
			signal := processSignalName(end)
			if end == nil || end.GetLost() || (end.ExitCode == nil && signal == "" && !end.GetTimedOut() && end.GetError() == "") {
				return shortCommandResult{}, errors.New("short command outcome unknown: Cua did not report an exit status")
			}
			result := shortCommandResult{
				ExitCode: end.ExitCode, Signal: signal, TimedOut: end.GetTimedOut(),
				OutputIncomplete: incomplete || offset < start.GetOutputEndOffset(),
			}
			result.Signal = redact.Replace(result.Signal)
			if end.GetError() != "" {
				result.Error = "Cua could not start or supervise the command"
			}
			result.Stdout, result.StdoutTruncated = stdout.text(redact)
			result.Stderr, result.StderrTruncated = stderr.text(redact)
			return result, nil
		}
	}
	return shortCommandResult{}, fmt.Errorf("short command outcome unknown: %w", missingProcessEvent(ctx, "StartProcess", stream.Err()))
}

func shortCommandStartError(ctx context.Context, err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodePermissionDenied, connect.CodeInvalidArgument, connect.CodeUnimplemented:
		return processRPCError(ctx, "StartProcess", err)
	default:
		return fmt.Errorf("short command outcome unknown: %w", missingProcessEvent(ctx, "StartProcess", err))
	}
}

type shortCommandOutput struct {
	data      []byte
	truncated bool
}

func (o *shortCommandOutput) append(chunk []byte) {
	switch {
	case len(chunk) >= shortCommandOutputBytes:
		o.truncated = o.truncated || len(o.data)+len(chunk) > shortCommandOutputBytes
		o.data = append(o.data[:0], chunk[len(chunk)-shortCommandOutputBytes:]...)
	default:
		// Compact in batches to keep small writes cheap after the tail fills.
		if len(o.data)+len(chunk) > 2*shortCommandOutputBytes {
			copy(o.data, o.data[len(o.data)-shortCommandOutputBytes:])
			o.data = o.data[:shortCommandOutputBytes]
			o.truncated = true
		}
		o.data = append(o.data, chunk...)
	}
}

func (o *shortCommandOutput) text(redact *strings.Replacer) (string, bool) {
	text := redact.Replace(strings.ToValidUTF8(string(o.data), "\uFFFD"))
	if count := utf8.RuneCountInString(text); count > shortCommandOutputChars {
		drop := count - shortCommandOutputChars
		for i := range text {
			if drop == 0 {
				text = text[i:]
				break
			}
			drop--
		}
		return text, true
	}
	return text, o.truncated
}

func (r shortCommandResult) render() string {
	var parts []string
	if r.StdoutTruncated {
		parts = append(parts, "[stdout truncated]")
	}
	if stdout := strings.TrimRightFunc(r.Stdout, unicode.IsSpace); stdout != "" {
		parts = append(parts, stdout)
	}
	if stderr := strings.TrimRightFunc(r.Stderr, unicode.IsSpace); stderr != "" || r.StderrTruncated {
		parts = append(parts, "[stderr]")
		if r.StderrTruncated {
			parts = append(parts, "[stderr truncated]")
		}
		if stderr != "" {
			parts = append(parts, stderr)
		}
	}
	if r.OutputIncomplete {
		parts = append(parts, "[incomplete output from Cua]")
	}
	if r.Error != "" {
		parts = append(parts, "[error] "+r.Error)
	}
	if r.TimedOut {
		parts = append(parts, "[timed out]")
	}
	switch {
	case r.ExitCode != nil:
		parts = append(parts, fmt.Sprintf("[exit %d]", *r.ExitCode))
	case r.Signal != "":
		parts = append(parts, "[signal "+r.Signal+"]")
	}
	return strings.Join(parts, "\n")
}

func toolError(err error) *mcp.CallToolResult {
	var result mcp.CallToolResult
	result.SetError(err)
	return &result
}
