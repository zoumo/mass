package server

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

// Seek the partial index for both completion and cancellation.
const unfinishedTicketsInIssue = "FROM work_items INDEXED BY work_items_unfinished WHERE type='ticket' AND parent_id=? AND " + unfinishedTicket

// sessionpkg.BindingClose records verified resource release separately from observation of
// a particular native turn. Never infer a turn outcome from this resource fact.
func (s *Store) cancelIssueWork(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, content *model.StructuredContent) error {
	at := model.Now()
	// Fence lifecycle commands immediately. Undelivered source and reply facts
	// remain available when the Issue resumes.
	b.State, b.NextAttemptAt, b.HandoffPending = "dormant", "", true
	if err := saveBinding(ctx, tx, b); err != nil {
		return err
	}
	if _, err := requestBindingStop(ctx, tx, b.ID, at); err != nil {
		return err
	}
	return s.finishIssueTickets(ctx, tx, b.OwnerID, "canceled", content, nil)
}

func (s *Store) finishIssueTickets(ctx context.Context, tx *sql.Tx, issueID, status string, content *model.StructuredContent, refs []ticketpkg.EventReference) error {
	var items []ticketpkg.Ticket
	rows, err := tx.QueryContext(ctx, "SELECT "+ticketProjection+" "+unfinishedTicketsInIssue+" ORDER BY seq", issueID)
	if err != nil {
		return storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ticket ticketpkg.Ticket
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
		previous := ticket.Status
		if _, err := s.ticket.Finish(ctx, tx, &ticket, status, content); err != nil {
			return err
		}
		event := ticketpkg.NewEvent(ticket, model.NewID("evt"), "ticket_"+status, content, refs)
		if status == "completed" {
			event.InternalInfo, err = json.Marshal(map[string]string{"completedByIssue": issueID, "previousStatus": previous})
			if err != nil {
				return err
			}
		}
		if err := enqueueInternalEvent(ctx, tx, internalEventFromDelivery(event)); err != nil {
			return err
		}
	}
	return nil
}

func retireBinding(b *sessionpkg.SessionBinding, at string) {
	b.State, b.NextAttemptAt, b.RetiredAt, b.RetiredReason = "revoked", "", at, "replaced"
	b.ConfigChange = nil
	if participantReplacement(b.Role) && b.Close != nil && b.SessionUID != "" && b.Archive == nil {
		b.Archive = &sessionpkg.BindingArchive{OperationID: "retired:" + b.ID, NextAttemptAt: at}
	}
}

func (s *Store) finishBoardTicket(ctx context.Context, tx *sql.Tx, ticket *ticketpkg.Ticket, status, eventID string) (string, error) {
	if !terminal(status) || boardStatusEventKind("ticket", ticket.Status, status) == "" {
		return "", model.Problem("conflict", "that board Ticket terminal transition is not available")
	}
	if err := checkBoardStatusSafety(ctx, tx, "ticket", ticket.ID, ticket.IssueID, ticket.CurrentSessionBindingID, ticket.Status, status); err != nil {
		return "", err
	}
	binding, err := s.ticket.Finish(ctx, tx, ticket, status, nil)
	if err != nil || binding == nil {
		return "", err
	}
	if !binding.PreparationStarted && binding.SessionUID == "" && binding.SessionID == "" {
		binding.Stop = nil
		return "", saveBindingBody(ctx, tx, *binding)
	}
	at := model.Now()
	binding.HandoffPending = true
	binding.Stop = &sessionpkg.StopRequest{Status: "requested", RequestedAt: at}
	binding.Archive = &sessionpkg.BindingArchive{
		OperationID: eventID, ExpectedRevision: ticket.Revision, NextAttemptAt: at, RequireStopped: true,
	}
	return binding.ID, saveBindingBody(ctx, tx, *binding)
}

func stopBoardIssue(ctx context.Context, tx *sql.Tx, bindingID, eventID string) (string, error) {
	if bindingID == "" {
		return "", nil
	}
	binding, err := readBindingByID(ctx, tx, bindingID)
	if err != nil {
		return "", err
	}
	prepared := binding.PreparationStarted || binding.SessionUID != "" || binding.SessionID != ""
	binding.State, binding.NextAttemptAt, binding.HandoffPending = "dormant", "", prepared
	binding.Stop = &sessionpkg.StopRequest{BoardEventID: eventID, Status: "requested", RequestedAt: model.Now()}
	if !prepared {
		binding.Stop.Status, binding.Stop.ObservationGap = "observed", stopQuiescent
		bindingID = ""
	}
	return bindingID, saveBinding(ctx, tx, binding)
}
