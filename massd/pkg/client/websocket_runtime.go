package client

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type runtimeCreateInput struct {
	Metadata objectCreateMetadata `json:"metadata"`
	Spec     resource.RuntimeSpec `json:"spec"`
}
type runtimeRefParams struct {
	RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
}
type runtimeUpdateParams struct {
	RuntimeRef rpcwire.RuntimeRef   `json:"runtimeRef"`
	Spec       resource.RuntimeSpec `json:"spec"`
}

// CreateRuntime registers Runtime metadata and spec without starting a Core.
func (c *Client) CreateRuntime(ctx context.Context, v resource.Runtime, out any) error {
	if resource.ValidateLabels(v.Metadata.Labels) != nil {
		return invalid()
	}
	if err := events.CheckDynamicJSON(map[string]any(v.Spec.Config)); err != nil {
		return invalid()
	}
	input := runtimeCreateInput{
		Metadata: createMetadata(v.Metadata),
		Spec:     v.Spec,
	}
	return c.callWork(ctx, "runtime/create", input, out)
}

// GetRuntime returns one persistent Runtime without side effects.
func (c *Client) GetRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.call(ctx, "runtime/get", runtimeRefParams{RuntimeRef: rpcwire.RuntimeRef{Name: name}}, out)
}

// ListRuntimes reads the first page matching the optional query.
func (c *Client) ListRuntimes(ctx context.Context, q resource.RuntimeQuery, out any) error {
	return c.ListRuntimePage(ctx, q, resource.PageRequest{}, out)
}

// ListRuntimePage uses the v7 Runtime list binding and returns items and next.
func (c *Client) ListRuntimePage(ctx context.Context, q resource.RuntimeQuery, page resource.PageRequest, out any) error {
	if page.Limit < 0 {
		return invalid()
	}
	params := struct {
		Query resource.RuntimeQuery `json:"query,omitzero"`
		Page  resource.PageRequest  `json:"page,omitzero"`
	}{q, page}
	return c.call(ctx, "runtime/list", params, out)
}

// UpdateRuntime replaces the complete desired spec.
func (c *Client) UpdateRuntime(ctx context.Context, name string, spec resource.RuntimeSpec, out any) error {
	if err := events.CheckDynamicJSON(map[string]any(spec.Config)); err != nil {
		return invalid()
	}
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/update", runtimeUpdateParams{RuntimeRef: rpcwire.RuntimeRef{Name: name}, Spec: spec}, out)
}

// StartRuntime starts an unstarted Runtime and returns its current state.
func (c *Client) StartRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/start", runtimeRefParams{RuntimeRef: rpcwire.RuntimeRef{Name: name}}, out)
}

func (c *Client) ListRuntimeModels(ctx context.Context, name string, refresh bool, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/listModels", struct {
		RuntimeRef rpcwire.RuntimeRef `json:"runtimeRef"`
		Refresh    bool               `json:"refresh,omitempty"`
	}{RuntimeRef: rpcwire.RuntimeRef{Name: name}, Refresh: refresh}, out)
}

// StopRuntime waits for the Runtime's complete release and settlement.
func (c *Client) StopRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/stop", runtimeRefParams{RuntimeRef: rpcwire.RuntimeRef{Name: name}}, out)
}

// DeleteRuntime removes a stopped, unreferenced Runtime.
func (c *Client) DeleteRuntime(ctx context.Context, name string) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/delete", runtimeRefParams{RuntimeRef: rpcwire.RuntimeRef{Name: name}}, nil)
}

func decodeResult(raw json.RawMessage, out any) error {
	dst := reflect.ValueOf(out)
	if !dst.IsValid() || dst.Kind() != reflect.Pointer || dst.IsNil() {
		return decodeRaw(raw, out)
	}
	// Decode into a fresh zero value so omitted JSON fields never leave stale
	// values in a reused destination, and a decode error never mutates *out.
	replacement := reflect.New(dst.Type().Elem())
	if err := decodeRaw(raw, replacement.Interface()); err != nil {
		return err
	}
	dst.Elem().Set(replacement.Elem())
	return nil
}

func decodeRaw(raw json.RawMessage, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(out)
}
