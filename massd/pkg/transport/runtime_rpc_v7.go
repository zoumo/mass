package transport

import (
	"context"
	"encoding/json"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type runtimeV7RefParams struct {
	RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
}

func (c *rpcConnection) prepareRuntimeV7Call(method string, raw *json.RawMessage) (rpcCall, bool, error) {
	switch method {
	case "runtime/create":
		var params struct {
			Metadata *objectCreateMetadataRPC `json:"metadata"`
			Spec     resource.RuntimeSpec     `json:"spec"`
		}
		if decodeFixedObject(raw, &params) != nil || params.Metadata == nil || !completeRuntimeSpec(params.Spec) {
			return nil, true, errInvalidRPCParams
		}
		metadata, err := objectMetadataFromRPC(*params.Metadata)
		if err != nil {
			return nil, true, err
		}
		return func(context.Context) (any, error) {
			return c.api.CreateRuntime(resource.Runtime{Metadata: metadata, Spec: params.Spec})
		}, true, nil
	case "runtime/update":
		var params struct {
			runtimeV7RefParams
			Spec resource.RuntimeSpec `json:"spec"`
		}
		if decodeFixedObject(raw, &params) != nil || params.RuntimeRef.Name == "" || !completeRuntimeSpec(params.Spec) {
			return nil, true, errInvalidRPCParams
		}
		return func(context.Context) (any, error) {
			return c.api.UpdateRuntime(params.RuntimeRef.Name, params.Spec)
		}, true, nil
	case "runtime/listModels":
		var params struct {
			runtimeV7RefParams
			Refresh json.RawMessage `json:"refresh"`
		}
		if decodeFixedObject(raw, &params) != nil || params.RuntimeRef.Name == "" {
			return nil, true, errInvalidRPCParams
		}
		refresh, err := decodeOptionalValue[bool](params.Refresh)
		if err != nil {
			return nil, true, err
		}
		return func(ctx context.Context) (any, error) {
			return c.api.ListRuntimeModels(ctx, params.RuntimeRef.Name, refresh != nil && *refresh)
		}, true, nil
	case "runtime/list":
		var params observeV7Params
		if raw != nil && decodeFixedObject(raw, &params) != nil {
			return nil, true, errInvalidRPCParams
		}
		var filter struct {
			Type  json.RawMessage `json:"type"`
			State json.RawMessage `json:"state"`
		}
		page, err := decodeObserveV7(params, &filter)
		kind, kindErr := decodeOptionalString(filter.Type, false)
		state, stateErr := decodeOptionalString(filter.State, false)
		if err != nil || kindErr != nil || stateErr != nil {
			return nil, true, errInvalidRPCParams
		}
		return func(context.Context) (any, error) {
			return c.api.ListRuntimePage(resource.RuntimeQuery{Type: kind, State: state}, page)
		}, true, nil
	case "runtime/get", "runtime/start", "runtime/stop", "runtime/delete":
		var params runtimeV7RefParams
		if decodeFixedObject(raw, &params) != nil || params.RuntimeRef.Name == "" {
			return nil, true, errInvalidRPCParams
		}
		name := params.RuntimeRef.Name
		switch method {
		case "runtime/get":
			return func(context.Context) (any, error) { return c.api.GetRuntime(name) }, true, nil
		case "runtime/start":
			return func(ctx context.Context) (any, error) { return c.api.StartRuntime(ctx, name) }, true, nil
		case "runtime/stop":
			return func(ctx context.Context) (any, error) { return c.api.StopRuntime(ctx, name) }, true, nil
		default:
			return func(context.Context) (any, error) { return nil, c.api.DeleteRuntime(name) }, true, nil
		}
	default:
		return nil, false, nil
	}
}

func completeRuntimeSpec(spec resource.RuntimeSpec) bool {
	return spec.Type != "" && spec.Config != nil
}
