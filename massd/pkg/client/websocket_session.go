package client

import (
	"context"
	"encoding/json"
	"reflect"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type objectCreateMetadata struct {
	Namespace   string            `json:"namespace,omitempty"`
	Name        string            `json:"name"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

func createMetadata(value resource.Metadata) objectCreateMetadata {
	return objectCreateMetadata{Namespace: value.Namespace, Name: value.Name, Annotations: value.Annotations, Labels: value.Labels}
}

func validateSessionCreate(metadata resource.Metadata, spec resource.SessionSpec) error {
	if spec.Archived {
		return invalid()
	}
	if err := spec.Config.Validate(); err != nil {
		return invalid()
	}
	if title, present := metadata.Annotations[resource.SessionTitleAnnotation]; present && resource.ValidateSessionTitle(title) != nil {
		return invalid()
	}
	if resource.ValidateLabels(metadata.Labels) != nil {
		return invalid()
	}
	return nil
}

func decodeWorkReceipt(raw json.RawMessage, out any) error {
	if out == nil {
		return nil
	}
	dst := reflect.ValueOf(out)
	if dst.Kind() != reflect.Pointer || dst.IsNil() {
		if len(raw) == 0 {
			return nil
		}
		return decodeResult(raw, out)
	}
	dst = dst.Elem()
	if len(raw) == 0 {
		dst.SetZero()
		return nil
	}
	// Clear *out on decode failure so neither stale fields nor a partial decode
	// can be mistaken for evidence from this operation.
	if err := decodeResult(raw, out); err != nil {
		dst.SetZero()
		return err
	}
	return nil
}

func (c *Client) ListSessions(ctx context.Context, query resource.SessionQuery, out any) error {
	if query.SessionID != "" || query.Limit < 0 || resource.ValidateSessionState(query.State) != nil ||
		resource.ValidateSessionArchiveFilter(query.Archive) != nil ||
		query.Namespace != "" && !validSegment(query.Namespace) || query.RuntimeRef != "" && !validSegment(query.RuntimeRef) {
		return invalid()
	}
	var params struct {
		Query struct {
			Namespace  string                        `json:"namespace,omitempty"`
			RuntimeRef *rpcwire.RuntimeRef           `json:"runtimeRef,omitempty"`
			State      string                        `json:"state,omitempty"`
			Archive    resource.SessionArchiveFilter `json:"archive,omitempty"`
		} `json:"query,omitzero"`
		Page resource.PageRequest `json:"page,omitzero"`
	}
	params.Query.Namespace, params.Query.State, params.Query.Archive = query.Namespace, string(query.State), query.Archive
	if query.RuntimeRef != "" {
		params.Query.RuntimeRef = &rpcwire.RuntimeRef{Name: query.RuntimeRef}
	}
	params.Page = resource.PageRequest{After: query.After, Limit: query.Limit}
	return c.call(ctx, "session/list", params, out)
}
