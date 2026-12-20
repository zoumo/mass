package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"strings"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/internal/ent/internalevent"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

const (
	contextSupplement       = "context_supplement"
	outboxFailedKind        = "outbox_failed"
	ticketSessionStarted    = delivery.TicketSessionStartedKind
	ticketSessionUpdateKind = delivery.TicketSessionUpdateKind
	ticketReplyKind         = delivery.TicketReplyKind
	uncertainReplyKind      = delivery.UncertainReplyKind
	replyReminderKind       = delivery.ReplyReminderKind
)

type eventIdentity struct {
	Kind     string `json:"kind"`
	IssueID  string `json:"issue_id,omitempty"`
	TicketID string `json:"ticket_id,omitempty"`
}

func (r eventIdentity) valid() bool {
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

func checkInternalEventRef(ctx context.Context, tx *sql.Tx, id string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM internal_events WHERE event_id=?)", id).Scan(&exists); err != nil {
		return storageError()
	}
	if !exists {
		return model.Problem("not_found", "internal event not found")
	}
	return nil
}

type eventMessageContent struct {
	Source   string
	Blocks   []events.ContentBlock
	RefIndex int
}

type internalEvent struct {
	ID             string                     `json:"event_id"`
	Kind           string                     `json:"kind"`
	Sender         eventIdentity              `json:"sender"`
	Recipient      eventIdentity              `json:"recipient"`
	Content        *model.StructuredContent   `json:"content,omitempty"`
	InternalInfo   json.RawMessage            `json:"internal_info,omitempty"`
	Refs           []ticketpkg.EventReference `json:"refs,omitempty"`
	deliveryStatus string
	attempts       string
	// Optional facts on the copy used for dispatch.
	truncated      bool
	threadID       string
	routing        json.RawMessage
	quotedReply    json.RawMessage
	issue          *issuepkg.Issue
	ticket         *ticketpkg.Ticket
	messageContent []eventMessageContent
}

func (d *internalEvent) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(d.agentPromptFields())
}

func (d *internalEvent) agentPromptFields() map[string]any {
	event := map[string]any{"event_id": d.ID, "kind": d.Kind}
	if d.Sender.Kind == "ticket" {
		event["ticketId"] = d.Sender.TicketID
	}
	if len(d.Refs) > 0 {
		refs := make([]ticketpkg.EventReference, len(d.Refs))
		for i, ref := range d.Refs {
			refs[i] = ticketpkg.EventReference{Kind: ref.Kind, ID: ref.ID}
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
	if d.Kind == delivery.RouteRequestKind && len(d.routing) != 0 {
		event["threadId"] = d.threadID
		event["routing"] = d.routing
	}
	if len(d.quotedReply) != 0 {
		event["quotedReply"] = d.quotedReply
	}
	return event
}

func issuePromptFields(issue *issuepkg.Issue) map[string]any {
	return map[string]any{
		"id": issue.ID, "title": issue.Title, "workspace": issue.Workspace,
		"status": issue.Status, "revision": issue.Revision,
	}
}

func (r eventIdentity) id() string {
	switch r.Kind {
	case "issue":
		return r.IssueID
	case "ticket":
		return r.TicketID
	default:
		return r.Kind
	}
}

func participant(kind, id string) eventIdentity {
	r := eventIdentity{Kind: kind}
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

	{contextSupplement, "core", "issue"}:            injectContext,
	{ticketReplyKind, "ticket", "issue"}:            notifyRole,
	{uncertainReplyKind, "core", "issue"}:           notifyRole,
	{replyReminderKind, "core", "ticket"}:           notifyRole,
	{"issue_retitled", "issue", "issue"}:            recordOnly,
	{"issue_blocked", "issue", "issue"}:             recordOnly,
	{"issue_unblocked", "issue", "issue"}:           recordOnly,
	{"issue_summary_updated", "issue", "issue"}:     recordOnly,
	{"issue_completed", "issue", "issue"}:           recordOnly,
	{"issue_canceled", "issue", "issue"}:            recordOnly,
	{"issue_reopened", "issue", "issue"}:            recordOnly,
	{"ticket_created", "issue", "ticket"}:           recordOnly,
	{"ticket_blocked", "issue", "ticket"}:           recordOnly,
	{"ticket_completed", "issue", "ticket"}:         recordOnly,
	{"ticket_canceled", "issue", "ticket"}:          recordOnly,
	{"ticket_reopened", "issue", "ticket"}:          recordOnly,
	{"pull_request_registered", "issue", "core"}:    recordOnly,
	{"pull_request_registered", "ticket", "issue"}:  recordOnly,
	{delivery.RouteRequestKind, "core", "router"}:   notifyRole,
	{delivery.RouteRequestKind, "issue", "router"}:  notifyRole,
	{delivery.RoutedMessageKind, "router", "issue"}: notifyRole,
	{delivery.RoutedMessageKind, "core", "issue"}:   notifyRole,
	{"binding_recovered", "core", "issue"}:          notifyRole,
	{"binding_recovered", "core", "router"}:         notifyRole,
	{outboxFailedKind, "core", "router"}:            notifyRole,
	{outboxFailedKind, "core", "issue"}:             notifyRole,
}

func (d *internalEvent) observesTicketExecution() bool {
	return eventModes[d.route()] == requestWork
}

func (d *internalEvent) route() eventRoute {
	return eventRoute{d.Kind, d.Sender.Kind, d.Recipient.Kind}
}

// Producers commit the event and its business facts together.
func enqueueInternalEvent(ctx context.Context, tx *sql.Tx, d internalEvent) error {
	mode, ok := eventModes[d.route()]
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
	for _, r := range []eventIdentity{d.Sender, d.Recipient} {
		if r.Kind == "ticket" {
			var owner string
			err := tx.QueryRowContext(ctx, "SELECT issue_id FROM tickets WHERE id=?", r.TicketID).Scan(&owner)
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
		refs, err := json.Marshal(d.Refs)
		if err != nil {
			return model.Problem("invalid_argument", "invalid internal event references")
		}
		create.SetRefs(string(refs))
	}
	if d.Content != nil {
		content, err := json.Marshal(d.Content)
		if err != nil {
			return model.Problem("invalid_argument", "invalid internal event JSON content")
		}
		create.SetContent(string(content))
	}
	if len(d.InternalInfo) > 0 {
		body, err := json.Marshal(d.InternalInfo)
		if err != nil {
			return model.Problem("invalid_argument", "invalid internal event JSON content")
		}
		create.SetInternalInfo(string(body))
	}
	if err := create.SetCreatedAt(model.Now()).Exec(ctx); err != nil {
		return storageError()
	}
	if mode == recordOnly {
		return nil
	}
	// Wake a parked binding in the same commit as its new input.
	if d.Kind != replyReminderKind {
		owner := d.Recipient.id()
		if d.Recipient.Kind == "router" {
			owner = ""
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_bindings SET next_attempt_at='',body=json_remove(json_set(body,'$.nextAttemptAt',''),'$.archive')
 WHERE role=? AND owner_id=? AND retired_at IS NULL AND (body->>'$.archive' IS NOT NULL
 OR (state='pending' AND body->>'$.recovery.status'='observing' AND body->>'$.recovery.resumeStartedAt' IS NULL))`, d.Recipient.Kind, owner); err != nil {
			return storageError()
		}
	}
	return internalEnqueue.save(ctx, tx, d.ID, 0)
}

func checkEventIdentity(ctx context.Context, tx *sql.Tx, r eventIdentity, recipient bool) error {
	switch r.Kind {
	case "issue":
		_, err := issuepkg.Read(ctx, tx, r.IssueID)
		return err
	case "ticket":
		if !recipient {
			return nil
		}
		ticket, err := readTicket(ctx, tx, r.TicketID)
		if err != nil {
			return err
		}
		if ticket.CurrentSessionBindingID == "" {
			return model.Problem("stale_binding", "ticket has no current binding")
		}
		binding, err := readBindingByID(ctx, tx, ticket.CurrentSessionBindingID)
		if err != nil {
			return err
		}
		if binding.OwnerID != ticket.ID {
			return model.Problem("stale_binding", "ticket owner changed")
		}
		if binding.State == "revoked" || ticket.CurrentSessionBindingID != binding.ID || ticketpkg.Terminal(ticket.Status) {
			return model.Problem("stale_binding", "Ticket Session no longer owns the current Ticket")
		}
		return nil
	}
	return nil
}

const internalEventColumns = `event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,content,refs,created_at,delivery_status,attempts`

func scanInternalEvent(row interface{ Scan(...any) error }, d *internalEvent, createdAt *string) error {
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
	return storage.EntClientForTx(tx).InternalEvent.Update().Where(internalevent.IDEQ(id),
		internalevent.StatusIn(internalevent.StatusPending, internalevent.StatusDispatching)).
		SetStatus(internalevent.StatusSuperseded).Exec(ctx)
}

func supersedeTicketBindingEvents(ctx context.Context, tx *sql.Tx, ticketID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status IN ('pending','dispatching')`, ticketID)
	return err
}

func recoverInternalEvents(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT receiver_id FROM internal_events
 WHERE receiver_kind='ticket' AND delivery_status IN ('pending','dispatching')
 AND (kind<>'context_supplement' OR NOT EXISTS (
 SELECT 1 FROM tickets WHERE tickets.id=internal_events.receiver_id AND `+unfinishedTicket+`))`)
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
		err := checkEventIdentity(ctx, tx, eventIdentity{Kind: "ticket", TicketID: id}, true)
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
