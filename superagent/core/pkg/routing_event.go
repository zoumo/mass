package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const (
	routeRequestKind  = "route_request"
	routedMessageKind = "routed_message"
	messageRefKind    = "trigger_message"
	returnedRefKind   = "internal_event"
	routingMessageID  = "json_extract(refs,'$[0].id')"
	returnedEventID   = "json_extract(refs,'$[1].id')"
)

const currentRequest = `CASE WHEN routing_state='pending' THEN (
 SELECT event_id FROM routing_events WHERE kind='route_request' AND message_id=trigger_messages.id
 ORDER BY seq DESC LIMIT 1) END`

const agentRouting = `json_patch(json_object('state',routing_state),
 json_object('requestEventId',` + currentRequest + `))`

const routingState = "routing_state"

// ensureSubscription reports whether this operation created a subscription.
func ensureSubscription(ctx context.Context, tx *sql.Tx, sub Subscription) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM thread_subscriptions WHERE thread_id=? AND issue_id=?)", sub.ThreadID, sub.IssueID).Scan(&exists)
	if err != nil {
		return false, storageError()
	}
	if exists {
		return false, nil
	}
	sub.ID = model.NewID("sub")
	if err := putJSON(ctx, tx, `INSERT INTO thread_subscriptions(id,thread_id,issue_id,created_at,body) VALUES(?,?,?,?,?)`, sub, sub.ID, sub.ThreadID, sub.IssueID, sub.CreatedAt); err != nil {
		return false, err
	}
	return true, nil
}

func acceptRoute(ctx context.Context, tx *sql.Tx, m model.Message, policy, at string) error {
	var targets []string
	reason := "thread subscription"
	if m.Scheduled != nil && m.Scheduled.IssueID != "" {
		targets = []string{m.Scheduled.IssueID}
		reason = "scheduled task owner"
	} else if policy == "direct" {
		query := "SELECT issue_id FROM thread_subscriptions WHERE thread_id=?"
		if m.Scheduled != nil {
			query += ` AND EXISTS(SELECT 1 FROM issues WHERE id=thread_subscriptions.issue_id AND body->>'$.status' IN ('active','blocked'))`
		}
		rows, err := tx.QueryContext(ctx, query+" ORDER BY seq", m.ThreadID)
		if err != nil {
			return storageError()
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return storageError()
			}
			targets = append(targets, id)
		}
		if rows.Err() != nil {
			return storageError()
		}
	}
	if len(targets) > 0 {
		eventID := m.EventID
		for i, id := range targets {
			if i > 0 {
				eventID = model.NewID("evt")
			}
			if _, err := recordRoutedMessage(ctx, tx, m.ID, m.ThreadID, id, eventID, reason, at, "core"); err != nil {
				return err
			}
		}
		return setRoutingState(ctx, tx, m.ID, "routed")
	}
	d := internalEvent{
		ID: m.EventID, Kind: routeRequestKind,
		Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "router"},
		Refs: []EventReference{{Kind: messageRefKind, ID: m.ID}},
	}
	if err := enqueueInternalEvent(ctx, tx, d); err != nil {
		return err
	}
	return setRoutingState(ctx, tx, m.ID, "pending")
}

func setRoutingState(ctx context.Context, tx *sql.Tx, messageID, state string) error {
	if err := storage.EntClientForTx(tx).TriggerMessage.Update().Where(triggermessage.BusinessIDEQ(messageID)).SetRoutingState(state).Exec(ctx); err != nil {
		return storageError()
	}
	return nil
}

const activeRoute = `d.kind='routed_message' AND d.status<>'superseded'
 AND NOT EXISTS(SELECT 1 FROM internal_events WHERE kind='route_request' AND ` + returnedEventID + `=d.event_id)`

func recordRoutedMessage(ctx context.Context, tx *sql.Tx, messageID, threadID, issueID, eventID, reason, at, sender string) (string, error) {
	body, err := json.Marshal(reason)
	if err != nil {
		return "", storageError()
	}
	d := internalEvent{
		ID: eventID, Kind: routedMessageKind,
		Sender: eventIdentity{Kind: sender}, Recipient: eventIdentity{Kind: "issue", IssueID: issueID},
		InternalInfo: body, Refs: []EventReference{{Kind: messageRefKind, ID: messageID}},
	}
	if err := enqueueInternalEvent(ctx, tx, d); err != nil {
		return "", err
	}
	_, err = ensureSubscription(ctx, tx, Subscription{IssueID: issueID, ThreadID: threadID, MessageID: messageID, CreatedAt: at})
	return eventID, err
}

func (s *Store) route(ctx context.Context, b SessionBinding, r RouteRequest, kind string) (_ json.RawMessage, retErr error) {
	ctx, finish := s.telemetry.startOperation(ctx, "routing.decide", "router")
	outcome := "routed"
	defer func() { finish(operationOutcome(retErr, outcome)) }()
	if b.Role != "router" {
		return nil, model.Problem("forbidden", "only Router can decide routing")
	}
	if err := validateRoute(r, kind); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}

	// Anchor the entire batch receipt on its first request. A retry must
	// succeed even after a later decline, unsubscribe, or Router replacement.
	key := model.CreationKey("route", "router", r.OperationID)
	decisionID := model.CreationID(key, RouteDecision{Kind: kind, RouteRequest: r})
	var saved []byte
	err = tx.QueryRowContext(ctx, "SELECT route_result FROM internal_events WHERE route_key=?", key).Scan(&saved)
	if err == nil {
		var previous RouteDecision
		if json.Unmarshal(saved, &previous) != nil {
			return nil, storageError()
		}
		if previous.ID != decisionID {
			return nil, model.Problem("conflict", "operationId has different routing parameters")
		}
		outcome = "duplicate"
		return saved, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storageError()
	}
	messages := make(map[string]string, len(r.MessageIDs))
	for _, id := range r.MessageIDs {
		var thread, request string
		err := tx.QueryRowContext(ctx, `SELECT thread_id,coalesce(`+currentRequest+`,'') FROM trigger_messages WHERE id=?`, id).Scan(&thread, &request)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Problem("not_found", "source Message not found")
		}
		if err != nil {
			return nil, storageError()
		}
		if request != r.RequestEventIDs[id] {
			return nil, model.Problem("conflict", "routing request is stale or unavailable")
		}
		messages[id] = thread
	}
	if s.telemetry.tracesEnabled {
		var links []trace.Link
		for _, id := range r.MessageIDs[:min(len(r.MessageIDs), traceAssociationLimit)] {
			links = messageAdmission.links(ctx, tx, links, id, 0)
		}
		addTraceLinks(ctx, links)
	}

	result := RouteDecision{ID: decisionID, Kind: kind, RouteRequest: r, CreatedAt: model.Now()}
	if kind == "ignore" {
		outcome = "ignored"
		for _, id := range r.MessageIDs {
			if err := ignoreMessage(ctx, tx, id); err != nil {
				return nil, err
			}
		}
	} else {
		result.Targets = append([]RouteTarget(nil), r.Targets...)
		if err := s.routeTargets(ctx, tx, &result, messages); err != nil {
			return nil, err
		}
		for _, id := range r.MessageIDs {
			if err := setRoutingState(ctx, tx, id, "routed"); err != nil {
				return nil, err
			}
		}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, storageError()
	}
	if _, err = tx.ExecContext(ctx, "UPDATE internal_events SET route_key=?,route_result=? WHERE event_id=?", key, string(raw), r.RequestEventIDs[r.MessageIDs[0]]); err != nil {
		return nil, storageError()
	}
	if err := tx.Commit(); err != nil {
		return nil, storageError()
	}
	return raw, nil
}

func (s *Store) routeTargets(ctx context.Context, tx *sql.Tx, result *RouteDecision, threads map[string]string) error {
	for i := range result.Targets {
		target := &result.Targets[i]
		if target.Create != nil {
			key := model.CreationKey("issue", strconv.Itoa(i), result.OperationID)
			id, err := s.newIssue(ctx, tx, key, result.ID, *target.Create, result.CreatedAt)
			if err != nil {
				return err
			}
			target.IssueID = id
		}
		target.EventIDs = make(map[string]string, len(target.MessageIDs))
		for _, id := range target.MessageIDs {
			var received bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_message_history WHERE message_id=? AND issue_id=?)`, id, target.IssueID).Scan(&received); err != nil {
				return storageError()
			}
			if received {
				return model.Problem("conflict", "Issue already received or declined this Message")
			}
			eventID, err := recordRoutedMessage(ctx, tx, id, threads[id], target.IssueID, model.NewID("evt"), result.Reason, result.CreatedAt, "router")
			if err != nil {
				return err
			}
			target.EventIDs[id] = eventID
		}
	}
	return nil
}

func ignoreMessage(ctx context.Context, tx *sql.Tx, messageID string) error {
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM routing_events d WHERE message_id=? AND `+activeRoute+`)`, messageID).Scan(&active)
	if err != nil {
		return storageError()
	}
	if active {
		return setRoutingState(ctx, tx, messageID, "routed")
	}
	return setRoutingState(ctx, tx, messageID, "ignored")
}

func (s *Store) DeclineMessage(ctx context.Context, b SessionBinding, r DeclineMessageRequest) (_ json.RawMessage, retErr error) {
	ctx, finish := s.telemetry.startOperation(ctx, "routing.return", "issue")
	outcome := "returned"
	defer func() { finish(operationOutcome(retErr, outcome)) }()
	if b.Role != "issue" {
		return nil, model.Problem("forbidden", "only an Issue can decline a message routed to it")
	}
	if r.EventID == "" || strings.TrimSpace(r.Reason) == "" {
		return nil, model.Problem("invalid_argument", "event_id and reason are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}

	var messageID string
	err = tx.QueryRowContext(ctx, `SELECT m.id FROM routing_events d JOIN trigger_messages m ON m.id=d.message_id
 WHERE d.event_id=? AND d.kind='routed_message' AND d.issue_id=?`, r.EventID, b.OwnerID).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.Problem("forbidden", "routed event is outside current Issue")
	}
	if err != nil {
		return nil, storageError()
	}
	if u := mcpCallTelemetryFrom(ctx); u != nil {
		u.eventID = r.EventID
	}
	if s.telemetry.tracesEnabled {
		links := internalEnqueue.links(ctx, tx, nil, r.EventID, 0)
		addTraceLinks(ctx, messageAdmission.links(ctx, tx, links, messageID, 0))
	}
	var result []byte
	err = tx.QueryRowContext(ctx, `SELECT json_remove(rr.body,'$.status') FROM routing_events d JOIN routing_relations rr ON rr.id=d.event_id
 WHERE d.kind='route_request' AND d.returned_event_id=?`, r.EventID).Scan(&result)
	if err == nil {
		outcome = "duplicate"
		return result, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storageError()
	}

	raw, err := json.Marshal(r.Reason)
	if err != nil {
		return nil, storageError()
	}
	d := internalEvent{
		ID: model.NewID("evt"), Kind: routeRequestKind,
		Sender: eventIdentity{Kind: "issue", IssueID: b.OwnerID}, Recipient: eventIdentity{Kind: "router"},
		InternalInfo: raw, Refs: []EventReference{
			{Kind: messageRefKind, ID: messageID}, {Kind: returnedRefKind, ID: r.EventID},
		},
	}
	if err := enqueueInternalEvent(ctx, tx, d); err != nil {
		return nil, err
	}
	if err := supersedeInternalEvent(ctx, tx, r.EventID); err != nil {
		return nil, err
	}
	if err := setRoutingState(ctx, tx, messageID, "pending"); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT json_remove(body,'$.status') FROM routing_relations WHERE id=?", d.ID).Scan(&result); err != nil {
		return nil, storageError()
	}
	if err := tx.Commit(); err != nil {
		return nil, storageError()
	}
	return result, nil
}

func (s *Store) unsubscribeThread(ctx context.Context, b SessionBinding, operationID, threadID string) (json.RawMessage, error) {
	if b.Role != "issue" {
		return nil, model.Problem("forbidden", "only an Issue may unsubscribe")
	}
	if strings.TrimSpace(operationID) == "" || !model.ValidTriggerThreadID(threadID) {
		return nil, model.Problem("invalid_argument", "operationId and threadId are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return nil, err
	}
	path := "$." + model.CreationKey("unsubscribe", b.OwnerID, operationID)
	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT json_extract(unsubscribe_operations,?) FROM issues WHERE id=?", path, b.OwnerID).Scan(&previous); err != nil {
		return nil, storageError()
	}
	if previous.Valid {
		if previous.String != threadID {
			return nil, model.Problem("conflict", "operationId used for another Thread")
		}
	} else {
		result, err := tx.ExecContext(ctx, "DELETE FROM thread_subscriptions WHERE thread_id=? AND issue_id=?", threadID, b.OwnerID)
		if err != nil {
			return nil, storageError()
		}
		if count, err := result.RowsAffected(); err != nil {
			return nil, storageError()
		} else if count == 0 {
			return nil, model.Problem("not_found", "subscription not found")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE issues SET unsubscribe_operations=json_set(unsubscribe_operations,?,?) WHERE id=?", path, threadID, b.OwnerID); err != nil {
			return nil, storageError()
		}
		if err := tx.Commit(); err != nil {
			return nil, storageError()
		}
	}
	return json.Marshal(map[string]any{"threadId": threadID, "subscribed": false})
}
