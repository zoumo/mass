package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
)

type BlockerInput struct {
	Kind               string `json:"kind"`
	Reason             string `json:"reason"`
	DependencyTicketID string `json:"dependencyTicketId,omitempty"`
}

type Blocker struct {
	ID string `json:"id"`
	BlockerInput
	Resolution *BlockerResolutionRecord `json:"resolution,omitempty"`
}

type BlockerResolution struct {
	BlockerID string `json:"blockerId"`
	Reason    string `json:"reason"`
	MessageID string `json:"messageId,omitempty"`
}

type BlockerResolutionRecord struct {
	BlockerResolution
	At string `json:"at"`
}
type UpdateBlockersRequest struct {
	OperationID         string              `json:"operationId"`
	TicketID            string              `json:"ticketId"`
	ExpectedRevision    int                 `json:"expectedRevision"`
	Add                 []BlockerInput      `json:"add,omitempty"`
	Resolve             []BlockerResolution `json:"resolve,omitempty"`
	NotifyTicketSession bool                `json:"notifyTicketSession,omitempty"`
	UnblockedStatus     string              `json:"unblockedStatus,omitempty"`
}

func updateBlockers(r UpdateBlockersRequest) workMutation {
	return func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		ticket, err := editableTicket(ctx, tx, b, r.TicketID, r.ExpectedRevision)
		if err != nil {
			return nil, err
		}
		retired, err := applyBlockerChanges(ctx, tx, b, &ticket, changeBlockers{Add: r.Add, Resolve: r.Resolve, UnblockedStatus: r.UnblockedStatus})
		if err != nil {
			return nil, err
		}
		ticket.Revision++
		ticket.UpdatedAt = now()
		if err := saveTicket(ctx, tx, &ticket); err != nil {
			return nil, err
		}
		if r.NotifyTicketSession {
			var materials []Material
			for _, item := range r.Resolve {
				if item.MessageID != "" {
					materials = append(materials, Material{MessageID: item.MessageID})
				}
			}
			return notifyTicketSession(ctx, tx, ticket, newID("evt"), ticketSessionUpdateKind, nil, materials)
		}
		return WorkReceipt{Ticket: ticket, SessionBinding: retired}, nil
	}
}

func applyBlockerChanges(ctx context.Context, tx *sql.Tx, b SessionBinding, ticket *Ticket, changes changeBlockers) (*SessionBinding, error) {
	if len(changes.Add) == 0 && len(changes.Resolve) == 0 {
		return nil, problem("invalid_argument", "supply blockers to add or resolve")
	}
	if err := resolveBlockers(ctx, tx, ticket, changes.Resolve); err != nil {
		return nil, err
	}
	for _, input := range changes.Add {
		if err := validateBlocker(ctx, tx, b, ticket.ID, input); err != nil {
			return nil, err
		}
		// Resolved blockers retain their numbers and count toward the next one.
		number := len(ticket.Blockers) + len(ticket.ResolvedBlockers) + 1
		id := ticket.ID + "-b" + strconv.Itoa(number)
		ticket.Blockers = append(ticket.Blockers, Blocker{ID: id, BlockerInput: input})
	}
	if len(ticket.Blockers) == 0 {
		if changes.UnblockedStatus != "pending" && changes.UnblockedStatus != "active" {
			return nil, problem("invalid_argument", "resolving the last blocker requires unblockedStatus pending or active")
		}
		ticket.Status = changes.UnblockedStatus
	} else {
		if changes.UnblockedStatus != "" {
			return nil, problem("invalid_argument", "unblockedStatus is only available when resolving the last blocker")
		}
		ticket.Status = "blocked"
		for _, input := range changes.Add {
			if err := recordTicketEvent(ctx, tx, *ticket, "ticket_blocked", input.Reason); err != nil {
				return nil, err
			}
		}
	}
	if changes.UnblockedStatus == "active" && ticket.CurrentSessionBindingID == "" {
		return nil, problem("failed_precondition", "active requires a current SessionBinding")
	}
	var retired *SessionBinding
	if changes.UnblockedStatus == "pending" && ticket.CurrentSessionBindingID != "" {
		x, err := retireTicketBinding(ctx, tx, *ticket, now(), false)
		if err != nil {
			return nil, err
		}
		retired, ticket.CurrentSessionBindingID = &x, ""
	}
	return retired, nil
}

// resolveBlockers only resolves blockers currently open on this Ticket. A
// caller may quote an associated Message as a resolution basis and material.
func resolveBlockers(ctx context.Context, tx *sql.Tx, ticket *Ticket, resolutions []BlockerResolution) error {
	if len(resolutions) == 0 {
		return nil
	}
	matches := make(map[string]BlockerResolution, len(resolutions))
	for _, item := range resolutions {
		if _, duplicate := matches[item.BlockerID]; duplicate || item.BlockerID == "" || strings.TrimSpace(item.Reason) == "" {
			return problem("invalid_argument", "resolve requires distinct blocker IDs and a reason for each")
		}
		matches[item.BlockerID] = item
	}
	var remaining []Blocker
	for _, blocker := range ticket.Blockers {
		item, matched := matches[blocker.ID]
		if !matched {
			remaining = append(remaining, blocker)
			continue
		}
		if item.MessageID != "" {
			materials := []Material{{MessageID: item.MessageID}}
			if err := validateMaterials(ctx, tx, ticket.IssueID, materials); err != nil {
				return err
			}
			if err := checkQuotedBlocker(ctx, tx, item.MessageID, ticket.ID, item.BlockerID); err != nil {
				return err
			}
			appendMaterials(ticket, materials)
		}
		blocker.Resolution = &BlockerResolutionRecord{BlockerResolution: item, At: now()}
		ticket.ResolvedBlockers = append(ticket.ResolvedBlockers, blocker)
		delete(matches, blocker.ID)
	}
	if len(matches) != 0 {
		return problem("not_found", "open blocker not found on this Ticket")
	}
	ticket.Blockers = remaining
	return nil
}

func validateBlocker(ctx context.Context, tx *sql.Tx, b SessionBinding, ticketID string, input BlockerInput) error {
	if strings.TrimSpace(input.Reason) == "" {
		return problem("invalid_argument", "blocker reason must not be blank")
	}
	switch input.Kind {
	case "human":
		if input.DependencyTicketID != "" {
			return problem("invalid_argument", "a human blocker cannot have a dependencyTicketId")
		}
		return nil
	case "dependency":
		if input.DependencyTicketID == ticketID {
			return problem("invalid_argument", "Ticket cannot depend on itself")
		}
	default:
		return problem("invalid_argument", "blocker kind must be human or dependency")
	}
	if _, err := issueTicket(ctx, tx, b, input.DependencyTicketID); err != nil {
		return err
	}
	// The mutation changes only edges leaving ticketID. A path back to ticketID
	// from any added target closes a cycle independently of those outgoing edges.
	var cycle bool
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE reachable(id) AS (
 SELECT ?1
 UNION
 SELECT json_extract(blocker.value,'$.dependencyTicketId')
 FROM reachable JOIN tickets ON tickets.id=reachable.id, json_each(tickets.body,'$.blockers') blocker
 WHERE tickets.issue_id=?2 AND reachable.id<>?3 AND json_extract(blocker.value,'$.kind')='dependency'
) SELECT EXISTS (SELECT 1 FROM reachable WHERE id=?3)`, input.DependencyTicketID, b.OwnerID, ticketID).Scan(&cycle)
	if err != nil {
		return storageError()
	}
	if cycle {
		return problem("conflict", "Ticket dependency would create a cycle")
	}
	return nil
}

// saveTicketLifecycleTransition stores a completion, cancellation or reopening
// and the corresponding dependency fact in the caller's work transaction.
// It never changes dependent Tickets or grants execution authority.
func saveTicketLifecycleTransition(ctx context.Context, tx *sql.Tx, ticket *Ticket, previousStatus string) error {
	if err := saveTicket(ctx, tx, ticket); err != nil {
		return err
	}
	if previousStatus == ticket.Status || (!terminal(ticket.Status) && !terminal(previousStatus)) {
		return nil
	}
	kind := "ticket_reopened"
	reason := ""
	switch ticket.Status {
	case "completed":
		kind = "ticket_completed"
		reason = ticket.Completion.Reason
	case "canceled":
		kind = "ticket_canceled"
		reason = ticket.Cancellation.Reason
	default:
		reason = ticket.Reopening.Reason
	}
	if err := recordTicketEvent(ctx, tx, *ticket, kind, reason); err != nil {
		return err
	}
	if err := ticketLifecycle.save(ctx, tx, ticket.ID+"/"+ticket.UpdatedAt, ticket.Revision); err != nil {
		return err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT json_group_array(id) FROM (
 SELECT id FROM tickets WHERE issue_id=? AND EXISTS (
  SELECT 1 FROM json_each(tickets.body,'$.blockers') blocker
  WHERE json_extract(blocker.value,'$.kind')='dependency' AND json_extract(blocker.value,'$.dependencyTicketId')=?
 ) ORDER BY seq
)`, ticket.IssueID, ticket.ID).Scan(&raw); err != nil {
		return storageError()
	}
	if raw == "[]" {
		return nil
	}
	payload, err := json.Marshal(struct {
		Type               string          `json:"type"`
		IssueID            string          `json:"issueId"`
		DependencyTicketID string          `json:"dependencyTicketId"`
		PreviousStatus     string          `json:"previousStatus"`
		Status             string          `json:"status"`
		DependentTicketIDs json.RawMessage `json:"dependentTicketIds"`
	}{"ticket.dependency_changed", ticket.IssueID, ticket.ID, previousStatus, ticket.Status, json.RawMessage(raw)})
	if err != nil {
		return err
	}
	if err := enqueueInternalEvent(ctx, tx, internalEvent{
		ID: newID("evt"), Kind: contextSupplement,
		Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "issue", IssueID: ticket.IssueID},
		InternalInfo: payload, Refs: []eventReference{{Kind: "ticket", ID: ticket.ID}},
	}); err != nil {
		return err
	}
	commitGate("dependency_before_commit")
	return nil
}
