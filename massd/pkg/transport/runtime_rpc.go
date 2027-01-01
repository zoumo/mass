package transport

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	rpc2 "github.com/sourcegraph/jsonrpc2"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
)

var errInvalidRPCParams = errors.New("invalid JSON-RPC params")

type rpcCall func(context.Context) (any, error)

func (c *rpcConnection) dispatchCall(ctx context.Context, conn *rpc2.Conn, req *rpc2.Request, call rpcCall) {
	if c.api == nil {
		replyInternalError(ctx, conn, req.ID)
		return
	}
	result, err := call(context.WithoutCancel(ctx))
	if err != nil {
		var receipt any
		switch value := result.(type) {
		case rpcwire.PromptReceipt:
			if value.PromptID != "" {
				receipt = value
			}
		case rpcwire.InjectReceipt, rpcwire.AnswerReceipt, rpcwire.CancelReceipt:
			receipt = value
		case rpcwire.ConfigUpdatedV7:
			receipt = value.Receipt
		}
		if receipt != nil {
			replyServiceError(ctx, conn, req.ID, err, receipt)
			return
		}
		replyServiceError(ctx, conn, req.ID, err)
		return
	}
	if err := rpcwire.ValidateLossless(result); err != nil {
		slog.Default().Debug("JSON-RPC result has no lossless representation", "method", req.Method)
		replyInternalError(ctx, conn, req.ID)
		return
	}
	response := &rpc2.Response{ID: req.ID}
	if err := response.SetResult(result); err != nil {
		slog.Default().Debug("JSON-RPC result encoding failed", "method", req.Method)
		replyInternalError(ctx, conn, req.ID)
		return
	}
	if err := sendRPCResponse(ctx, conn, response); err != nil {
		replyInternalError(ctx, conn, req.ID)
	}
}

func replyServiceError(ctx context.Context, conn *rpc2.Conn, id rpc2.ID, err error, receipt ...any) {
	response := serviceErrorResponse(ctx, id, err, receipt...)
	if err := sendRPCResponse(ctx, conn, response); err != nil && response.Error.Code != rpc2.CodeInternalError {
		replyInternalError(ctx, conn, id)
	}
}

func serviceErrorResponse(ctx context.Context, id rpc2.ID, err error, receipt ...any) *rpc2.Response {
	// Only explicit Service outcomes are business errors. Unclassified Go
	// failures are implementation errors and must stay redacted.
	public, ok := publicError(err)
	if !ok || public == nil {
		return internalErrorResponse(id)
	}
	observeRPCOutcome(ctx, operationErrorType(public.Code))
	var value any = public
	if len(receipt) > 0 {
		value = struct {
			*Error
			Receipt any `json:"receipt"`
		}{public, receipt[0]}
	}
	if err := rpcwire.ValidateLossless(value); err != nil {
		return internalErrorResponse(id)
	}
	data, encodeErr := json.Marshal(value)
	if encodeErr != nil {
		return internalErrorResponse(id)
	}
	raw := json.RawMessage(data)
	return &rpc2.Response{ID: id, Error: &rpc2.Error{
		Code:    rpcwire.CodeServiceError,
		Message: public.Message,
		Data:    &raw,
	}}
}

func replyInternalError(ctx context.Context, conn *rpc2.Conn, id rpc2.ID) {
	_ = sendRPCResponse(ctx, conn, internalErrorResponse(id))
}

func internalErrorResponse(id rpc2.ID) *rpc2.Response {
	return &rpc2.Response{ID: id, Error: &rpc2.Error{Code: rpc2.CodeInternalError, Message: "Internal error"}}
}
