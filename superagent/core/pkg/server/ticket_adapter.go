package server

import (
	"context"
	"database/sql"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func internalEventFromDelivery(event delivery.Event) internalEvent {
	refs := make([]ticketpkg.EventReference, 0, len(event.Refs))
	for _, ref := range event.Refs {
		refs = append(refs, ticketpkg.EventReference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline})
	}
	return internalEvent{ID: event.ID, Kind: event.Kind, Sender: eventIdentity{Kind: event.Sender.Kind, IssueID: event.Sender.IssueID, TicketID: event.Sender.TicketID}, Recipient: eventIdentity{Kind: event.Recipient.Kind, IssueID: event.Recipient.IssueID, TicketID: event.Recipient.TicketID}, Content: event.Content, InternalInfo: event.InternalInfo, Refs: refs}
}

func ticketProfileFromCore(profile sessionpkg.ExecutionProfile) sessionpkg.ExecutionProfile {
	return profile
}

func coreProfileFromTicket(profile sessionpkg.ExecutionProfile) sessionpkg.ExecutionProfile {
	return profile
}

func coreBindingFromTicket(binding sessionpkg.SessionBinding) sessionpkg.SessionBinding {
	return binding
}

func ticketBindingFromCore(binding sessionpkg.SessionBinding) sessionpkg.SessionBinding {
	return binding
}

func (s *Store) currentBoundTicket(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (ticketpkg.Ticket, sessionpkg.SessionBinding, error) {
	t, binding, err := s.ticket.CurrentBound(ctx, tx, b)
	return t, binding, err
}

func (s *Store) ticketForBinding(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (ticketpkg.Ticket, error) {
	return s.ticket.TicketForBinding(ctx, tx, b)
}

func ticketEventCurrent(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, d internalEvent) (bool, error) {
	if b.Role != "ticket" {
		return false, nil
	}
	t, err := ticketpkg.ReadInIssue(ctx, tx, b.IssueID, b.OwnerID)
	if err != nil {
		if code := errorCode(err); code == "not_found" || code == "stale_binding" {
			return false, nil
		}
		return false, err
	}
	if b.State == "revoked" || t.CurrentSessionBindingID != b.ID || ticketpkg.Terminal(t.Status) {
		return false, nil
	}
	if d.Kind == ticketpkg.ReplyReminderKind {
		return t.Status == "active" && d.ID != "", nil
	}
	return d.Kind == ticketpkg.ContextSupplementKind || t.Status == "active", nil
}
