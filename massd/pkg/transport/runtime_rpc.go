package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	rpc2 "github.com/sourcegraph/jsonrpc2"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

var errInvalidRPCParams = errors.New("invalid JSON-RPC params")

type rpcCall func(context.Context) (any, error)

type runtimeCreateRPCParams struct {
	Input *runtimeCreateRPC `json:"input"`
}
type runtimeCreateRPC struct {
	Metadata json.RawMessage       `json:"metadata"`
	Spec     *resource.RuntimeSpec `json:"spec"`
}
type runtimeRefRPCParams struct {
	RuntimeRef *string `json:"runtimeRef"`
}
type runtimeUpdateRPCParams struct {
	RuntimeRef *string               `json:"runtimeRef"`
	Spec       *resource.RuntimeSpec `json:"spec"`
}
type runtimeListRPCParams struct {
	Query json.RawMessage `json:"query"`
}

func (c *rpcConnection) prepareRuntimeCall(method string, raw *json.RawMessage) (rpcCall, bool, error) {
	switch method {
	case "runtime/create":
		var params runtimeCreateRPCParams
		if err := decodeRPCParams(raw, &params); err != nil || params.Input == nil || len(params.Input.Metadata) == 0 || params.Input.Spec == nil {
			return nil, true, errInvalidRPCParams
		}
		input := params.Input
		metadata, err := decodeObjectMetadata(input.Metadata)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) {
			return c.api.CreateRuntime(resource.Runtime{
				Metadata: metadata,
				Spec:     *input.Spec,
			})
		}, true, nil

	case "runtime/get":
		ref, err := decodeRuntimeRef(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) { return c.api.GetRuntime(ref) }, true, nil

	case "runtime/list":
		query, err := decodeRuntimeQuery(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) { return c.api.ListRuntimes(query) }, true, nil

	case "runtime/update":
		var params runtimeUpdateRPCParams
		if err := decodeRPCParams(raw, &params); err != nil || params.RuntimeRef == nil || params.Spec == nil {
			return nil, true, errInvalidRPCParams
		}
		ref, spec := *params.RuntimeRef, *params.Spec
		return func(context.Context) (any, error) { return c.api.UpdateRuntime(ref, spec) }, true, nil

	case "runtime/start":
		ref, err := decodeRuntimeRef(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.StartRuntime(ctx, ref)
		}, true, nil

	case "runtime/listModels":
		var params struct {
			RuntimeRef *string         `json:"runtimeRef"`
			Refresh    json.RawMessage `json:"refresh"`
		}
		if err := decodeRPCParams(raw, &params); err != nil || params.RuntimeRef == nil {
			return nil, true, errInvalidRPCParams
		}
		refresh, err := decodeOptionalValue[bool](params.Refresh)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.ListRuntimeModels(ctx, *params.RuntimeRef, refresh != nil && *refresh)
		}, true, nil

	case "runtime/stop":
		ref, err := decodeRuntimeRef(raw)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.StopRuntime(ctx, ref)
		}, true, nil

	case "runtime/delete":
		ref, err := decodeRuntimeRef(raw)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) { return nil, c.api.DeleteRuntime(ref) }, true, nil

	default:
		return nil, false, nil
	}
}

func decodeRPCParams(raw *json.RawMessage, out any) error {
	if raw == nil {
		return errInvalidRPCParams
	}
	data := bytes.TrimSpace(*raw)
	if len(data) == 0 || data[0] != '{' || rpcwire.DecodeStrict(data, out) != nil {
		return errInvalidRPCParams
	}
	return nil
}

func decodeRuntimeRef(raw *json.RawMessage) (string, error) {
	var params runtimeRefRPCParams
	if err := decodeRPCParams(raw, &params); err != nil || params.RuntimeRef == nil {
		return "", errInvalidRPCParams
	}
	return *params.RuntimeRef, nil
}

func decodeRuntimeQuery(raw *json.RawMessage) (resource.RuntimeQuery, error) {
	var params runtimeListRPCParams
	if raw != nil {
		if err := decodeRPCParams(raw, &params); err != nil {
			return resource.RuntimeQuery{}, err
		}
	}
	var query resource.RuntimeQuery
	if len(params.Query) == 0 {
		return query, nil
	}
	if bytes.Equal(bytes.TrimSpace(params.Query), []byte("null")) {
		return query, errInvalidRPCParams
	}
	if rpcwire.DecodeStrict(params.Query, &query) != nil {
		return query, errInvalidRPCParams
	}
	return query, nil
}

func (c *rpcConnection) dispatchCall(ctx context.Context, conn *rpc2.Conn, req *rpc2.Request, call rpcCall) {
	if c.api == nil {
		replyInternalError(ctx, conn, req.ID)
		return
	}
	result, err := call(context.WithoutCancel(ctx))
	if err != nil {
		var receipt any
		switch req.Method {
		case "session/prompt":
			if value, ok := result.(rpcwire.PromptReceipt); ok && value.PromptID != "" {
				receipt = value
			}
		case "session/cancel":
			if value, ok := result.(runtime.CancelReceipt); ok {
				receipt = value
			}
		case "session/inject":
			if value, ok := result.(runtime.InjectReceipt); ok {
				receipt = value
			}
		case "session/setConfig":
			if value, ok := result.(resource.ConfigUpdated); ok {
				receipt = value.Receipt
			}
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
