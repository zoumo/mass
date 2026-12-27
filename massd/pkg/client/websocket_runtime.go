package client

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"

	"github.com/zoumo/mass/massd/pkg/events"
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
	RuntimeRef string `json:"runtimeRef"`
}
type runtimeUpdateParams struct {
	RuntimeRef string               `json:"runtimeRef"`
	Spec       resource.RuntimeSpec `json:"spec"`
}
type runtimeListParams struct {
	Query *resource.RuntimeQuery `json:"query,omitempty"`
}

// CreateRuntime registers Runtime metadata and spec without starting a Core.
func (c *Client) CreateRuntime(ctx context.Context, v resource.Runtime, out any) error {
	if resource.ValidateLabels(v.Metadata.Labels) != nil {
		return invalid()
	}
	if err := events.CheckDynamicJSON(map[string]any(v.Spec.Config)); err != nil {
		return invalid()
	}
	params := runtimeCreateParams{Input: runtimeCreateInput{
		Metadata: createMetadata(v.Metadata),
		Spec:     v.Spec,
	}}
	return c.callWork(ctx, "runtime/create", params, out)
}

// GetRuntime returns one persistent Runtime without side effects.
func (c *Client) GetRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.call(ctx, "runtime/get", runtimeRefParams{RuntimeRef: name}, out)
}

// ListRuntimes returns all registered Runtimes matching the optional query.
func (c *Client) ListRuntimes(ctx context.Context, q resource.RuntimeQuery, out any) error {
	params := runtimeListParams{}
	if q != (resource.RuntimeQuery{}) {
		params.Query = &q
	}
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
	return c.callWork(ctx, "runtime/update", runtimeUpdateParams{RuntimeRef: name, Spec: spec}, out)
}

// StartRuntime starts an unstarted Runtime and returns its current state.
func (c *Client) StartRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/start", runtimeRefParams{RuntimeRef: name}, out)
}

func (c *Client) ListRuntimeModels(ctx context.Context, name string, refresh bool, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/listModels", struct {
		RuntimeRef string `json:"runtimeRef"`
		Refresh    bool   `json:"refresh,omitempty"`
	}{RuntimeRef: name, Refresh: refresh}, out)
}

// StopRuntime waits for the Runtime's complete release and settlement.
func (c *Client) StopRuntime(ctx context.Context, name string, out any) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/stop", runtimeRefParams{RuntimeRef: name}, out)
}

// DeleteRuntime removes a stopped, unreferenced Runtime.
func (c *Client) DeleteRuntime(ctx context.Context, name string) error {
	if !validSegment(name) {
		return invalid()
	}
	return c.callWork(ctx, "runtime/delete", runtimeRefParams{RuntimeRef: name}, nil)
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
