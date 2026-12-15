package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type inputBatch struct {
	Events []json.RawMessage `json:"events"`
}

const inlineMessageBytes = 2 * 1024

const routerDWSReplyRule = "If a reply is due, route it to one Issue that can answer or use send_reply with the Message ID to answer or ask for clarification directly. Send the reply before closing routing with kind=ignore. Reuse operationId and arguments on retry."

const issueDWSReplyRule = "If a reply is due, use send_reply with the Message ID to answer or ask for clarification. If you decline the Message, Router takes responsibility again. Reuse operationId and arguments on retry."

const dwsReplyInstructionPrefix = "Check get_message for replyRequired on this DWS Message. "

type internalEventBatch struct {
	boundTicketRevision int
	input               runtime.Input
	items               []internalEvent
	queuedAt            time.Time
	method              string
	links               []trace.Link
}

// prepareEvent checks the referenced facts in both the selection and admission
// transactions, and loads any eligible inline Report into the dispatch view.
func prepareEvent(ctx context.Context, tx *sql.Tx, b SessionBinding, d *internalEvent) (bool, error) {
	if d.Recipient.Kind == "router" && d.Kind == routeRequestKind && d.deliveryStatus == "pending" {
		var current bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM routing_events request JOIN trigger_messages message ON message.id=request.message_id
 WHERE request.event_id=? AND message.routing_state='pending' AND request.seq=(
  SELECT max(seq) FROM routing_events WHERE kind='route_request' AND message_id=message.id
 ))`, d.ID).Scan(&current)
		return current, err
	}
	if d.Kind == reportSubmittedKind || d.Kind == contextSupplement && slices.ContainsFunc(d.Refs, func(r eventReference) bool { return r.Kind == "report" }) {
		valid, err := d.resolveReport(ctx, tx, b)
		if err != nil || !valid {
			return false, err
		}
	}
	if d.Recipient.Kind == "ticket" {
		return workEventCurrent(ctx, tx, b, *d)
	}
	if d.Recipient.Kind != "issue" || d.Kind == contextSupplement {
		return true, nil
	}
	if d.Kind == routedMessageKind {
		return scheduledTaskDeliveryCurrent(ctx, tx, *d)
	}
	issue, err := readIssue(ctx, tx, d.Recipient.IssueID)
	if err != nil {
		return false, err
	}
	return !terminal(issue.Status), nil
}

func (s *Store) selectInternalBatch(ctx context.Context, b SessionBinding) (internalEventBatch, error) {
	var batch internalEventBatch
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return batch, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return batch, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+internalEventColumns+`
 FROM internal_events WHERE receiver_kind=? AND receiver_id=?
 AND delivery_status IN ('pending','dispatching')
 ORDER BY seq LIMIT ?`, b.Role, b.eventRecipientID(), batchLimit)
	if err != nil {
		return batch, err
	}
	defer func() { _ = rows.Close() }()
	type queued struct {
		item internalEvent
		at   string
	}
	var queue []queued
	for rows.Next() {
		var q queued
		if err := scanInternalEvent(rows, &q.item, &q.at); err != nil {
			return batch, err
		}
		queue = append(queue, q)
	}
	if err := rows.Err(); err != nil {
		return batch, err
	}
	if err := rows.Close(); err != nil {
		return batch, err
	}
	if len(queue) == 0 {
		return batch, tx.Commit()
	}
	spec, err := readBindingSpec(ctx, tx, b.ID)
	if err != nil {
		return batch, err
	}
	var markdown *markdownInputBatch
	if usesMarkdownRolePrompt(b, spec.SystemPrompt) {
		markdown = newMarkdownInputBatch(b)
	}
	var deadline time.Time
	var boundIssue *Issue
	var boundTicket *Ticket
	batch.method = "inject"
	var envelope inputBatch
	var blocks []events.ContentBlock
	batchSize := len(`{"events":[]}`)
	at, full := time.Now(), false
	for _, q := range queue {
		view := q.item
		current, err := prepareEvent(ctx, tx, b, &view)
		if err != nil {
			return batch, err
		}
		if !current {
			if err := supersedeInternalEvent(ctx, tx, q.item.ID); err != nil {
				return batch, err
			}
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, q.at)
		if err != nil {
			return batch, err
		}
		if len(batch.items) == 0 {
			deadline = created.Add(batchWindow)
		}
		if created.After(deadline) {
			break
		}
		raw, err := q.item.MarshalAgentPromptJSON()
		minimal := q.item
		if err == nil && len(raw) > previewBytes {
			view.truncated = true
			minimal.truncated = true
			view.ticket, view.report = nil, nil
			raw, err = view.MarshalAgentPromptJSON()
		}
		inlineIssue := b.Role == "issue" && view.Kind == routedMessageKind
		inlineRouter := b.Role == "router" && view.Kind == routeRequestKind
		maxViewBytes := min(previewBytes, batchBytes-batchSize-1)
		ticketContext := false
		if err == nil && !view.truncated && inlineIssue {
			if boundIssue == nil {
				issue, err := readIssue(ctx, tx, b.OwnerID)
				if err != nil {
					return batch, err
				}
				boundIssue = &issue
			}
			view.issue = boundIssue
		}
		if err == nil && !view.truncated && view.Content == nil && len(view.Refs) != 0 &&
			view.Refs[0].Kind == messageRefKind && (inlineIssue || inlineRouter) {
			err = view.loadStructuredTriggerMessage(ctx, tx, b)
		} else if err == nil && !view.truncated && b.Role == "ticket" &&
			(view.Kind == ticketSessionStarted || view.Kind == ticketSessionUpdateKind || view.Kind == contextSupplement) {
			if boundTicket == nil {
				ticket, _, readErr := currentBoundTicket(ctx, tx, b)
				if readErr != nil {
					return batch, readErr
				}
				boundTicket = &ticket
			}
			err = view.loadInlineTicketContext(ctx, tx, boundTicket, maxViewBytes, markdown)
			ticketContext = view.ticket != nil || len(view.messageContent) != 0
		}
		if err != nil {
			return batch, err
		}
		var added, enriched bool
		if markdown != nil {
			added, enriched, err = markdown.appendEvent(view, minimal)
			batchSize = markdown.size
		} else {
			added, enriched, err = appendLegacyEvent(&envelope, &blocks, &batchSize, maxViewBytes, view, q.item, raw)
		}
		if err != nil {
			return batch, err
		}
		if !added {
			full = true
			break
		}
		if enriched && view.report != nil {
			q.item.reportTicketRevision = view.ticket.Revision
		}
		if enriched && ticketContext {
			batch.boundTicketRevision = boundTicket.Revision
		}
		if len(batch.items) == 0 {
			batch.queuedAt = created
		}
		batch.items = append(batch.items, q.item)
		if eventModes[q.item.route()] != injectContext {
			batch.method = "start_or_steer"
		}
	}
	if len(batch.items) == 0 || !full && len(batch.items) < batchLimit && at.Before(deadline) {
		batch = internalEventBatch{}
	} else if markdown != nil {
		batch.input, err = markdown.input()
		if err != nil {
			return batch, err
		}
	} else {
		header, err := json.Marshal(envelope)
		if err != nil {
			return batch, err
		}
		batch.input = runtime.Input{Content: append([]events.ContentBlock{events.Text(string(header))}, blocks...)}
	}
	if s.telemetry.tracesEnabled {
		for _, item := range batch.items {
			batch.links = internalEnqueue.links(ctx, tx, batch.links, item.ID, 0)
		}
	}
	return batch, tx.Commit()
}

func appendLegacyEvent(envelope *inputBatch, blocks *[]events.ContentBlock, batchSize *int, maxViewBytes int, view, item internalEvent, raw json.RawMessage) (added, enriched bool, err error) {
	var contents []eventMessageContent
	var contentSize int
	if err == nil && view.replyInstruction != "" {
		// Keep the reply policy even when the Message and its other context do not fit.
		minimal := item
		minimal.replyInstruction = view.replyInstruction
		raw, err = minimal.MarshalAgentPromptJSON()
	}
	if err == nil && (view.Content != item.Content || view.issue != nil || view.ticket != nil || len(view.routing) != 0 || len(view.quotedReply) != 0 || len(view.messageContent) != 0) {
		var preview json.RawMessage
		preview, err = view.MarshalAgentPromptJSON()
		for _, content := range view.messageContent {
			contentSize += content.size
		}
		if err == nil && contentSize != 0 && len(preview)+contentSize > maxViewBytes {
			view.messageContent, contentSize = nil, 0
			preview, err = view.MarshalAgentPromptJSON()
		}
		if err == nil && len(preview)+contentSize <= maxViewBytes {
			raw, enriched = preview, true
			contents = view.messageContent
		} else {
			if err == nil && view.report != nil {
				minimal := item
				minimal.truncated = true
				raw, err = minimal.MarshalAgentPromptJSON()
			}
			contentSize = 0
		}
	}
	if err != nil {
		return false, false, err
	}
	eventSize := len(raw) + contentSize
	if len(envelope.Events) != 0 {
		eventSize++ // Comma between event objects.
	}
	if *batchSize+eventSize > batchBytes {
		return false, false, nil
	}
	*batchSize += eventSize
	envelope.Events = append(envelope.Events, raw)
	for _, content := range contents {
		*blocks = append(*blocks, content.Blocks...)
	}
	return true, enriched, nil
}

// loadStructuredTriggerMessage uses the same role scope as get_message. It
// loads complete block groups that fit and leaves larger Messages as references.
func (d *internalEvent) loadStructuredTriggerMessage(ctx context.Context, tx *sql.Tx, b SessionBinding) error {
	scope, args, err := scopeSQL("messages", &b)
	if err != nil {
		return err
	}
	columns := `CASE WHEN length(CAST(body->'$.content' AS BLOB))<=? THEN body->'$.content' END,
 source,thread_id, CASE WHEN ` + dwsReplyableMessage + ` THEN 1 ELSE 0 END`
	params := []any{inlineMessageBytes}
	var content, routing, quote []byte
	var source string
	var replyableDWS bool
	targets := []any{&content, &source, &d.threadID, &replyableDWS}
	if b.Role == "router" {
		columns += ",json_object('round'," + routingRound + ",'state'," + routingState + ")"
		scope += " AND " + routingState + "='pending'"
		targets = append(targets, &routing)
	} else {
		columns += "," + quotedReplyForIssue
		params = append(params, b.OwnerID)
		targets = append(targets, &quote)
	}
	id := d.Refs[0].ID
	params = append(params, id)
	params = append(params, args...)
	err = tx.QueryRowContext(ctx, `SELECT `+columns+` FROM trigger_messages
 WHERE id=?`+scope, params...).Scan(targets...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	d.routing = routing
	if replyableDWS {
		d.replyInstruction = dwsReplyInstructionPrefix + issueDWSReplyRule
		if b.Role == "router" {
			d.replyInstruction = dwsReplyInstructionPrefix + routerDWSReplyRule
		}
	}
	if len(quote) != 0 {
		if _, err := d.attachQuotedReply(ctx, tx, b, quote); err != nil {
			return err
		}
	}
	if len(content) != 0 {
		if err := d.attachMessageContent(id, content); err != nil {
			return err
		}
		for index := range d.messageContent {
			d.messageContent[index].Source = source
		}
	}
	return nil
}

func (d *internalEvent) attachMessageContent(id string, raw json.RawMessage) error {
	if len(raw) == 0 || len(raw) > inlineMessageBytes {
		return nil
	}
	var blocks []events.ContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return err
	}
	if len(blocks) != 0 {
		// Replacing the array brackets with a leading comma gives its size in Input.Content.
		d.messageContent = append(d.messageContent, eventMessageContent{ID: id, Blocks: blocks, size: len(raw) - 1})
	}
	return nil
}

func (c eventMessageContent) reference() messageContentReference {
	return messageContentReference{MessageID: c.ID, BlockCount: len(c.Blocks)}
}

func (d *internalEvent) attachQuotedReply(ctx context.Context, tx *sql.Tx, b SessionBinding, raw []byte) (bool, error) {
	var match quotedReply
	if err := json.Unmarshal(raw, &match); err != nil {
		return false, err
	}
	if match.BlockerRef != nil {
		ticket, err := issueTicket(ctx, tx, b, match.BlockerRef.TicketID)
		if errorCode(err) == "not_found" {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if terminal(ticket.Status) || !slices.ContainsFunc(ticket.Blockers, func(blocker Blocker) bool {
			return blocker.ID == match.BlockerRef.BlockerID && blocker.Kind == "human"
		}) {
			return false, nil
		}
		d.ticket = &ticket
	}
	d.quotedReply = raw
	return true, nil
}

// resolveReport validates the durable reference, including for historical notices
// that only carry IDs. Only a still-current submission supplies inline facts.
func (d *internalEvent) resolveReport(ctx context.Context, tx *sql.Tx, b SessionBinding) (bool, error) {
	if b.Role != "issue" || d.Recipient != (eventIdentity{Kind: "issue", IssueID: b.OwnerID}) ||
		len(d.Refs) != 1 || d.Refs[0].TicketID == "" {
		return false, nil
	}
	ref := d.Refs[0]
	ticket, err := issueTicket(ctx, tx, b, ref.TicketID)
	if errorCode(err) == "not_found" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	report, ok := ticket.findReport(ref.ID)
	if !ok || !report.matchesEvent(*d) {
		return false, nil
	}
	if d.Kind == reportSubmittedKind && reportIsCurrent(report, ticket) {
		report.Current = true
		d.ticket, d.report = &ticket, &report
	}
	return true, nil
}

func (d *internalEvent) loadInlineTicketContext(ctx context.Context, tx *sql.Tx, ticket *Ticket, maxBytes int, markdown *markdownInputBatch) error {
	if d.Kind != contextSupplement {
		// A durable startup still reaches the Ticket Session after a new blocker.
		// Without an inline Ticket the Ticket Session must read the current state.
		if !canContinueTicket(*ticket) {
			return nil
		}
		d.ticket = ticket
	}
	var remaining, renderedSize int
	if markdown != nil {
		candidate, err := markdown.renderEvent(*d)
		if err != nil || !markdown.fits(candidate) {
			return err
		}
		renderedSize = candidate.size
	} else {
		raw, err := d.MarshalAgentPromptJSON()
		if err != nil {
			return err
		}
		remaining = maxBytes - len(raw)
		if remaining <= 0 {
			return nil
		}
	}
	materials := make(map[string]int, len(ticket.Materials))
	ids := make([]string, 0, len(ticket.Materials))
	for index, material := range ticket.Materials {
		if material.MessageID == "" {
			continue
		}
		if _, exists := materials[material.MessageID]; !exists {
			materials[material.MessageID] = index + 1
			ids = append(ids, material.MessageID)
		}
	}
	if d.Kind == contextSupplement {
		ids = ids[:0]
		scoped := make(map[string]int)
		for _, ref := range d.Refs {
			if ref.Kind != messageRefKind || materials[ref.ID] == 0 || scoped[ref.ID] != 0 {
				continue
			}
			ids = append(ids, ref.ID)
			scoped[ref.ID] = len(ids)
		}
		materials = scoped
	}
	if len(ids) == 0 {
		return nil
	}
	payload, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.id,m.source,m.body->'$.content'
 FROM json_each(?) ref JOIN trigger_messages m ON m.id=ref.value
 WHERE length(CAST(m.body->'$.content' AS BLOB))<=?
 ORDER BY ref.key`, string(payload), inlineMessageBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, source string
		var blocks []byte
		if err := rows.Scan(&id, &source, &blocks); err != nil {
			return err
		}
		before := len(d.messageContent)
		if err := d.attachMessageContent(id, blocks); err != nil {
			return err
		}
		if len(d.messageContent) == before {
			continue
		}
		content := &d.messageContent[before]
		if markdown != nil {
			content.MaterialIndex, content.Source = materials[id], source
			candidate, err := markdown.renderEvent(*d)
			if err != nil {
				return err
			}
			if markdown.fits(candidate) && candidate.size > renderedSize {
				renderedSize = candidate.size
			} else {
				d.messageContent = d.messageContent[:before]
			}
			continue
		}
		ref, err := json.Marshal(content.reference())
		if err != nil {
			return err
		}
		required := content.size + len(ref) + 1
		if before == 0 {
			required += len(`,"messageContent":[]`) - 1
		}
		if required > remaining {
			d.messageContent = d.messageContent[:before]
		} else {
			remaining -= required
		}
	}
	return rows.Err()
}

func (s *Store) admitInternalBatch(ctx context.Context, b SessionBinding, batch internalEventBatch, attemptID string, watch *ticketWatch) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return false, err
	}
	var ready bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM session_bindings WHERE id=? AND state='ready'
 AND json_extract(body,'$.sessionId')=? AND json_extract(body,'$.sessionUid')=?)`,
		b.ID, b.SessionID, b.SessionUID).Scan(&ready)
	if err != nil {
		return false, err
	}
	if !ready {
		return false, problem("stale_binding", "Session binding changed before submission")
	}
	if batch.boundTicketRevision != 0 {
		ticket, _, err := currentBoundTicket(ctx, tx, b)
		if err != nil {
			return false, err
		}
		if ticket.Revision != batch.boundTicketRevision {
			return false, problem("conflict", "Ticket changed before Ticket Session input submission")
		}
	}
	attempt, err := json.Marshal(eventAttempt{
		ID: attemptID, BindingID: b.ID, SessionID: b.SessionID, SessionUID: b.SessionUID,
		Method: batch.method, InputHash: inputHash(batch.input.Content), StartedAt: now(),
	})
	if err != nil {
		return false, err
	}
	for _, item := range batch.items {
		current, err := prepareEvent(ctx, tx, b, &item)
		if err != nil {
			return false, err
		}
		if item.reportTicketRevision != 0 && (item.ticket == nil || item.reportTicketRevision != item.ticket.Revision) {
			return false, problem("conflict", "Ticket changed before Report delivery")
		}
		if !current {
			return false, problem("stale_binding", "internal event is no longer current")
		}
		result, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='dispatching', attempts=json_insert(attempts,'$[#]',json(?))
 WHERE event_id=? AND delivery_status=? AND coalesce(attempts->>'$[#-1].id','')=?`, string(attempt), item.ID, item.deliveryStatus, item.lastAttempt.ID)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if count != 1 {
			return false, problem("stale_binding", "internal event was settled or superseded")
		}
		if err := internalDispatch.save(ctx, tx, item.ID, b.Generation); err != nil {
			return false, err
		}
	}
	var armed bool
	if watch != nil {
		armed, err = beginTicketObservation(ctx, tx, b, watch.evidence)
		if err != nil {
			return false, err
		}
	}
	return armed, tx.Commit()
}

func (s *Store) finishInternalBatch(ctx context.Context, batch internalEventBatch, a Attempt, watch *ticketWatch) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var at any
	status := "dispatching"
	switch {
	case a.Status == "delivered":
		status, at = "sent", now()
	case a.Status == "pending" || a.Status == "blocked" && a.ObservationGap == "":
		status = "pending"
	}
	for _, item := range batch.items {
		if _, err := tx.ExecContext(ctx, `UPDATE internal_events SET attempts=json_set(attempts,'$[#-1].outcome',?,'$[#-1].errorCode',?,'$[#-1].observationGap',?)
 WHERE event_id=? AND attempts->>'$[#-1].id'=? AND attempts->>'$[#-1].outcome' IS NULL`, a.Status, a.ErrorCode, a.ObservationGap, item.ID, a.ID); err != nil {
			return err
		}
		if status != "dispatching" {
			if status == "pending" && item.deliveryStatus == "dispatching" {
				continue
			}
			// The Issue may end while MASS is accepting an owned task's input.
			// Keep the acceptance receipt even if termination superseded the event.
			if _, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status=?1,sent_at=?2
 WHERE event_id=?3 AND attempts->>'$[#-1].id'=?4 AND attempts->>'$[#-1].outcome'=?5 AND (delivery_status='dispatching' OR (
 delivery_status='superseded' AND ?1='sent' AND kind='routed_message' AND EXISTS (
 SELECT 1 FROM trigger_messages m JOIN scheduled_tasks t ON t.id=m.scheduled_task_id
 WHERE m.id=`+routingMessageID+` AND t.owner_type='issue' AND m.body->>'$.eventId'=internal_events.event_id
 )))`, status, at, item.ID, a.ID, a.Status); err != nil {
				return err
			}
		}
	}
	if watch != nil {
		if err := settleTicketObservation(ctx, tx, watch.evidence); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) coordinateInternalEvents(life, call context.Context, b SessionBinding, spec resource.SessionSpec) bool {
	if retry, ok := s.internalEventDispatchRetries.Load(b.ID); ok && time.Now().Before(retry.(time.Time)) {
		return false
	}
	batch, err := s.store.selectInternalBatch(life, b)
	if err != nil || len(batch.items) == 0 || life.Err() != nil {
		return false
	}
	if len(batch.items) == 1 && len(batch.links) == 1 {
		call = trace.ContextWithRemoteSpanContext(call, batch.links[0].SpanContext)
		batch.links = nil
	}
	call, finish := s.store.telemetry.startOperation(call, "internal_event.dispatch", b.Role, trace.WithSpanKind(trace.SpanKindConsumer), trace.WithLinks(batch.links...))
	s.store.telemetry.recordQueueDuration(call, "internal_event", batch.queuedAt)
	trace.SpanFromContext(call).SetAttributes(
		attribute.Int("superagent.event.batch.size", len(batch.items)),
		attribute.String("superagent.event.dispatch.method", batch.method),
	)
	if len(batch.items) == 1 {
		trace.SpanFromContext(call).SetAttributes(attribute.String("superagent.event.id", batch.items[0].ID))
	}
	a := Attempt{ID: newID("attempt")}
	admitted := false
	a, watch := s.dispatchSessionInput(call, b, spec, a, batch, func(watch *ticketWatch) (bool, error) {
		armed, err := s.store.admitInternalBatch(call, b, batch, a.ID, watch)
		admitted = err == nil
		return armed, err
	})
	outcome := a.Status
	switch outcome {
	case "blocked_unknown", "transport_unknown":
		outcome = "unknown"
	case "blocked":
		outcome = "failed"
	}
	if admitted {
		commitGate("internal_event_before_settlement")
		settled := persistInputSettlement(life, batch.items[0].ID, func(ctx context.Context) error {
			return s.store.finishInternalBatch(trace.ContextWithSpan(ctx, trace.SpanFromContext(call)), batch, a, watch)
		})
		if !settled {
			outcome = "unknown"
		}
		if watch != nil {
			s.startTicketWatch(life, b, watch, settled)
		}
	}
	if a.Status != "delivered" {
		s.internalEventDispatchRetries.Store(b.ID, time.Now().Add(time.Second))
	}
	s.updateBindingAfterDispatch(life, b, a)
	finish(outcome)
	return true
}
