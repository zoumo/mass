package core

import (
	"context"
	"database/sql"
	"encoding/json"

	entsql "entgo.io/ent/dialect/sql"

	coreent "github.com/zoumo/mass/superagent/pkg/core/internal/ent"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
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
	// remain available for the next Issue binding.
	if err := revokeBinding(ctx, tx, b.ID); err != nil {
		return err
	}
	if _, err := requestBindingStop(ctx, tx, b.ID, at); err != nil {
		return err
	}
	var items []Ticket
	rows, err := tx.QueryContext(ctx, "SELECT body "+unfinishedTicketsInIssue+" ORDER BY seq", b.OwnerID)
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

func revokeBinding(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET state='revoked',next_attempt_at='',
 body=json_set(body,'$.state','revoked','$.nextAttemptAt','') WHERE id=?`, id)
	if err != nil {
		return storageError()
	}
	return nil
}

func previousTicketBinding(ctx context.Context, tx *sql.Tx, ticketID string) (SessionBinding, error) {
	var b SessionBinding
	row, err := entClientForTx(tx).SessionBinding.Query().Where(sessionbinding.RoleEQ("ticket"), sessionbinding.OwnerIDEQ(ticketID)).
		Order(sessionbinding.ByGeneration(entsql.OrderDesc())).Select(sessionbinding.FieldBody).First(ctx)
	if err != nil {
		if coreent.IsNotFound(err) {
			return b, nil
		}
		return b, storageError()
	}
	b, err = decodeEntityJSON[SessionBinding](row.Body, nil)
	if err != nil {
		return b, err
	}
	if b.State != "revoked" || b.PreparationStarted && b.Close == nil {
		return b, &Error{Code: "failed_precondition", Message: "Previous Ticket Session release is unconfirmed; inspect and recover the retired binding", Resource: b.ID}
	}
	return b, nil
}
