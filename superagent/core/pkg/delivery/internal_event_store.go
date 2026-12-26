package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"go.opentelemetry.io/otel/propagation"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/internal/ent/internalevent"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func (r Identity) valid() bool {
	switch r.Kind {
	case "core", "router":
		return r.IssueID == "" && r.TicketID == ""
	case "issue":
		return r.IssueID != "" && len(r.IssueID) <= 512 && r.TicketID == ""
	case "ticket":
		return r.TicketID != "" && len(r.TicketID) <= 512 && r.IssueID == ""
	default:
		return false
	}
}

func CheckEventRef(ctx context.Context, tx *sql.Tx, id string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM internal_events WHERE event_id=?)", id).Scan(&exists); err != nil {
		return storageError()
	}
	if !exists {
		return model.Problem("not_found", "internal event not found")
	}
	return nil
}

// SupersedeEvent fences an unconfirmed event without changing settled history.
func SupersedeEvent(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded' WHERE event_id=? AND delivery_status IN ('pending','dispatching')`, id)
	return err
}

// SupersedeTicketEvents fences all pending work for a Ticket Session owner.
func SupersedeTicketEvents(ctx context.Context, tx *sql.Tx, ticketID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status IN ('pending','dispatching')`, ticketID)
	return err
}

type eventMessageContent struct {
	Source   string
	Blocks   []events.ContentBlock
	RefIndex int
}

func (d *Event) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(d.agentPromptFields())
}

func (d *Event) agentPromptFields() map[string]any {
	event := map[string]any{"event_id": d.ID, "kind": d.Kind}
	if d.Sender.Kind == "ticket" {
		event["ticketId"] = d.Sender.TicketID
	}
	if len(d.Refs) > 0 {
		refs := make([]Reference, len(d.Refs))
		for i, ref := range d.Refs {
			refs[i] = Reference{Kind: ref.Kind, ID: ref.ID}
		}
		event["refs"] = refs
	}
	if d.truncated {
		event["truncated"] = true
		return event
	}
	if d.Content != nil {
		event["content"] = d.Content
	}
	if d.Kind == RouteRequestKind && len(d.routing) != 0 {
		event["threadId"] = d.threadID
		event["routing"] = d.routing
	}
	if len(d.quotedReply) != 0 {
		event["quotedReply"] = d.quotedReply
	}
	return event
}

func issuePromptFields(issue *IssueFacts) map[string]any {
	return map[string]any{
		"id": issue.ID, "title": issue.Title, "workspace": issue.Workspace,
		"status": issue.Status, "revision": issue.Revision,
	}
}

func (r Identity) id() string {
	switch r.Kind {
	case "issue":
		return r.IssueID
	case "ticket":
		return r.TicketID
	default:
		return r.Kind
	}
}

func participant(kind, id string) Identity {
	r := Identity{Kind: kind}
	switch kind {
	case "ticket":
		r.TicketID = id
	case "issue":
		r.IssueID = id
	}
	return r
}

type eventMode int

const (
	recordOnly eventMode = iota
	injectContext
	notifyRole
	requestWork
)

type eventRoute struct{ kind, sender, receiver string }

var eventModes = map[eventRoute]eventMode{
	{ticketSessionStarted, "issue", "ticket"}:    requestWork,
	{ticketSessionUpdateKind, "issue", "ticket"}: requestWork,
	{contextSupplement, "issue", "ticket"}:       injectContext,

	{contextSupplement, "core", "issue"}:           injectContext,
	{ticketReplyKind, "ticket", "issue"}:           notifyRole,
	{uncertainReplyKind, "core", "issue"}:          notifyRole,
	{replyReminderKind, "core", "ticket"}:          notifyRole,
	{"issue_retitled", "issue", "issue"}:           recordOnly,
	{"issue_blocked", "issue", "issue"}:            recordOnly,
	{"issue_unblocked", "issue", "issue"}:          recordOnly,
	{"issue_summary_updated", "issue", "issue"}:    recordOnly,
	{"issue_completed", "issue", "issue"}:          recordOnly,
	{"issue_canceled", "issue", "issue"}:           recordOnly,
	{"issue_reopened", "issue", "issue"}:           recordOnly,
	{"ticket_created", "issue", "ticket"}:          recordOnly,
	{"ticket_blocked", "issue", "ticket"}:          recordOnly,
	{"ticket_completed", "issue", "ticket"}:        recordOnly,
	{"ticket_canceled", "issue", "ticket"}:         recordOnly,
	{"ticket_reopened", "issue", "ticket"}:         recordOnly,
	{"pull_request_registered", "issue", "core"}:   recordOnly,
	{"pull_request_registered", "ticket", "issue"}: recordOnly,
	{RouteRequestKind, "core", "router"}:           notifyRole,
	{RouteRequestKind, "issue", "router"}:          notifyRole,
	{RoutedMessageKind, "router", "issue"}:         notifyRole,
	{RoutedMessageKind, "core", "issue"}:           notifyRole,
	{"binding_recovered", "core", "issue"}:         notifyRole,
	{"binding_recovered", "core", "router"}:        notifyRole,
	{outboxFailedKind, "core", "router"}:           notifyRole,
	{outboxFailedKind, "core", "issue"}:            notifyRole,
}

func (d *Event) route() eventRoute {
	return eventRoute{d.Kind, d.Sender.Kind, d.Recipient.Kind}
}

func IsBoardStatusEvent(kind, receiver string) bool {
	switch receiver {
	case "issue":
		switch kind {
		case "issue_blocked", "issue_unblocked", "issue_reopened", "issue_completed", "issue_canceled":
			return true
		}
		return false
	case "ticket":
		switch kind {
		case "ticket_activated", "ticket_blocked", "ticket_reopened", "ticket_completed", "ticket_canceled":
			return true
		}
		return false
	default:
		return false
	}
}

// Producers commit the event and its business facts together.
func EnqueueEvent(ctx context.Context, tx *sql.Tx, d Event) error {
	mode, ok := eventModes[d.route()]
	if d.Sender.Kind == "core" && IsBoardStatusEvent(d.Kind, d.Recipient.Kind) {
		mode, ok = recordOnly, true
	}
	if !ok || strings.TrimSpace(d.ID) == "" || len(d.ID) > 128 ||
		!d.Sender.valid() || !d.Recipient.valid() ||
		(mode != recordOnly && d.Content == nil && len(d.InternalInfo) == 0 && len(d.Refs) == 0) {
		return model.Problem("invalid_argument", "invalid internal event identity or content")
	}
	for _, ref := range d.Refs {
		if ref.Kind == "" || ref.ID == "" {
			return model.Problem("invalid_argument", "invalid internal event reference")
		}
	}
	for _, r := range []Identity{d.Sender, d.Recipient} {
		if r.Kind == "ticket" {
			var owner string
			err := tx.QueryRowContext(ctx, "SELECT parent_id FROM work_items WHERE type='ticket' AND id=?", r.TicketID).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) {
				return model.Problem("not_found", "ticket not found")
			}
			if err != nil {
				return storageError()
			}
			if (d.Sender.Kind == "issue" && owner != d.Sender.IssueID) || (d.Recipient.Kind == "issue" && owner != d.Recipient.IssueID) {
				return model.Problem("forbidden", "event participants belong to different issues")
			}
		}
		if err := checkEventIdentity(ctx, tx, r, mode != recordOnly && r == d.Recipient && d.Kind != contextSupplement); err != nil {
			return err
		}
	}
	create := storage.EntClientForTx(tx).InternalEvent.Create().SetID(d.ID).SetKind(d.Kind).
		SetSenderKind(d.Sender.Kind).SetSenderID(d.Sender.id()).SetReceiverKind(d.Recipient.Kind).SetReceiverID(d.Recipient.id()).SetRequiresDelivery(mode != recordOnly)
	if mode != recordOnly {
		create.SetStatus(internalevent.StatusPending)
	}
	if len(d.Refs) > 0 {
		encoded, err := json.Marshal(d.Refs)
		if err != nil {
			return model.Problem("invalid_argument", "invalid internal event references")
		}
		create.SetRefs(string(encoded))
	}
	if d.Content != nil {
		encoded, err := json.Marshal(d.Content)
		if err != nil {
			return model.Problem("invalid_argument", "invalid internal event JSON content")
		}
		create.SetContent(string(encoded))
	}
	if len(d.InternalInfo) > 0 {
		create.SetInternalInfo(string(d.InternalInfo))
	}
	if err := create.SetCreatedAt(model.Now()).Exec(ctx); err != nil {
		return storageError()
	}
	if err := saveEnqueueTrace(ctx, tx, d.ID); err != nil {
		return err
	}
	if mode == recordOnly {
		return nil
	}
	return WakeEventRecipient(ctx, tx, d.Recipient.Kind, d.Recipient.id(), d.Kind != replyReminderKind)
}

const DispatchAttemptEvidenceMissing = "dispatch_attempt_evidence_missing"

func WakeEventRecipient(ctx context.Context, tx *sql.Tx, role, recipientID string, wakeArchived bool) error {
	if role == "router" {
		recipientID = ""
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_bindings SET next_attempt_at='',
 body=CASE WHEN ?3 AND NOT coalesce(body->>'$.archive.requireStopped',0)
 THEN json_remove(json_set(body,'$.nextAttemptAt',''),'$.archive') ELSE json_set(body,'$.nextAttemptAt','') END
 WHERE role=?1 AND owner_id=?2 AND retired_at IS NULL
 AND ((state='ready' AND next_attempt_at<>'' AND body->>'$.lastError'=?4)
  OR (?3 AND (body->>'$.archive' IS NOT NULL AND NOT coalesce(body->>'$.archive.requireStopped',0)
   OR (state='pending' AND body->>'$.recovery.status'='observing' AND body->>'$.recovery.resumeStartedAt' IS NULL))))`,
		role, recipientID, wakeArchived, DispatchAttemptEvidenceMissing); err != nil {
		return storageError()
	}
	return nil
}

func saveEnqueueTrace(ctx context.Context, tx *sql.Tx, id string) error {
	carrier := make(propagation.MapCarrier, 2)
	(propagation.TraceContext{}).Inject(ctx, carrier)
	parent := carrier.Get("traceparent")
	if parent == "" {
		return nil
	}
	state := carrier.Get("tracestate")
	if len(state) > 512 {
		state = ""
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO trace_associations
 (collection,object_id,phase,revision,traceparent,tracestate,created_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(collection,object_id,phase,revision) DO NOTHING`, "internal-events", id, "enqueue", 0, parent, state, model.Now())
	if err != nil {
		return storageError()
	}
	return nil
}

func checkEventIdentity(ctx context.Context, tx *sql.Tx, r Identity, recipient bool) error {
	switch r.Kind {
	case "issue":
		_, err := readIssue(ctx, tx, r.IssueID)
		return err
	case "ticket":
		if !recipient {
			return nil
		}
		ticket, err := readTicket(ctx, tx, r.TicketID)
		if err != nil {
			return err
		}
		if terminal(ticket.Status) {
			return model.Problem("stale_binding", "ticket Session no longer owns the current Ticket")
		}
		if ticket.CurrentBindingID == "" {
			return model.Problem("stale_binding", "ticket has no current binding")
		}
		var owner string
		err = tx.QueryRowContext(ctx, `SELECT owner_id FROM session_bindings WHERE id=? AND role='ticket' AND retired_at IS NULL`, ticket.CurrentBindingID).Scan(&owner)
		if err != nil || owner != ticket.ID {
			return model.Problem("stale_binding", "ticket owner changed")
		}
		return nil
	}
	return nil
}

const EventColumns = `event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,content,refs,created_at,delivery_status,attempts`

func ScanEvent(row interface{ Scan(...any) error }, d *Event, createdAt *string) error {
	var senderKind, senderID, receiverKind, receiverID string
	var content, refs []byte
	if err := row.Scan(&d.ID, &d.Kind, &senderKind, &senderID, &receiverKind, &receiverID, &content, &refs, createdAt, &d.deliveryStatus, &d.attempts); err != nil {
		return err
	}
	d.Sender = participant(senderKind, senderID)
	d.Recipient = participant(receiverKind, receiverID)
	if len(content) != 0 && json.Unmarshal(content, &d.Content) != nil || json.Unmarshal(refs, &d.Refs) != nil {
		return storageError()
	}
	return nil
}

// supersedeInternalEvent fences an unconfirmed item. A late receipt cannot
// change its state and a confirmed item retains its acceptance history.
func supersedeInternalEvent(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded' WHERE event_id=? AND delivery_status IN ('pending','dispatching')`, id)
	return err
}

func supersedeTicketBindingEvents(ctx context.Context, tx *sql.Tx, ticketID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status IN ('pending','dispatching')`, ticketID)
	return err
}

func RecoverInternalEvents(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT receiver_id FROM internal_events
 WHERE receiver_kind='ticket' AND delivery_status IN ('pending','dispatching')
 AND (kind<>'context_supplement' OR NOT EXISTS (
 SELECT 1 FROM work_items WHERE type='ticket' AND work_items.id=internal_events.receiver_id AND `+unfinishedTicket+`))`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		err := checkEventIdentity(ctx, tx, Identity{Kind: "ticket", TicketID: id}, true)
		switch errorCode(err) {
		case "":
		case "not_found", "stale_binding":
			if err := supersedeTicketBindingEvents(ctx, tx, id); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}
