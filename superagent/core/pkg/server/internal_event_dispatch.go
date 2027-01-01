package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

const inlineMessageBytes = 2 * 1024

type internalEventBatch struct {
	bindingID      string
	historyOnly    bool
	retryPromptID  string
	targetRevision int
	input          runtime.Input
	items          []internalEvent
	queuedAt       time.Time
	method         string
	links          []trace.Link
}

// prepareEvent checks the referenced facts in both the selection and admission
// transactions, before constructing Session input.
func (s *Store) prepareEvent(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, d *internalEvent) (bool, error) {
	if d.Kind == sessionHandoffKind {
		return b.PreviousSessionBindingID != "" && d.ID == handoffEventID(b), nil
	}
	// A routing decision can commit before the input receipt. Recheck the
	// current request even when retrying the same event after a crash.
	if d.Recipient.Kind == "router" && d.Kind == delivery.RouteRequestKind {
		var current bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM routing_events request JOIN trigger_messages message ON message.id=request.message_id
 WHERE request.event_id=? AND message.routing_state='pending' AND request.seq=(
  SELECT max(seq) FROM routing_events WHERE kind='route_request' AND message_id=message.id
 ))`, d.ID).Scan(&current)
		return current, err
	}
	if d.Recipient.Kind == "ticket" {
		return s.ticketEventCurrent(ctx, tx, b, *d)
	}
	if d.Recipient.Kind != "issue" || d.Kind == contextSupplement || d.Kind == outboxFailedKind || d.Kind == delivery.RoutedMessageKind {
		return true, nil
	}
	issue, err := issuepkg.Read(ctx, tx, d.Recipient.IssueID)
	if err != nil {
		return false, err
	}
	return !terminal(issue.Status), nil
}

func (s *Store) hasOutstandingInput(ctx context.Context, b sessionpkg.SessionBinding) bool {
	var found bool
	err := s.database().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM internal_events
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status IN ('pending','dispatching') AND kind<>?)`,
		b.Role, b.EventRecipientID(), sessionHandoffKind).Scan(&found)
	return err != nil || found
}

// A restart also prepares idle bindings. Only current, unsent work can
// restore archive visibility. A missing receipt is not a new input.
func (s *Store) hasPendingInput(ctx context.Context, b sessionpkg.SessionBinding) (bool, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	pending, err := s.pendingInput(ctx, tx, b)
	if err != nil {
		return false, err
	}
	return pending, tx.Commit()
}

func (s *Store) pendingInput(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (bool, error) {
	if b.Role == "issue" || b.Role == "ticket" {
		if err := settleParticipantEvents(ctx, tx, b); err != nil {
			return false, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+internalEventColumns+` FROM internal_events
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status='pending' AND kind NOT IN (?,?,?)
 ORDER BY seq`, b.Role, b.EventRecipientID(), replyReminderKind, contextSupplement, sessionHandoffKind)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item internalEvent
		var at string
		if err := scanInternalEvent(rows, &item, &at); err != nil {
			return false, err
		}
		if current, err := s.prepareEvent(ctx, tx, b, &item); err != nil || current {
			return current, err
		}
	}
	return false, rows.Err()
}

func (s *Store) selectInternalBatch(ctx context.Context, b sessionpkg.SessionBinding, throughSeq int64) (internalEventBatch, error) {
	var batch internalEventBatch
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return batch, err
	}
	defer func() { _ = tx.Rollback() }()
	target, err := s.readDispatchTarget(ctx, tx, b)
	if err != nil {
		return batch, err
	}
	batch.bindingID, batch.targetRevision = b.ID, target.revision
	perEvent := b.Role == "issue" || b.Role == "ticket"
	if perEvent {
		if err := settleParticipantEvents(ctx, tx, b); err != nil {
			return batch, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+internalEventColumns+`
 FROM internal_events WHERE receiver_kind=? AND receiver_id=? AND seq<=?
 AND delivery_status IN ('pending','dispatching') AND NOT (kind=? AND delivery_status='pending')
 ORDER BY delivery_status='pending' DESC,
 CASE WHEN ? THEN kind=? ELSE attempts->>'$[#-1].deferredBy' IS NOT NULL END, seq`,
		b.Role, b.EventRecipientID(), throughSeq, sessionHandoffKind, perEvent, replyReminderKind)
	if err != nil {
		return batch, err
	}
	defer func() { _ = rows.Close() }()
	type queued struct {
		item internalEvent
		last eventAttempt
		at   string
	}
	var queue, history []queued
	var supersededIDs []string
	var missingAttemptEvidence bool
	for rows.Next() {
		var q queued
		if err := scanInternalEvent(rows, &q.item, &q.at); err != nil {
			return batch, err
		}
		if len(queue) > 0 && queue[0].item.deliveryStatus != q.item.deliveryStatus {
			break
		}
		if q.item.deliveryStatus == "dispatching" {
			var attempts []eventAttempt
			if err := json.Unmarshal([]byte(q.item.attempts), &attempts); err != nil {
				return batch, storageError()
			}
			if len(attempts) > 0 {
				q.last = attempts[len(attempts)-1]
			}
			promptID := q.last.recoverablePrompt(b)
			if promptID != "" && q.item.Kind != replyReminderKind {
				if len(queue) > 0 && (queue[0].last.recoverablePrompt(b) != promptID || queue[0].last.InputHash != q.last.InputHash) {
					break
				}
				batch.retryPromptID = promptID
				queue = append(queue, q)
				if len(queue) == batchLimit+1 {
					break
				}
				continue
			}
			if perEvent {
				switch {
				case q.last.approvedContextRetry(b, q.item):
					if len(queue) > 0 && queue[0].last.ID != q.last.ID {
						continue
					}
				case q.last.ID != "" && !q.last.belongsTo(b):
					supersededIDs = append(supersededIDs, q.item.ID)
					continue
				case q.last.ID != "" && q.last.InputHash != "":
					history = append(history, q)
					continue
				default:
					missingAttemptEvidence = true
					continue
				}
			} else {
				if len(attempts) == 0 {
					return batch, storageError()
				}
				if !q.last.approvedRetry(b) {
					history = append(history, q)
					continue
				}
				if len(queue) > 0 && !batch.historyOnly && (queue[0].last.ID != q.last.ID || q.last.DeferredBy != "") {
					break
				}
				batch.historyOnly = q.last.DeferredBy != "" || q.item.Kind == replyReminderKind
			}
		} else {
			current, err := s.prepareEvent(ctx, tx, b, &q.item)
			if err != nil {
				return batch, err
			}
			if !current {
				supersededIDs = append(supersededIDs, q.item.ID)
				continue
			}
		}
		queue = append(queue, q)
		// One history scan checks all deferred digests, including those
		// behind an older attempt which may never appear in history.
		if !batch.historyOnly && len(queue) == batchLimit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return batch, err
	}
	if err := rows.Close(); err != nil {
		return batch, err
	}
	for _, id := range supersededIDs {
		if err := supersedeInternalEvent(ctx, tx, id); err != nil {
			return batch, err
		}
	}
	if len(queue) == 0 && len(history) != 0 {
		queue, batch.historyOnly = history, true
	}
	if len(queue) == 0 {
		if missingAttemptEvidence && target.binding.NextAttemptAt <= model.Now() {
			target.binding.LastError, target.binding.NextAttemptAt = delivery.DispatchAttemptEvidenceMissing, after(time.Second)
			if err := saveBinding(ctx, tx, target.binding); err != nil {
				return batch, err
			}
		}
		return batch, tx.Commit()
	}
	markdown := newMarkdownInputBatch(b)
	var handoff internalEvent
	if !batch.historyOnly && queue[0].item.deliveryStatus == "pending" && queue[0].item.Kind != replyReminderKind {
		var text string
		handoff, text, err = s.handoffPrompt(ctx, tx, b, throughSeq)
		if err != nil {
			return batch, err
		}
		markdown.handoff = text
		markdown.size += len(text)
	}
	var boundIssue *issuepkg.Issue
	var boundTicket *ticketpkg.Ticket
	batch.method = "inject"
	for _, q := range queue {
		view := q.item
		if view.deliveryStatus == "dispatching" {
			current, err := s.prepareEvent(ctx, tx, b, &view)
			if err != nil {
				return batch, err
			}
			if !current || !q.last.belongsTo(b) {
				if err := supersedeInternalEvent(ctx, tx, view.ID); err != nil {
					return batch, err
				}
				continue
			}
		}
		if batch.historyOnly {
			batch.items = append(batch.items, view)
			continue
		}
		// A reminder must have its own receipt and execution boundary.
		if len(batch.items) > 0 && (view.Kind == replyReminderKind || batch.items[0].Kind == replyReminderKind) {
			break
		}
		if view.Kind == replyReminderKind && markdown.handoff != "" {
			markdown.size -= len(markdown.handoff)
			markdown.handoff = ""
			handoff = internalEvent{}
		}
		raw, err := q.item.MarshalAgentPromptJSON()
		if err != nil {
			return batch, err
		}
		minimal := q.item
		if len(raw) > previewBytes {
			view.truncated = true
			minimal.truncated = true
			view.ticket = nil
		}
		inlineIssue := b.Role == "issue" && view.Kind == delivery.RoutedMessageKind
		inlineRouter := b.Role == "router" && view.Kind == delivery.RouteRequestKind

		ticketWork := b.Role == "ticket" &&
			(view.Kind == ticketSessionStarted || view.Kind == ticketSessionUpdateKind || view.Kind == contextSupplement)
		if !view.truncated && (inlineIssue || b.Role == "issue" && b.PreviousSessionBindingID != "") {
			if boundIssue == nil {
				issue, err := issuepkg.Read(ctx, tx, b.OwnerID)
				if err != nil {
					return batch, err
				}
				boundIssue = &issue
			}
			view.issue = boundIssue
		}
		if !view.truncated && view.Content == nil && len(view.Refs) != 0 &&
			view.Refs[0].Kind == delivery.MessageRefKind && (inlineIssue || inlineRouter) {
			err = view.loadStructuredTriggerMessage(ctx, tx, b)
		} else if !view.truncated && ticketWork {
			if boundTicket == nil {
				ticket, _, readErr := s.currentBoundTicket(ctx, tx, b)
				if readErr != nil {
					return batch, readErr
				}
				boundTicket = &ticket
			}
			if view.Kind != contextSupplement {
				view.ticket = boundTicket
			}
		}
		if !view.truncated && (ticketWork || (b.Role == "issue" && view.Kind == ticketReplyKind)) {
			err = view.loadInlineRefs(ctx, tx, markdown)
		}
		if err != nil {
			return batch, err
		}
		added, err := markdown.appendEvent(view, minimal)
		if err != nil {
			return batch, err
		}
		if !added {
			break
		}
		if len(batch.items) == 0 {
			batch.queuedAt, _ = time.Parse(time.RFC3339Nano, q.at)
		}
		batch.items = append(batch.items, q.item)
		if eventModes[q.item.route()] != injectContext {
			batch.method = "start_or_steer"
		}
	}
	if batch.historyOnly {
		batch.method = "history"
		return batch, tx.Commit()
	}
	if len(batch.items) == 0 {
		batch = internalEventBatch{}
	} else {
		batch.input, err = markdown.input()
		if err != nil {
			return batch, err
		}
		if handoff.ID != "" && batch.items[0].Kind != replyReminderKind {
			batch.items = append(batch.items, handoff)
		}
		if batch.retryPromptID != "" && (batch.method != "start_or_steer" || queue[0].last.InputHash != inputHash(batch.input.Content)) {
			batch.historyOnly = true
		}
	}
	if s.telemetry.tracesEnabled {
		for _, item := range batch.items {
			batch.links = internalEnqueue.links(ctx, tx, batch.links, item.ID, 0)
		}
	}
	return batch, tx.Commit()
}

// A replacement can create its marker after the scan. Fetch that marker by
// binding ID while keeping the summary within the original event snapshot.
// A replacement prompt belongs to the first batch only. The durable handoff
// event doubles as the one-time delivery marker, so later turns never attach
// accumulated history. A missing record is an explicit gap, not permission to
// guess that prior effects are safe.
func (s *Store) handoffPrompt(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, throughSeq int64) (internalEvent, string, error) {
	var marker internalEvent
	if !participantReplacement(b.Role) || b.PreviousSessionBindingID == "" {
		return marker, "", nil
	}
	read := func() error {
		var created string
		return scanInternalEvent(tx.QueryRowContext(ctx, `SELECT `+internalEventColumns+` FROM internal_events
 WHERE event_id=? AND kind=? AND receiver_kind=? AND receiver_id=?`,
			handoffEventID(b), sessionHandoffKind, b.Role, b.EventRecipientID()), &marker, &created)
	}
	err := read()
	missing := errors.Is(err, sql.ErrNoRows)
	if missing {
		if err := enqueueReplacementHandoff(ctx, tx, b); err != nil {
			return marker, "", err
		}
		err = read()
	}
	if err != nil || marker.deliveryStatus != "pending" {
		return internalEvent{}, "", err
	}
	text, err := s.renderReplacementSummary(ctx, tx, b, missing, throughSeq)
	return marker, text, err
}

func (d *internalEvent) loadStructuredTriggerMessage(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
	scope, args, err := scopeSQL("messages", &b)
	if err != nil {
		return err
	}
	columns := `CASE WHEN length(CAST(body->'$.content' AS BLOB))<=? THEN body->'$.content' END,
 source,thread_id,` + recordedReplyProjection
	params := []any{inlineMessageBytes}
	var content, routingRaw, quote []byte
	var source string
	targets := []any{&content, &source, &d.threadID, &quote}
	if b.Role == "router" {
		columns += "," + routing.AgentRoutingProjection
		scope += " AND " + routing.RoutingStateColumn + "='pending'"
		targets = append(targets, &routingRaw)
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
	d.routing = routingRaw
	d.quotedReply = quote
	if len(content) != 0 {
		if err := d.attachMessageContent(source, content); err != nil {
			return err
		}
	}
	return nil
}

func (d *internalEvent) attachMessageContent(source string, raw json.RawMessage) error {
	if len(raw) == 0 || len(raw) > inlineMessageBytes {
		return nil
	}
	var blocks []events.ContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return err
	}
	if len(blocks) != 0 {
		d.messageContent = append(d.messageContent, eventMessageContent{Source: source, Blocks: blocks})
	}
	return nil
}

func (d *internalEvent) loadInlineRefs(ctx context.Context, tx *sql.Tx, markdown *markdownInputBatch) error {
	indices := make(map[string]int)
	var ids []string
	for index, ref := range d.Refs {
		if ref.Inline && ref.Kind == delivery.MessageRefKind && indices[ref.ID] == 0 {
			indices[ref.ID] = index + 1
			ids = append(ids, ref.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	candidate, err := markdown.renderEvent(*d)
	if err != nil || !markdown.fits(candidate) {
		return err
	}
	renderedSize := candidate.size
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
		if err := d.attachMessageContent(source, blocks); err != nil {
			return err
		}
		if len(d.messageContent) == before {
			continue
		}
		content := &d.messageContent[before]
		content.RefIndex = indices[id]
		candidate, err := markdown.renderEvent(*d)
		if err != nil {
			return err
		}
		if markdown.fits(candidate) && candidate.size > renderedSize {
			renderedSize = candidate.size
		} else {
			d.messageContent = d.messageContent[:before]
		}
	}
	return rows.Err()
}

type dispatchTarget struct {
	binding  sessionpkg.SessionBinding
	revision int
	status   string
}

func (s *Store) readDispatchTarget(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (dispatchTarget, error) {
	current, err := readBindingByID(ctx, tx, b.ID)
	if errorCode(err) == "not_found" {
		return dispatchTarget{}, model.Problem("stale_binding", "Session binding is no longer available")
	}
	if err != nil {
		return dispatchTarget{}, err
	}
	if !sameBinding(current, b) || current.Generation != b.Generation || current.StartEventID != b.StartEventID || current.State != "ready" ||
		current.RetiredAt != "" || current.HandoffPending || current.ReplacementStarted || current.SessionID == "" || current.SessionUID == "" ||
		current.Stop != nil && (current.Stop.Status == "requested" || current.Stop.Status == "dispatching") ||
		current.Recovery != nil && current.Recovery.Status == "reconciling" {
		return dispatchTarget{}, model.Problem("stale_binding", "Session binding changed before submission")
	}
	target := dispatchTarget{binding: current, revision: current.Generation}
	switch b.Role {
	case "ticket":
		ticket, err := s.ticketForBinding(ctx, tx, current)
		if err != nil {
			return dispatchTarget{}, err
		}
		target.revision, target.status = ticket.Revision, ticket.Status
	case "issue":
		issue, err := issuepkg.Read(ctx, tx, b.OwnerID)
		if err != nil {
			return dispatchTarget{}, err
		}
		if issue.SessionBindingID != current.ID {
			return dispatchTarget{}, model.Problem("stale_binding", "Issue binding changed before submission")
		}
		target.revision, target.status = issue.Revision, issue.Status
	}
	return target, nil
}

func (s *Store) checkInternalBatchTarget(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, batch internalEventBatch) error {
	target, err := s.readDispatchTarget(ctx, tx, b)
	if err != nil {
		return err
	}
	if b.Role == "ticket" && target.status != "active" {
		return model.Problem("stale_binding", "Ticket is no longer accepting work")
	}
	if batch.bindingID != "" && (batch.bindingID != b.ID || target.revision != batch.targetRevision) {
		return model.Problem("conflict", "Target changed before Session input submission")
	}
	if batch.historyOnly {
		return model.Problem("failed_precondition", "operator reconciliation required before retry")
	}
	return nil
}

func (s *Store) admitInternalBatch(ctx context.Context, b sessionpkg.SessionBinding, batch internalEventBatch, attemptID string) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.checkInternalBatchTarget(ctx, tx, b, batch); err != nil {
		return err
	}
	if batch.items[0].deliveryStatus == "dispatching" {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status='pending')`, b.Role, b.EventRecipientID()).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return model.Problem("conflict", "new input arrived during reconciliation")
		}
	} else if b.Role == "router" {
		// Preserve prior evidence, but never replay older work behind a new input.
		_, err = tx.ExecContext(ctx, `UPDATE internal_events
 SET attempts=json_set(attempts,'$[#-1].deferredBy',?)
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status='dispatching'
 AND attempts->>'$[#-1].bindingId'=? AND attempts->>'$[#-1].deferredBy' IS NULL`,
			batch.items[0].ID, b.Role, b.EventRecipientID(), b.ID)
		if err != nil {
			return err
		}
	}
	promptID := batch.promptID(attemptID)
	attempt, err := json.Marshal(eventAttempt{
		ID: attemptID, PromptID: promptID, BindingID: b.ID, BindingGeneration: b.Generation, StartEventID: b.StartEventID, SessionID: b.SessionID, SessionUID: b.SessionUID,
		Method: batch.method, InputHash: inputHash(batch.input.Content), StartedAt: model.Now(),
	})
	if err != nil {
		return err
	}
	for _, item := range batch.items {
		if item.Recipient.Kind != b.Role || item.Recipient.id() != b.EventRecipientID() {
			return model.Problem("stale_binding", "internal event belongs to another recipient")
		}
		current, err := s.prepareEvent(ctx, tx, b, &item)
		if err != nil {
			return err
		}
		if !current {
			return model.Problem("stale_binding", "internal event is no longer current")
		}
		if item.deliveryStatus == "dispatching" {
			var attempts []eventAttempt
			if json.Unmarshal([]byte(item.attempts), &attempts) != nil || len(attempts) == 0 {
				return storageError()
			}
			last := attempts[len(attempts)-1]
			retrying := batch.retryPromptID != "" && last.recoverablePrompt(b) == promptID && last.InputHash == inputHash(batch.input.Content)
			if !retrying && (b.Role != "router" || !last.approvedRetry(b)) && !last.approvedContextRetry(b, item) {
				return model.Problem("failed_precondition", "event input is unconfirmed; verify the previous effect before retrying")
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='dispatching', attempts=json_insert(attempts,'$[#]',json(?))
 WHERE event_id=? AND delivery_status=? AND attempts=?`, string(attempt), item.ID, item.deliveryStatus, item.attempts)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return model.Problem("stale_binding", "internal event was settled or superseded")
		}
		if err := internalDispatch.save(ctx, tx, item.ID, b.Generation); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (batch internalEventBatch) promptID(attemptID string) string {
	if batch.method != "start_or_steer" {
		return ""
	}
	if batch.retryPromptID != "" {
		return batch.retryPromptID
	}
	return attemptID
}

func (s *Store) admitResumeInput(ctx context.Context, b sessionpkg.SessionBinding, batch internalEventBatch, attemptID string) error {
	return s.checkAdmittedPrompt(ctx, b, batch, attemptID, true)
}

func (s *Store) checkPromptRetry(ctx context.Context, b sessionpkg.SessionBinding, batch internalEventBatch, attemptID string) error {
	return s.checkAdmittedPrompt(ctx, b, batch, attemptID, false)
}

func (s *Store) checkAdmittedPrompt(ctx context.Context, b sessionpkg.SessionBinding, batch internalEventBatch, attemptID string, markResume bool) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.checkInternalBatchTarget(ctx, tx, b, batch); err != nil {
		return err
	}
	for _, item := range batch.items {
		current, err := s.prepareEvent(ctx, tx, b, &item)
		if err != nil {
			return err
		}
		if !current {
			return model.Problem("stale_binding", "internal event is no longer current")
		}
		if !markResume {
			var valid bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE event_id=? AND delivery_status='dispatching' AND attempts->>'$[#-1].id'=?
 AND attempts->>'$[#-1].outcome' IS NULL)`, item.ID, attemptID).Scan(&valid)
			if err != nil || !valid {
				return model.Problem("stale_binding", "internal event attempt is no longer eligible for Prompt")
			}
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE internal_events
 SET attempts=json_set(attempts,'$[#-1].resumeInput',json('true'))
 WHERE event_id=? AND delivery_status='dispatching' AND attempts->>'$[#-1].id'=?
 AND attempts->>'$[#-1].outcome' IS NULL AND attempts->>'$[#-1].resumeInput' IS NULL`, item.ID, attemptID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return model.Problem("stale_binding", "internal event attempt is no longer eligible for Resume")
		}
	}
	return tx.Commit()
}

func (s *Store) finishInternalBatch(ctx context.Context, batch internalEventBatch, a sessionpkg.Attempt) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var at any
	acceptance, err := json.Marshal(a.Acceptance)
	if err != nil {
		return err
	}
	status := deliveryStatus(a.Status, a.ObservationGap)
	if status == "sent" {
		at = model.Now()
	}
	var delivered string
	var recoverSession bool
	for _, item := range batch.items {
		result, err := tx.ExecContext(ctx, `UPDATE internal_events
 SET attempts=(SELECT json_set(internal_events.attempts, attempt.fullkey, json_patch(attempt.value,
 json_object('outcome',?1,'errorCode',?2,'observationGap',?3,'acceptance',json(?4),'errorReason',?5)))
 FROM json_each(internal_events.attempts) attempt WHERE attempt.value->>'$.id'=?7)
 WHERE event_id=?6 AND EXISTS (SELECT 1 FROM json_each(attempts)
 WHERE value->>'$.id'=?7 AND value->>'$.outcome' IS NULL)`, a.Status, a.ErrorCode, a.ObservationGap, string(acceptance), a.ErrorReason, item.ID, a.ID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 || status == "dispatching" || status == "pending" && item.deliveryStatus == "dispatching" {
			continue
		}
		// A late receipt belongs to the attempt even after retirement.
		result, err = tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status=?,sent_at=?
 WHERE event_id=? AND attempts->>'$[#-1].id'=? AND attempts->>'$[#-1].outcome'=? AND delivery_status='dispatching'
 AND (attempts->>'$[#-1].bindingGeneration' IS NULL OR EXISTS (
  SELECT 1 FROM session_bindings b WHERE b.id=attempts->>'$[#-1].bindingId' AND b.retired_at IS NULL
   AND b.generation=attempts->>'$[#-1].bindingGeneration'
   AND coalesce(b.body->>'$.startEventId','')=coalesce(attempts->>'$[#-1].startEventId','')
   AND b.body->>'$.sessionId'=attempts->>'$[#-1].sessionId' AND b.session_uid=attempts->>'$[#-1].sessionUid'
 ))`, status, at, item.ID, a.ID, a.Status)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 1 && status == "sent" && item.Recipient.Kind == "issue" {
			delivered = item.ID
		}
		recoverSession = recoverSession || changed == 1 && (a.ResumeRequired || a.ResumeFailure != nil)
	}
	if delivered != "" {
		if err := scheduleFollowupArchive(ctx, tx, batch.bindingID, delivered); err != nil {
			return err
		}
	}
	if recoverSession {
		// Publish the recovery with the event settlement so another scan
		// cannot submit the input to the same unprepared binding.
		if err := s.queueDispatchRecovery(ctx, tx, batch, a); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) queueDispatchRecovery(ctx context.Context, tx *sql.Tx, batch internalEventBatch, a sessionpkg.Attempt) error {
	b, err := readBindingByID(ctx, tx, batch.bindingID)
	if err != nil {
		return err
	}
	target, err := s.readDispatchTarget(ctx, tx, b)
	if errorCode(err) == "stale_binding" || err == nil && target.revision != batch.targetRevision {
		return nil
	}
	if err != nil {
		return err
	}
	b.State, b.LastError, b.NextAttemptAt = "pending", a.ErrorReason, ""
	b.Recovery = automaticRecovery(b)
	b.Recovery.TargetRevision, b.Recovery.ResumeRequired = target.revision, a.ResumeRequired
	if a.ResumeFailure != nil {
		b.Recovery.ResumeStartedAt = model.Now()
		b.Recovery.Resume, b.Recovery.MissingMaterialGeneration = a.ResumeFailure, a.MissingMaterialGeneration
		if a.ResumeFailure.Classification == "temporarily_unavailable" {
			b.NextAttemptAt = after(time.Second)
		}
	}
	return saveBinding(ctx, tx, b)
}

func (s *Server) coordinateInternalEvents(life, call context.Context, b sessionpkg.SessionBinding, throughSeq int64) bool {
	batch, err := s.store.selectInternalBatch(life, b, throughSeq)
	if err != nil && errorCode(err) != "stale_binding" {
		s.updateBindingAfterDispatch(life, b, batch.targetRevision, sessionpkg.Attempt{ErrorCode: "dispatch_selection_unavailable"})
	}
	if err != nil || len(batch.items) == 0 || life.Err() != nil {
		return false
	}
	if len(batch.items) == 1 && len(batch.links) == 1 {
		call = trace.ContextWithRemoteSpanContext(call, batch.links[0].SpanContext)
		batch.links = nil
	}
	call, finish := s.store.telemetry.startOperation(call, "internal_event.dispatch", b.Role, trace.WithSpanKind(trace.SpanKindConsumer), trace.WithLinks(batch.links...))
	if !batch.historyOnly {
		s.store.telemetry.recordQueueDuration(call, "internal_event", batch.queuedAt)
	}
	trace.SpanFromContext(call).SetAttributes(
		attribute.Int("superagent.event.batch.size", len(batch.items)),
		attribute.String("superagent.event.dispatch.method", batch.method),
	)
	if len(batch.items) == 1 {
		trace.SpanFromContext(call).SetAttributes(attribute.String("superagent.event.id", batch.items[0].ID))
	}
	a := sessionpkg.Attempt{ID: model.NewID("attempt")}
	a.PromptID = batch.promptID(a.ID)
	admitted := false
	a, watch := s.dispatchSessionInput(call, b, a, batch, func() error {
		err := s.store.admitInternalBatch(call, b, batch, a.ID)
		admitted = err == nil
		return err
	})
	outcome := a.Status
	switch outcome {
	case "blocked_unknown", "transport_unknown":
		outcome = "unknown"
	case "blocked":
		outcome = "failed"
	}
	if admitted {
		settled := persistInputSettlement(life, batch.items[0].ID, func(ctx context.Context) error {
			return s.store.finishInternalBatch(trace.ContextWithSpan(ctx, trace.SpanFromContext(call)), batch, a)
		})
		if !settled {
			outcome = "unknown"
		}
		if watch != nil {
			if settled && a.Status == "delivered" {
				s.stopTicketWatch(b.ID)
			}
			s.startTicketWatch(life, b, watch, settled && a.Status == "delivered")
		}
	}
	s.updateBindingAfterDispatch(life, b, batch.targetRevision, a)
	finish(outcome)
	return !batch.historyOnly
}
