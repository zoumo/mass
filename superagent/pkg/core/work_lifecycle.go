package core

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Both lifecycle reads must seek the partial index built at startup. SQLite
// can otherwise prefer scanning the Issue's full status index for EXISTS.
const unfinishedTicketsInIssue = "FROM tickets INDEXED BY tickets_unfinished WHERE issue_id=? AND " + unfinishedTicket

// BindingClose records verified resource release separately from observation of
// a particular native turn. Never infer a turn outcome from this resource fact.
type BindingClose struct {
	At              string `json:"at"`
	ResourceVersion string `json:"resourceVersion"`
	Method          string `json:"method"`
	Reusable        bool   `json:"reusable"`
}

func cancelIssueWork(ctx context.Context, tx *sql.Tx, b SessionBinding, issueGeneration int, content *StructuredContent) error {
	at := now()
	if err := closeIssueScheduledTasks(ctx, tx, b.OwnerID, issueGeneration, at); err != nil {
		return err
	}
	// Fence lifecycle commands immediately. Undelivered source and reply facts
	// remain available when the Issue resumes.
	b.State, b.NextAttemptAt, b.HandoffPending = "dormant", "", true
	if err := saveBinding(ctx, tx, b); err != nil {
		return err
	}
	if _, err := requestBindingStop(ctx, tx, b.ID, at); err != nil {
		return err
	}
	var items []Ticket
	rows, err := tx.QueryContext(ctx, "SELECT "+ticketProjection+" "+unfinishedTicketsInIssue+" ORDER BY seq", b.OwnerID)
	if err != nil {
		return storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ticket Ticket
		var raw []byte
		if rows.Scan(&raw) != nil || json.Unmarshal(raw, &ticket) != nil {
			return storageError()
		}
		items = append(items, ticket)
	}
	if rows.Err() != nil || rows.Close() != nil {
		return storageError()
	}
	for _, ticket := range items {
		if _, err := finishTicket(ctx, tx, &ticket, "canceled", content); err != nil {
			return err
		}
		if err := enqueueInternalEvent(ctx, tx, ticketEvent(ticket, newID("evt"), "ticket_canceled", content, nil)); err != nil {
			return err
		}
	}
	return nil
}

func (b *SessionBinding) retire(at string) {
	b.State, b.NextAttemptAt, b.RetiredAt, b.RetiredReason = "revoked", "", at, "replaced"
}
