package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	entsql "entgo.io/ent/dialect/sql"

	coreent "github.com/zoumo/mass/superagent/pkg/core/internal/ent"
	"github.com/zoumo/mass/superagent/pkg/core/internal/ent/sessionbinding"
)

// Both lifecycle reads must seek the partial index built at startup. SQLite
// can otherwise prefer scanning the Issue's full status index for EXISTS.
const unfinishedTicketsInIssue = "FROM tickets INDEXED BY tickets_unfinished WHERE issue_id=? AND " + unfinishedTicket

type LifecycleRequest struct {
	OperationID      string `json:"operationId"`
	ExpectedRevision int    `json:"expectedRevision"`
	Reason           string `json:"reason"`
}

type TicketLifecycleRequest struct {
	LifecycleRequest
	TicketID string `json:"ticketId"`
}

type LifecycleChange struct {
	Reason           string `json:"reason"`
	At               string `json:"at"`
	SessionBindingID string `json:"sessionBindingId"`
}

// BindingClose records verified resource release separately from observation of
// a particular native turn. Never infer a turn outcome from this resource fact.
type BindingClose struct {
	At              string `json:"at"`
	ResourceVersion string `json:"resourceVersion"`
	Method          string `json:"method"`
	Reusable        bool   `json:"reusable"`
}

func changeTicketLifecycle(tool string, r TicketLifecycleRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		if _, err := currentIssue(ctx, tx, b); err != nil {
			return nil, err
		}
		ticket, err := issueTicket(ctx, tx, b, r.TicketID)
		if err != nil {
			return nil, err
		}
		if err := checkRevision(ticket.ID, r.ExpectedRevision, ticket.Revision); err != nil {
			return nil, err
		}
		change := LifecycleChange{Reason: r.Reason, At: now(), SessionBindingID: b.ID}
		if strings.TrimSpace(change.Reason) == "" {
			return nil, problem("invalid_argument", "a lifecycle reason is required")
		}
		if tool == "ticket_cancel" {
			return cancelTicket(ctx, tx, ticket, change)
		}
		if !terminal(ticket.Status) {
			return nil, problem("failed_precondition", "Ticket must be terminal before reopening")
		}
		prior := ticket.Status
		ticket.Status, ticket.UpdatedAt, ticket.Reopening = "pending", change.At, &change
		if len(ticket.Blockers) != 0 {
			ticket.Status = "blocked"
		}
		ticket.Revision++
		commitGate("lifecycle_before_transition")
		if err := saveTicketLifecycleTransition(ctx, tx, &ticket, prior); err != nil {
			return nil, err
		}
		return WorkReceipt{Ticket: ticket}, nil
	}
}

func cancelTicket(ctx context.Context, tx *sql.Tx, ticket Ticket, change LifecycleChange) (WorkReceipt, error) {
	if terminal(ticket.Status) {
		return WorkReceipt{}, problem("failed_precondition", "Ticket is already terminal")
	}
	var retired *SessionBinding
	if ticket.CurrentSessionBindingID != "" {
		x, err := retireTicketBinding(ctx, tx, ticket, change.At, true)
		if err != nil {
			return WorkReceipt{}, err
		}
		retired = &x
	}
	prior := ticket.Status
	ticket.Status, ticket.UpdatedAt, ticket.CurrentSessionBindingID, ticket.Cancellation = "canceled", change.At, "", &change
	ticket.Revision++
	commitGate("lifecycle_before_transition")
	if err := saveTicketLifecycleTransition(ctx, tx, &ticket, prior); err != nil {
		return WorkReceipt{}, err
	}
	return WorkReceipt{Ticket: ticket, SessionBinding: retired}, nil
}

func changeIssueLifecycle(tool string, r LifecycleRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		t, err := readIssue(ctx, tx, b.OwnerID)
		if err != nil {
			return nil, err
		}
		if err := checkRevision(t.ID, r.ExpectedRevision, t.Revision); err != nil {
			return nil, err
		}
		change := LifecycleChange{Reason: r.Reason, At: now(), SessionBindingID: b.ID}
		if strings.TrimSpace(change.Reason) == "" {
			return nil, problem("invalid_argument", "a lifecycle reason is required")
		}
		if tool == "issue_cancel" {
			if terminal(t.Status) {
				return nil, problem("failed_precondition", "Issue is already terminal")
			}
			t.Status, t.Cancellation = "canceled", &change
			if err := cancelIssueWork(ctx, tx, b, t.LifecycleGeneration, change); err != nil {
				return nil, err
			}
		} else {
			if !terminal(t.Status) {
				return nil, problem("failed_precondition", "Issue must be terminal before reopening")
			}
			t.Status, t.Reopening = "active", &change
		}
		t.Revision++
		t.LifecycleGeneration++
		t.UpdatedAt = change.At
		if err := saveIssue(ctx, tx, &t); err != nil {
			return nil, err
		}
		return t, nil
	}
}

func cancelIssueWork(ctx context.Context, tx *sql.Tx, b SessionBinding, issueGeneration int, change LifecycleChange) error {
	if err := closeIssueScheduledTasks(ctx, tx, b.OwnerID, issueGeneration, change.At); err != nil {
		return err
	}
	// Fence lifecycle commands immediately. Undelivered source and report facts
	// remain available for the next Issue binding.
	if err := revokeBinding(ctx, tx, b.ID); err != nil {
		return err
	}
	if _, err := requestBindingStop(ctx, tx, b.ID, change.At); err != nil {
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
		if _, err := cancelTicket(ctx, tx, ticket, change); err != nil {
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
