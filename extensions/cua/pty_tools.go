package cua

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxPTYReadBytes  = 64 * 1024
	maxPTYWaitMillis = 30_000
)

type ptyStartInput struct {
	ComputerID  *string  `json:"computer_id,omitempty" jsonschema:"Target computer ID. May be omitted when only one computer is available."`
	OperationID string   `json:"operation_id" jsonschema:"Caller-chosen start ID. Reuse this ID, argv and cwd after an uncertain start."`
	Argv        []string `json:"argv" jsonschema:"Command and arguments. Use a shell explicitly to interpret shell syntax."`
	CWD         string   `json:"cwd,omitempty" jsonschema:"Working directory on the target computer."`
}

type ptyHandleInput struct {
	Handle string `json:"handle" jsonschema:"Handle returned by pty_start in this MCP connection."`
}

type ptyReadInput struct {
	ptyHandleInput
	Cursor   uint64 `json:"cursor" jsonschema:"Byte cursor returned by pty_start or pty_read."`
	WaitMS   *int   `json:"wait_ms,omitempty" jsonschema:"Wait for new output in milliseconds. Default 1000. Use 0 to poll. Maximum 30000."`
	MaxBytes *int   `json:"max_bytes,omitempty" jsonschema:"Maximum bytes to return. Default 16384. Range 1 to 65536."`
}

type ptyWriteInput struct {
	ptyHandleInput
	Sequence   uint64  `json:"sequence" jsonschema:"Stable input sequence starting at 1. Increase by one per confirmed write."`
	Text       *string `json:"text,omitempty" jsonschema:"UTF-8 input. Specify either text or data_base64. Include a newline when the program needs one."`
	DataBase64 *string `json:"data_base64,omitempty" jsonschema:"Raw input bytes encoded as standard Base64. Specify either text or data_base64."`
}

type ptyStatus struct {
	State        string `json:"state,omitempty" jsonschema:"State observed on the computer: running or exited."`
	ExitCode     *int32 `json:"exit_code,omitempty"`
	Signal       string `json:"signal,omitempty"`
	SignalNumber int32  `json:"signal_number,omitempty"`
	TimedOut     bool   `json:"timed_out,omitempty"`
}

type ptyStartResult struct {
	Handle string `json:"handle"`
	Cursor uint64 `json:"cursor" jsonschema:"Initial read cursor. Use this as the first pty_read cursor."`
	ptyStatus
}

type ptyReadResult struct {
	OutputEndCursor uint64        `json:"output_end_cursor" jsonschema:"Latest observed output cursor. Keep reading while next_cursor is smaller."`
	NextCursor      uint64        `json:"next_cursor"`
	Output          string        `json:"output,omitempty" jsonschema:"Output when all returned bytes are valid UTF-8."`
	DataBase64      string        `json:"data_base64,omitempty" jsonschema:"All returned output bytes in standard Base64."`
	Lost            *ptyOutputGap `json:"lost,omitempty" jsonschema:"Output overwritten before this read."`
	ptyStatus
}

type ptyOutputGap struct {
	From uint64 `json:"from" jsonschema:"First unavailable offset."`
	To   uint64 `json:"to" jsonschema:"First available offset, exclusive end of the lost range."`
}

type ptyWriteResult struct {
	AppliedSequence uint64 `json:"applied_sequence"`
	Duplicate       bool   `json:"duplicate"`
}

type ptyStopResult struct {
	SignalSent bool `json:"signal_sent" jsonschema:"Cua accepted the termination signal. Use pty_read for exit status."`
	ptyStatus
}

// AcquirePTY leases the binding's PTY state. A nil handle looks up the state
// for a start. Only a start with a resolved target can create missing state.
// Release a lease once and report whether the operation passed validation.
type AcquirePTY func(ctx context.Context, handle *string, create bool) (operation context.Context, state *PTYState, release func(valid bool), err error)

func (relay *StaticRelay) registerPTY(server *mcp.Server, acquire AcquirePTY) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "pty_start",
		Description: "Start a detached PTY with stdin. The handle works across HTTP connections for the same binding. Retry an uncertain start on the same computer with the same operation_id, argv and cwd.",
	}, ptyTool(func(ctx context.Context, args ptyStartInput) (ptyStartResult, error) {
		if strings.TrimSpace(args.OperationID) == "" || len(args.OperationID) > 256 {
			return ptyStartResult{}, errors.New("operation_id must be non-blank and at most 256 bytes")
		}
		if len(args.Argv) == 0 || args.Argv[0] == "" {
			return ptyStartResult{}, errors.New("argv must begin with a command")
		}
		ctx, state, release, err := acquire(ctx, nil, false)
		if err != nil {
			return ptyStartResult{}, err
		}
		if state != nil {
			return state.start(ctx, args, nil, release)
		}
		target, err := relay.resolveComputer(ctx, args.ComputerID)
		if err != nil {
			return ptyStartResult{}, err
		}
		ctx, state, release, err = acquire(ctx, nil, true)
		if err != nil {
			return ptyStartResult{}, err
		}
		return state.start(ctx, args, target, release)
	}))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "pty_read",
		Description: "Read PTY output and process status from a byte cursor. Reuse the same cursor on a failed call and use next_cursor after success.",
	}, ptyTool(func(ctx context.Context, args ptyReadInput) (ptyReadResult, error) {
		wait, limit := 1000, 16*1024
		if args.WaitMS != nil {
			wait = *args.WaitMS
		}
		if args.MaxBytes != nil {
			limit = *args.MaxBytes
		}
		if wait < 0 || wait > maxPTYWaitMillis || limit < 1 || limit > maxPTYReadBytes {
			return ptyReadResult{}, errors.New("wait_ms must be 0 to 30000 and max_bytes must be 1 to 65536")
		}
		return withPTY(ctx, acquire, args.Handle, func(process *ptyProcess, ctx context.Context) (ptyReadResult, error) {
			return process.read(ctx, args.Cursor, time.Duration(wait)*time.Millisecond, limit)
		})
	}))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "pty_write",
		Description: "Write bytes to the PTY. Start at sequence 1 and retry an uncertain write with the same sequence and bytes.",
	}, ptyTool(func(ctx context.Context, args ptyWriteInput) (ptyWriteResult, error) {
		if args.Sequence == 0 {
			return ptyWriteResult{}, errors.New("sequence must be positive")
		}
		var data []byte
		switch {
		case args.Text != nil && args.DataBase64 == nil:
			data = []byte(*args.Text)
		case args.Text == nil && args.DataBase64 != nil:
			decoded, err := base64.StdEncoding.DecodeString(*args.DataBase64)
			if err != nil {
				return ptyWriteResult{}, errors.New("data_base64 must contain valid standard Base64")
			}
			data = decoded
		default:
			return ptyWriteResult{}, errors.New("specify either text or data_base64")
		}
		if len(data) == 0 {
			return ptyWriteResult{}, errors.New("PTY input must contain at least one byte")
		}
		return withPTY(ctx, acquire, args.Handle, func(process *ptyProcess, ctx context.Context) (ptyWriteResult, error) {
			return process.write(ctx, args.Sequence, data)
		})
	}))
	mcp.AddTool(server, &mcp.Tool{
		Name:        "pty_stop",
		Description: "Request termination of the PTY process group. Use pty_read to observe the exit status.",
	}, ptyTool(func(ctx context.Context, args ptyHandleInput) (ptyStopResult, error) {
		return withPTY(ctx, acquire, args.Handle, (*ptyProcess).stop)
	}))
}

func withPTY[Out any](ctx context.Context, acquire AcquirePTY, handle string, call func(*ptyProcess, context.Context) (Out, error)) (Out, error) {
	var empty Out
	ctx, state, release, err := acquire(ctx, &handle, false)
	if err != nil {
		return empty, err
	}
	process := state.process(handle)
	if process == nil {
		release(false)
		return empty, ErrPTYHandleUnavailable
	}
	defer release(true)
	return call(process, ctx)
}

func ptyTool[In, Out any](call func(context.Context, In) (Out, error)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
		out, err := call(ctx, args)
		return nil, out, err
	}
}
