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

type runtimeCreateParams struct {
	Input runtimeCreateInput `json:"input"`
}
type runtimeCreateInput struct {
	Metadata objectCreateMetadata `json:"metadata"`
	Spec     resource.RuntimeSpec `json:"spec"`
}
type runtimeRefParams struct {
	RuntimeRef any `json:"runtimeRef"`
}
type runtimeUpdateParams struct {
	RuntimeRef any                  `json:"runtimeRef"`
	Spec       resource.RuntimeSpec `json:"spec"`
}
type runtimeListParams struct {
	Query *resource.RuntimeQuery `json:"query,omitempty"`
}

// RuntimeClient binds the Runtime request shapes without changing the connection handshake.
type RuntimeClient struct {
	client *Client
	v7     bool
}

// Runtime returns the currently published Runtime method binding.
func (c *Client) Runtime() RuntimeClient { return RuntimeClient{client: c} }

// RuntimeV7 returns the isolated v7 Runtime binding for contract fixtures, not the released endpoint.
func (c *Client) RuntimeV7() RuntimeClient { return RuntimeClient{client: c, v7: true} }

func (r RuntimeClient) ref(name string) any {
	if r.v7 {
		return rpcwire.RuntimeRef{Name: name}
	}
	return name
}

// CreateRuntime registers Runtime metadata and spec without starting a Core.
func (c *Client) CreateRuntime(ctx context.Context, v resource.Runtime, out any) error {
	return c.Runtime().CreateRuntime(ctx, v, out)
}

func (r RuntimeClient) CreateRuntime(ctx context.Context, v resource.Runtime, out any) error {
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
	if r.v7 {
		return r.client.callWork(ctx, "runtime/create", input, out)
	}
	return r.client.callWork(ctx, "runtime/create", runtimeCreateParams{Input: input}, out)
}

// GetRuntime returns one persistent Runtime without side effects.
func (c *Client) GetRuntime(ctx context.Context, name string, out any) error {
	return c.Runtime().GetRuntime(ctx, name, out)
}

func (r RuntimeClient) GetRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return r.client.call(ctx, "runtime/get", runtimeRefParams{RuntimeRef: r.ref(name)}, out)
}

// ListRuntimes returns all registered Runtimes matching the optional query.
func (c *Client) ListRuntimes(ctx context.Context, q resource.RuntimeQuery, out any) error {
	return c.Runtime().ListRuntimes(ctx, q, out)
}

func (r RuntimeClient) ListRuntimes(ctx context.Context, q resource.RuntimeQuery, out any) error {
	if r.v7 {
		return r.ListRuntimePage(ctx, q, resource.PageRequest{}, out)
	}
	params := runtimeListParams{}
	if q != (resource.RuntimeQuery{}) {
		params.Query = &q
	}
	return r.client.call(ctx, "runtime/list", params, out)
}

// ListRuntimePage uses the v7 Runtime list binding and returns items and next.
func (r RuntimeClient) ListRuntimePage(ctx context.Context, q resource.RuntimeQuery, page resource.PageRequest, out any) error {
	if !r.v7 || page.Limit < 0 {
		return invalid()
	}
	params := struct {
		Query resource.RuntimeQuery `json:"query,omitzero"`
		Page  resource.PageRequest  `json:"page,omitzero"`
	}{q, page}
	return r.client.call(ctx, "runtime/list", params, out)
}

// UpdateRuntime replaces the complete desired spec.
func (c *Client) UpdateRuntime(ctx context.Context, name string, spec resource.RuntimeSpec, out any) error {
	return c.Runtime().UpdateRuntime(ctx, name, spec, out)
}

func (r RuntimeClient) UpdateRuntime(ctx context.Context, name string, spec resource.RuntimeSpec, out any) error {
	if err := events.CheckDynamicJSON(map[string]any(spec.Config)); err != nil {
		return invalid()
	}
	if !validSegment(name) {
		return invalid()
	}
	return r.client.callWork(ctx, "runtime/update", runtimeUpdateParams{RuntimeRef: r.ref(name), Spec: spec}, out)
}

// StartRuntime starts an unstarted Runtime and returns its current state.
func (c *Client) StartRuntime(ctx context.Context, name string, out any) error {
	return c.Runtime().StartRuntime(ctx, name, out)
}

func (r RuntimeClient) StartRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return r.client.callWork(ctx, "runtime/start", runtimeRefParams{RuntimeRef: r.ref(name)}, out)
}

func (c *Client) ListRuntimeModels(ctx context.Context, name string, refresh bool, out any) error {
	return c.Runtime().ListRuntimeModels(ctx, name, refresh, out)
}

func (r RuntimeClient) ListRuntimeModels(ctx context.Context, name string, refresh bool, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return r.client.callWork(ctx, "runtime/listModels", struct {
		RuntimeRef any  `json:"runtimeRef"`
		Refresh    bool `json:"refresh,omitempty"`
	}{RuntimeRef: r.ref(name), Refresh: refresh}, out)
}

// StopRuntime waits for the Runtime's complete release and settlement.
func (c *Client) StopRuntime(ctx context.Context, name string, out any) error {
	return c.Runtime().StopRuntime(ctx, name, out)
}

func (r RuntimeClient) StopRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return r.client.callWork(ctx, "runtime/stop", runtimeRefParams{RuntimeRef: r.ref(name)}, out)
}

// DeleteRuntime removes a stopped, unreferenced Runtime.
func (c *Client) DeleteRuntime(ctx context.Context, name string) error {
	return c.Runtime().DeleteRuntime(ctx, name)
}

func (r RuntimeClient) DeleteRuntime(ctx context.Context, name string) error {
	if !validSegment(name) {
		return invalid()
	}
	return r.client.callWork(ctx, "runtime/delete", runtimeRefParams{RuntimeRef: r.ref(name)}, nil)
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
