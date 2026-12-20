package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// Strip tracing metadata before strict decoding and computing business idempotency digests.
func (s *Store) roleTraceInput(ctx context.Context, b sessionpkg.SessionBinding, raw []byte, tool string) ([]byte, trace.SpanContext, error) {
	var parent trace.SpanContext
	var fields map[string]json.RawMessage
	if err := decodeStrict(raw, &fields); err != nil {
		return nil, parent, err
	}
	trigger, present := fields[model.TriggerEventArg]
	if !present {
		return raw, parent, nil
	}
	var id string
	if err := json.Unmarshal(trigger, &id); err != nil || id == "" || len(id) > 128 {
		return nil, parent, model.Problem("invalid_argument", "triggerEventId must identify an internal event")
	}
	delete(fields, model.TriggerEventArg)

	var kind, firstReference string
	err := s.database().QueryRowContext(ctx, `SELECT kind,coalesce(json_extract(refs,'$[0].id'),'')
 FROM internal_events WHERE event_id=? AND receiver_kind=? AND receiver_id=?
 AND delivery_status IN ('dispatching','sent')`, id, b.Role, b.EventRecipientID()).Scan(&kind, &firstReference)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, parent, model.Problem("not_found", "triggering event is unavailable to this role")
	}
	if err != nil {
		return nil, parent, storageError()
	}

	singleSource := true
	if (tool == "route_trigger_messages" || tool == "ignore_trigger_messages") && b.Role == "router" {
		var messages []string
		if err := json.Unmarshal(fields["messageIds"], &messages); err != nil ||
			kind != delivery.RouteRequestKind || !slices.Contains(messages, firstReference) {
			return nil, parent, model.Problem("invalid_argument", "triggerEventId must identify a route request for a selected Message")
		}
		singleSource = len(messages) == 1
	}
	if u := mcpCallTelemetryFrom(ctx); u != nil {
		u.eventID = id
	}
	if s.telemetry.tracesEnabled && singleSource {
		enqueued := internalEnqueue.context(ctx, s.database(), id, 0)
		dispatched := internalDispatch.context(ctx, s.database(), id, b.Generation)
		// A batch may have its own trace when it has multiple sources.
		// Use the individual event's trace in that case.
		if dispatched.IsValid() {
			parent = dispatched
			if enqueued.IsValid() && dispatched.TraceID() != enqueued.TraceID() {
				parent = enqueued
			}
		}
	}
	args, err := json.Marshal(fields)
	return args, parent, err
}
