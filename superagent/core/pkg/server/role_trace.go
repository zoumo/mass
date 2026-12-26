package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

// Strip tracing metadata before strict decoding and computing business idempotency digests.
func (s *Store) roleTraceInput(ctx context.Context, b sessionpkg.SessionBinding, raw []byte, tool string) ([]byte, trace.SpanContext, error) {
	var parent trace.SpanContext
	var fields map[string]json.RawMessage
	if err := decodeStrict(raw, &fields); err != nil {
		return nil, parent, err
	}
	replacement := b.PreviousSessionBindingID != "" && (b.Role == "issue" || b.Role == "ticket")
	if replacement && b.State != "ready" {
		return nil, parent, model.Problem("stale_binding", "binding is not ready")
	}
	if replacement && len(fields["operationId"]) != 0 {
		var operationID string
		if json.Unmarshal(fields["operationId"], &operationID) == nil && operationID != "" {
			if err := s.checkPriorRoleOperation(ctx, b, tool, operationID); err != nil {
				return nil, parent, err
			}
		}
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
	var dispatchedHere bool
	err := s.database().QueryRowContext(ctx, `SELECT kind,coalesce(json_extract(refs,'$[0].id'),''),
 ?9 AND delivery_status IS NOT 'superseded' AND EXISTS (SELECT 1 FROM json_each(attempts)
 WHERE value->>'$.bindingId'=?4 AND value->>'$.sessionUid'=?5 AND value->>'$.sessionId'=?6
 AND coalesce(value->>'$.bindingGeneration',?7)=?7
 AND coalesce(value->>'$.startEventId','')=?8)
 FROM internal_events WHERE event_id=?1 AND receiver_kind=?2 AND receiver_id=?3
 AND (delivery_status IN ('dispatching','sent') OR (?9 AND delivery_status='superseded'))`,
		id, b.Role, b.EventRecipientID(), b.ID, b.SessionUID, b.SessionID, b.Generation, b.StartEventID,
		replacement).Scan(&kind, &firstReference, &dispatchedHere)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, parent, model.Problem("not_found", "triggering event is unavailable to this role")
	}
	if err != nil {
		return nil, parent, storageError()
	}
	if replacement && !dispatchedHere {
		return nil, parent, model.Problem("failed_precondition", "historical input does not authorize resubmission; verify the current target and previous effect")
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

func (s *Store) checkPriorRoleOperation(ctx context.Context, b sessionpkg.SessionBinding, tool, operationID string) error {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM session_bindings
 WHERE role=? AND owner_id=? AND generation<? AND retired_at IS NOT NULL`, b.Role, b.OwnerID, b.Generation)
	if err != nil {
		return storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var predecessor string
		if err := rows.Scan(&predecessor); err != nil {
			return storageError()
		}
		var committed bool
		// The Ticket service checks the digest of a creation receipt in its write transaction.
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM internal_events e
 WHERE e.event_id=? AND e.sender_kind=? AND e.sender_id=?
 AND NOT (? AND e.receiver_kind='ticket' AND EXISTS (SELECT 1 FROM work_items w
 WHERE w.type='ticket' AND w.id=e.receiver_id AND w.parent_id=e.sender_id AND w.creation_key=?)))`,
			model.CreationKey("evt", predecessor, operationID), b.Role, b.EventRecipientID(),
			tool == "create_ticket" && b.Role == "issue", model.CreationKey("ticket", predecessor, operationID)).Scan(&committed)
		if err != nil {
			return storageError()
		}
		if committed {
			return model.Problem("failed_precondition", "operationId was already committed by a predecessor; check the current resource")
		}
	}
	if rows.Err() != nil {
		return storageError()
	}
	return nil
}
