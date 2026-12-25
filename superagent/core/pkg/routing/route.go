package routing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func EnsureSubscription(ctx context.Context, tx *sql.Tx, sub Subscription) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM thread_subscriptions WHERE thread_id=? AND issue_id=?)", sub.ThreadID, sub.IssueID).Scan(&exists); err != nil {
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

func (s *Service) acceptRoute(ctx context.Context, tx *sql.Tx, message model.Message, policy, at string) error {
	var targets []string
	reason := "thread subscription"
	if message.Scheduled != nil && message.Scheduled.IssueID != "" {
		targets = []string{message.Scheduled.IssueID}
		reason = "scheduled task owner"
	} else if policy == "direct" {
		query := "SELECT issue_id FROM thread_subscriptions WHERE thread_id=?"
		if message.Scheduled != nil {
			query += ` AND EXISTS(SELECT 1 FROM work_items WHERE type='issue' AND id=thread_subscriptions.issue_id AND status IN ('active','blocked'))`
		}
		rows, err := tx.QueryContext(ctx, query+" ORDER BY seq", message.ThreadID)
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
		if err := rows.Err(); err != nil {
			return storageError()
		}
	}
	if len(targets) > 0 {
		eventID := message.EventID
		for i, id := range targets {
			if i > 0 {
				eventID = model.NewID("evt")
			}
			if _, err := recordRoutedMessage(ctx, tx, message.ID, message.ThreadID, id, eventID, reason, at, "core", s.trace.SaveEvent); err != nil {
				return err
			}
		}
		return setRoutingState(ctx, tx, message.ID, "routed")
	}
	event := delivery.Event{
		ID: message.EventID, Kind: delivery.RouteRequestKind,
		Sender: delivery.Identity{Kind: "core"}, Recipient: delivery.Identity{Kind: "router"},
		Refs: []delivery.Reference{{Kind: delivery.MessageRefKind, ID: message.ID}},
	}
	if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
		return err
	}
	if s.trace.SaveEvent != nil {
		if err := s.trace.SaveEvent(ctx, tx, event.ID, 0); err != nil {
			return err
		}
	}
	return setRoutingState(ctx, tx, message.ID, "pending")
}

func setRoutingState(ctx context.Context, tx *sql.Tx, messageID, state string) error {
	if err := storage.EntClientForTx(tx).TriggerMessage.Update().Where(triggermessage.BusinessIDEQ(messageID)).SetRoutingState(state).Exec(ctx); err != nil {
		return storageError()
	}
	return nil
}

func recordRoutedMessage(ctx context.Context, tx *sql.Tx, messageID, threadID, issueID, eventID, reason, at, sender string, saveEvent func(context.Context, *sql.Tx, string, int) error) (string, error) {
	body, err := json.Marshal(reason)
	if err != nil {
		return "", storageError()
	}
	event := delivery.Event{
		ID: eventID, Kind: delivery.RoutedMessageKind,
		Sender: delivery.Identity{Kind: sender}, Recipient: delivery.Identity{Kind: "issue", IssueID: issueID},
		InternalInfo: body, Refs: []delivery.Reference{{Kind: delivery.MessageRefKind, ID: messageID}},
	}
	if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
		return "", err
	}
	if saveEvent != nil {
		if err := saveEvent(ctx, tx, event.ID, 0); err != nil {
			return "", err
		}
	}
	_, err = EnsureSubscription(ctx, tx, Subscription{IssueID: issueID, ThreadID: threadID, MessageID: messageID, CreatedAt: at})
	return eventID, err
}

func (s *Service) Decide(ctx context.Context, binding delivery.Binding, request RouteRequest, kind string) (_ json.RawMessage, retErr error) {
	ctx, finish := s.startOperation(ctx, "routing.decide", "router")
	outcome := "routed"
	defer func() { finish(operationOutcome(s.trace, retErr, outcome)) }()
	if binding.Role != "router" {
		return nil, model.Problem("forbidden", "only Router can decide routing")
	}
	if err := validateRoute(request, kind); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, binding); err != nil {
		return nil, err
	}
	key := model.CreationKey("route", "router", request.OperationID)
	decisionID := model.CreationID(key, RouteDecision{Kind: kind, RouteRequest: request})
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
	messages := make(map[string]string, len(request.MessageIDs))
	for _, id := range request.MessageIDs {
		var thread, current string
		err := tx.QueryRowContext(ctx, `SELECT thread_id,coalesce(`+CurrentRequestProjection+`,'') FROM trigger_messages WHERE id=?`, id).Scan(&thread, &current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Problem("not_found", "source Message not found")
		}
		if err != nil {
			return nil, storageError()
		}
		if current != request.RequestEventIDs[id] {
			return nil, model.Problem("conflict", "routing request is stale or unavailable")
		}
		messages[id] = thread
	}
	if s.trace.TracesEnabled && s.trace.MessageLinks != nil {
		var links []trace.Link
		for _, id := range request.MessageIDs[:min(len(request.MessageIDs), 20)] {
			links = s.trace.MessageLinks(ctx, tx, links, id, 0)
		}
		if s.trace.AddLinks != nil {
			s.trace.AddLinks(ctx, links)
		}
	}
	result := RouteDecision{ID: decisionID, Kind: kind, RouteRequest: request, CreatedAt: model.Now()}
	if kind == "ignore" {
		outcome = "ignored"
		for _, id := range request.MessageIDs {
			if err := ignoreMessage(ctx, tx, id); err != nil {
				return nil, err
			}
		}
	} else {
		result.Targets = append([]RouteTarget(nil), request.Targets...)
		if err := s.routeTargets(ctx, tx, &result, messages); err != nil {
			return nil, err
		}
		for _, id := range request.MessageIDs {
			if err := setRoutingState(ctx, tx, id, "routed"); err != nil {
				return nil, err
			}
		}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, storageError()
	}
	if _, err = tx.ExecContext(ctx, "UPDATE internal_events SET route_key=?,route_result=? WHERE event_id=?", key, string(raw), request.RequestEventIDs[request.MessageIDs[0]]); err != nil {
		return nil, storageError()
	}
	if err := tx.Commit(); err != nil {
		return nil, storageError()
	}
	return raw, nil
}

func (s *Service) routeTargets(ctx context.Context, tx *sql.Tx, result *RouteDecision, threads map[string]string) error {
	for i := range result.Targets {
		target := &result.Targets[i]
		if target.Create != nil {
			if s.createIssue == nil {
				return model.Problem("unavailable", "Issue creation is not configured")
			}
			key := model.CreationKey("issue", strconv.Itoa(i), result.OperationID)
			id, err := s.createIssue(ctx, tx, key, *target.Create, result.CreatedAt)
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
			eventID, err := recordRoutedMessage(ctx, tx, id, threads[id], target.IssueID, model.NewID("evt"), result.Reason, result.CreatedAt, "router", s.trace.SaveEvent)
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
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM routing_events d WHERE message_id=? AND `+ActiveRoutePredicate+`)`, messageID).Scan(&active); err != nil {
		return storageError()
	}
	if active {
		return setRoutingState(ctx, tx, messageID, "routed")
	}
	return setRoutingState(ctx, tx, messageID, "ignored")
}

func (s *Service) DeclineMessage(ctx context.Context, binding delivery.Binding, request DeclineMessageRequest) (_ json.RawMessage, retErr error) {
	ctx, finish := s.startOperation(ctx, "routing.return", "issue")
	outcome := "returned"
	defer func() { finish(operationOutcome(s.trace, retErr, outcome)) }()
	if binding.Role != "issue" {
		return nil, model.Problem("forbidden", "only an Issue can decline a message routed to it")
	}
	if request.EventID == "" || strings.TrimSpace(request.Reason) == "" {
		return nil, model.Problem("invalid_argument", "event_id and reason are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, binding); err != nil {
		return nil, err
	}
	var messageID string
	err = tx.QueryRowContext(ctx, `SELECT m.id FROM routing_events d JOIN trigger_messages m ON m.id=d.message_id
 WHERE d.event_id=? AND d.kind='routed_message' AND d.issue_id=?`, request.EventID, binding.OwnerID).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.Problem("forbidden", "routed event is outside current Issue")
	}
	if err != nil {
		return nil, storageError()
	}
	if s.trace.EventLinks != nil && s.trace.MessageLinks != nil {
		links := s.trace.EventLinks(ctx, tx, nil, request.EventID, 0)
		links = s.trace.MessageLinks(ctx, tx, links, messageID, 0)
		if s.trace.AddLinks != nil {
			s.trace.AddLinks(ctx, links)
		}
	}
	var result []byte
	err = tx.QueryRowContext(ctx, `SELECT json_remove(rr.body,'$.status') FROM routing_events d JOIN routing_relations rr ON rr.id=d.event_id
 WHERE d.kind='route_request' AND d.returned_event_id=?`, request.EventID).Scan(&result)
	if err == nil {
		outcome = "duplicate"
		return result, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, storageError()
	}
	reason, err := json.Marshal(request.Reason)
	if err != nil {
		return nil, storageError()
	}
	event := delivery.Event{
		ID: model.NewID("evt"), Kind: delivery.RouteRequestKind,
		Sender: delivery.Identity{Kind: "issue", IssueID: binding.OwnerID}, Recipient: delivery.Identity{Kind: "router"},
		InternalInfo: reason, Refs: []delivery.Reference{{Kind: delivery.MessageRefKind, ID: messageID}, {Kind: returnedRefKind, ID: request.EventID}},
	}
	if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE internal_events SET delivery_status='superseded' WHERE event_id=? AND delivery_status IN ('pending','dispatching')", request.EventID); err != nil {
		return nil, storageError()
	}
	if err := setRoutingState(ctx, tx, messageID, "pending"); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT json_remove(body,'$.status') FROM routing_relations WHERE id=?", event.ID).Scan(&result); err != nil {
		return nil, storageError()
	}
	if err := tx.Commit(); err != nil {
		return nil, storageError()
	}
	return result, nil
}

func (s *Service) UnsubscribeThread(ctx context.Context, binding delivery.Binding, operationID, threadID string) (json.RawMessage, error) {
	if binding.Role != "issue" {
		return nil, model.Problem("forbidden", "only an Issue may unsubscribe")
	}
	if strings.TrimSpace(operationID) == "" || !model.ValidTriggerThreadID(threadID) {
		return nil, model.Problem("invalid_argument", "operationId and threadId are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, binding); err != nil {
		return nil, err
	}
	path := "$." + model.CreationKey("unsubscribe", binding.OwnerID, operationID)
	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT json_extract(unsubscribe_operations,?) FROM work_items WHERE type='issue' AND id=?", path, binding.OwnerID).Scan(&previous); err != nil {
		return nil, storageError()
	}
	if previous.Valid {
		if previous.String != threadID {
			return nil, model.Problem("conflict", "operationId used for another Thread")
		}
	} else {
		result, err := tx.ExecContext(ctx, "DELETE FROM thread_subscriptions WHERE thread_id=? AND issue_id=?", threadID, binding.OwnerID)
		if err != nil {
			return nil, storageError()
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, storageError()
		}
		if count == 0 {
			return nil, model.Problem("not_found", "subscription not found")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE work_items SET unsubscribe_operations=json_set(unsubscribe_operations,?,?) WHERE type='issue' AND id=?", path, threadID, binding.OwnerID); err != nil {
			return nil, storageError()
		}
		if err := tx.Commit(); err != nil {
			return nil, storageError()
		}
	}
	return json.Marshal(map[string]any{"threadId": threadID, "subscribed": false})
}

func checkBinding(ctx context.Context, tx *sql.Tx, binding delivery.Binding) error {
	var role, owner, state string
	var sessionID, sessionUID, startEventID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT role,owner_id,state,json_extract(body,'$.sessionId'),json_extract(body,'$.sessionUid'),json_extract(body,'$.startEventId') FROM session_bindings WHERE id=?`, binding.ID).
		Scan(&role, &owner, &state, &sessionID, &sessionUID, &startEventID)
	if err != nil || role != binding.Role || owner != binding.OwnerID || state != "ready" ||
		sessionID.String != binding.SessionID || sessionUID.String != binding.SessionUID || startEventID.String != binding.StartEventID {
		return model.Problem("stale_binding", "binding is no longer current")
	}
	return nil
}
