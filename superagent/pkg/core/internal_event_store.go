package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/internalevent"
)

const contextSupplement = "context_supplement"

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

type eventReference struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	TicketID     string `json:"ticket_id,omitempty"`
	GoalRevision int    `json:"goal_revision,omitempty"`
}

type eventMessageContent struct {
	ID            string
	Source        string
	Blocks        []events.ContentBlock
	MaterialIndex int
	size          int
}

type internalEvent struct {
	ID             string             `json:"event_id"`
	Kind           string             `json:"kind"`
	Sender         eventIdentity      `json:"sender"`
	Recipient      eventIdentity      `json:"recipient"`
	Content        *StructuredContent `json:"content,omitempty"`
	InternalInfo   json.RawMessage    `json:"internal_info,omitempty"`
	Refs           []eventReference   `json:"refs,omitempty"`
	deliveryStatus string
	lastAttempt    eventAttempt
	// Optional facts on the copy used for dispatch.
	truncated            bool
	threadID             string
	routing              json.RawMessage
	quotedReply          json.RawMessage
	issue                *Issue
	ticket               *Ticket
	report               *Report
	reportTicketRevision int
	messageContent       []eventMessageContent
	replyInstruction     string
}

type messageContentReference struct {
	MessageID  string `json:"messageId"`
	BlockCount int    `json:"blockCount"`
}

func (d *internalEvent) MarshalAgentPromptJSON() ([]byte, error) {
	event, err := d.agentPromptFields()
	if err != nil {
		return nil, err
	}
	return json.Marshal(event)
}

func (d *internalEvent) agentPromptFields() (map[string]any, error) {
	event := map[string]any{"event_id": d.ID, "kind": d.Kind}
	var refs []eventReference
	for _, ref := range d.Refs {
		if ref.Kind != "ticket" {
			refs = append(refs, ref)
		}
	}
	if len(refs) > 0 {
		event["refs"] = refs
	}
	if d.truncated {
		event["truncated"] = true
		return event, nil
	}
	if d.replyInstruction != "" {
		event["replyInstruction"] = d.replyInstruction
	}
	if d.Content != nil {
		event["content"] = d.Content
	}
	if d.Kind == routeRequestKind && len(d.routing) != 0 {
		event["threadId"] = d.threadID
		event["routing"] = d.routing
	}
	if len(d.messageContent) != 0 {
		list := make([]messageContentReference, 0, len(d.messageContent))
		for _, content := range d.messageContent {
			list = append(list, content.reference())
		}
		event["messageContent"] = list
	}
	if len(d.quotedReply) != 0 {
		event["quotedReply"] = d.quotedReply
	}
	if d.issue != nil {
		event["issue"] = issuePromptFields(d.issue)
	}
	if d.ticket != nil {
		ticket := *d.ticket
		ticket.promptEventKind = d.Kind
		raw, err := ticket.MarshalAgentPromptJSON()
		if err != nil {
			return nil, err
		}
		event["ticket"] = json.RawMessage(raw)
	}
	if d.report != nil {
		raw, err := d.report.MarshalAgentPromptJSON()
		if err != nil {
			return nil, err
		}
		event["report"] = json.RawMessage(raw)
	}
	return event, nil
}

func issuePromptFields(issue *Issue) map[string]any {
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
	{ticketSessionStarted, "issue", "ticket"}:      requestWork,
	{ticketSessionStarted, "core", "ticket"}:       requestWork,
	{ticketSessionUpdateKind, "issue", "ticket"}:   requestWork,
	{contextSupplement, "issue", "ticket"}:         injectContext,
	{contextSupplement, "ticket", "issue"}:         injectContext,
	{contextSupplement, "core", "issue"}:           injectContext,
	{contextSupplement, "core", "ticket"}:          injectContext,
	{contextSupplement, "core", "router"}:          injectContext,
	{reportSubmittedKind, "ticket", "issue"}:       notifyRole,
	{reportReminderKind, "core", "ticket"}:         notifyRole,
	{"ticket_created", "issue", "ticket"}:          recordOnly,
	{"ticket_blocked", "issue", "ticket"}:          recordOnly,
	{"ticket_completed", "issue", "ticket"}:        recordOnly,
	{"ticket_canceled", "issue", "ticket"}:         recordOnly,
	{"ticket_reopened", "issue", "ticket"}:         recordOnly,
	{"pull_request_registered", "issue", "core"}:   recordOnly,
	{"pull_request_registered", "ticket", "issue"}: recordOnly,
	{routeRequestKind, "core", "router"}:           notifyRole,
	{routeRequestKind, "issue", "router"}:          notifyRole,
	{routedMessageKind, "router", "issue"}:         notifyRole,
	{routedMessageKind, "core", "issue"}:           notifyRole,
	{"binding_recovered", "core", "issue"}:         notifyRole,
	{"binding_recovered", "core", "router"}:        notifyRole,
	{"outbox_failed", "core", "router"}:            notifyRole,
	{"outbox_failed", "core", "issue"}:             notifyRole,
}

func (d internalEvent) route() eventRoute {
	return eventRoute{d.Kind, d.Sender.Kind, d.Recipient.Kind}
}

// Producers commit the event and its business facts together.
func enqueueInternalEvent(ctx context.Context, tx *sql.Tx, d internalEvent) error {
	mode, ok := eventModes[d.route()]
	if !ok || strings.TrimSpace(d.ID) == "" || len(d.ID) > 128 ||
		!d.Sender.valid() || !d.Recipient.valid() ||
		(mode != recordOnly && d.Content == nil && len(d.InternalInfo) == 0 && len(d.Refs) == 0) {
		return problem("invalid_argument", "invalid internal event identity or content")
	}
	for _, ref := range d.Refs {
		if ref.Kind == "" || ref.ID == "" || ref.GoalRevision < 0 {
			return problem("invalid_argument", "invalid internal event reference")
		}
	}
	for _, r := range []eventIdentity{d.Sender, d.Recipient} {
		if r.Kind == "ticket" {
			var owner string
			err := tx.QueryRowContext(ctx, "SELECT issue_id FROM tickets WHERE id=?", r.TicketID).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) {
				return problem("not_found", "ticket not found")
			}
			if err != nil {
				return storageError()
			}
			if (d.Sender.Kind == "issue" && owner != d.Sender.IssueID) || (d.Recipient.Kind == "issue" && owner != d.Recipient.IssueID) {
				return problem("forbidden", "event participants belong to different issues")
			}
		}
		if err := checkEventIdentity(ctx, tx, r, mode != recordOnly && r == d.Recipient); err != nil {
			return err
		}
	}
	create := entClientForTx(tx).InternalEvent.Create().SetID(d.ID).SetKind(d.Kind).
		SetSenderKind(d.Sender.Kind).SetSenderID(d.Sender.id()).SetReceiverKind(d.Recipient.Kind).SetReceiverID(d.Recipient.id()).SetRequiresDelivery(mode != recordOnly)
	if mode != recordOnly {
		create.SetStatus(internalevent.StatusPending)
	}
	if len(d.Refs) > 0 {
		refs, err := json.Marshal(d.Refs)
		if err != nil {
			return problem("invalid_argument", "invalid internal event references")
		}
		create.SetRefs(string(refs))
	}
	if d.Content != nil {
		content, err := json.Marshal(d.Content)
		if err != nil {
			return problem("invalid_argument", "invalid internal event JSON content")
		}
		create.SetContent(string(content))
	}
	if len(d.InternalInfo) > 0 {
		body, err := json.Marshal(d.InternalInfo)
		if err != nil {
			return problem("invalid_argument", "invalid internal event JSON content")
		}
		create.SetInternalInfo(string(body))
	}
	if err := create.SetCreatedAt(now()).Exec(ctx); err != nil {
		return storageError()
	}
	if mode == recordOnly {
		return nil
	}
	return internalEnqueue.save(ctx, tx, d.ID, 0)
}

func checkEventIdentity(ctx context.Context, tx *sql.Tx, r eventIdentity, recipient bool) error {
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
		if ticket.CurrentSessionBindingID == "" {
			return problem("stale_binding", "ticket has no current binding")
		}
		binding, err := loadTicketBinding(ctx, tx, ticket.CurrentSessionBindingID)
		if err != nil {
			return err
		}
		if binding.OwnerID != ticket.ID {
			return problem("stale_binding", "ticket owner changed")
		}
		_, err = ticketForBinding(ctx, tx, binding)
		return err
	}
	return nil
}

const internalEventColumns = `event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,content,refs,created_at,delivery_status,attempts->'$[#-1]'`

func scanInternalEvent(row interface{ Scan(...any) error }, d *internalEvent, createdAt *string) error {
	var senderKind, senderID, receiverKind, receiverID string
	var content, refs, attempt []byte
	if err := row.Scan(&d.ID, &d.Kind, &senderKind, &senderID, &receiverKind, &receiverID, &content, &refs, createdAt, &d.deliveryStatus, &attempt); err != nil {
		return err
	}
	d.Sender = participant(senderKind, senderID)
	d.Recipient = participant(receiverKind, receiverID)
	if len(attempt) > 0 && json.Unmarshal(attempt, &d.lastAttempt) != nil {
		return storageError()
	}
	if len(content) != 0 && json.Unmarshal(content, &d.Content) != nil || json.Unmarshal(refs, &d.Refs) != nil {
		return storageError()
	}
	return nil
}

// supersedeInternalEvent fences an unconfirmed item. A late receipt cannot
// change its state and a confirmed item retains its acceptance history.
func supersedeInternalEvent(ctx context.Context, tx *sql.Tx, id string) error {
	return entClientForTx(tx).InternalEvent.Update().Where(internalevent.IDEQ(id),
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
 WHERE receiver_kind='ticket' AND delivery_status IN ('pending','dispatching')`)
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

func recordTicketEvent(ctx context.Context, tx *sql.Tx, ticket Ticket, kind, text string) error {
	data, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	return enqueueInternalEvent(ctx, tx, internalEvent{ID: newID("evt"), Kind: kind,
		Sender: eventIdentity{Kind: "issue", IssueID: ticket.IssueID}, Recipient: eventIdentity{Kind: "ticket", TicketID: ticket.ID},
		Content: &StructuredContent{Type: "markdown", Data: data}})
}
