package core

import (
	"context"
	"database/sql"
	"strings"
)

type mutationRevision struct {
	OperationID      string `json:"operationId"`
	ExpectedRevision int    `json:"expectedRevision"`
}

type addMaterials struct {
	Add []Material `json:"add"`
}
type addPullRequests struct {
	Add []string `json:"add"`
}
type changeTransition struct {
	Action   string   `json:"action"`
	Reason   string   `json:"reason"`
	Evidence []string `json:"evidence,omitempty"`
}

type updateIssueArgs struct {
	mutationRevision
	Title        *string           `json:"title,omitempty"`
	Description  *string           `json:"description,omitempty"`
	Goal         *string           `json:"goal,omitempty"`
	PullRequests *addPullRequests  `json:"pullRequests,omitempty"`
	Transition   *changeTransition `json:"transition,omitempty"`
}

type editTicketFields struct {
	mutationRevision
	Title        *string          `json:"title,omitempty"`
	Materials    *addMaterials    `json:"materials,omitempty"`
	PullRequests *addPullRequests `json:"pullRequests,omitempty"`
}

type changeBlockers struct {
	Add             []BlockerInput      `json:"add,omitempty"`
	Resolve         []BlockerResolution `json:"resolve,omitempty"`
	UnblockedStatus string              `json:"unblockedStatus,omitempty"`
}

type sessionInput struct {
	Mode    string             `json:"mode"`
	Content *StructuredContent `json:"content,omitempty"`
}

type updateTicketArgs struct {
	editTicketFields
	TicketID     string            `json:"ticketId"`
	Goal         *string           `json:"goal,omitempty"`
	Blockers     *changeBlockers   `json:"blockers,omitempty"`
	SessionInput *sessionInput     `json:"sessionInput,omitempty"`
	Transition   *changeTransition `json:"transition,omitempty"`
}

func setMCPAction(ctx context.Context, t *changeTransition) {
	if u := mcpCallTelemetryFrom(ctx); u != nil {
		u.action = "edit"
		if t != nil {
			switch t.Action {
			case "complete", "cancel", "reopen":
				u.action = t.Action
			default:
				u.action = "_invalid"
			}
		}
	}
}

func validateTransition(t *changeTransition) error {
	if t == nil {
		return nil
	}
	if strings.TrimSpace(t.Reason) == "" {
		return problem("invalid_argument", "transition requires a reason")
	}
	switch t.Action {
	case "complete":
		if len(t.Evidence) == 0 {
			return problem("invalid_argument", "completion requires evidence references")
		}
	case "cancel", "reopen":
		if len(t.Evidence) != 0 {
			return problem("invalid_argument", "only completion accepts evidence references")
		}
	default:
		return problem("invalid_argument", "invalid transition action")
	}
	return nil
}

func validateMCPPRs(input *addPullRequests) ([]string, error) {
	if input == nil {
		return nil, nil
	}
	if len(input.Add) == 0 {
		return nil, problem("invalid_argument", "pullRequests.add requires at least one URL")
	}
	for _, raw := range input.Add {
		if !validTriggerThreadID(raw) {
			return nil, problem("invalid_argument", "PR URL must be a valid Thread ID")
		}
		if err := validatePullRequestURL(raw); err != nil {
			return nil, err
		}
	}
	return input.Add, nil
}

func (s *Store) updateMCPIssue(ctx context.Context, b SessionBinding, raw []byte) (any, error) {
	var r updateIssueArgs
	if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	setMCPAction(ctx, r.Transition)
	if err := validateTransition(r.Transition); err != nil {
		return nil, err
	}
	urls, err := validateMCPPRs(r.PullRequests)
	if err != nil {
		return nil, err
	}
	if r.Title == nil && r.Description == nil && r.Goal == nil && len(urls) == 0 && r.Transition == nil {
		return nil, problem("invalid_argument", "provide at least one Issue update")
	}
	var titleBindingID string
	result, err := s.commitWorkMutation(ctx, b, "update_issue", r.OperationID, true, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		issue, err := readIssue(ctx, tx, b.OwnerID)
		if err != nil {
			return nil, err
		}
		if err := checkRevision(issue.ID, r.ExpectedRevision, issue.Revision); err != nil {
			return nil, err
		}
		if terminal(issue.Status) && (r.Transition == nil || r.Transition.Action != "reopen") {
			return nil, problem("failed_precondition", "reopen a terminal Issue before editing")
		}
		before := creationDigest(issue)
		if r.Title != nil {
			if strings.TrimSpace(*r.Title) == "" {
				return nil, problem("invalid_argument", "title must not be blank")
			}
			if issue.Title != *r.Title {
				titleBindingID = issue.SessionBindingID
			}
			issue.Title = *r.Title
		}
		if r.Description != nil {
			issue.Description = *r.Description
		}
		if r.Goal != nil {
			if err := validateGoal(*r.Goal); err != nil {
				return nil, err
			}
			issue.Goal = *r.Goal
		}
		if err := addIssuePullRequests(ctx, tx, &issue, urls); err != nil {
			return nil, err
		}
		if r.Transition != nil {
			if err := saveIssue(ctx, tx, &issue); err != nil {
				return nil, err
			}
			t := r.Transition
			if t.Action == "complete" {
				return completeIssue(CompleteRequest{OperationID: r.OperationID, ExpectedRevision: r.ExpectedRevision, Reason: t.Reason, Evidence: t.Evidence})(ctx, tx, b)
			}
			return changeIssueLifecycle("issue_"+t.Action, LifecycleRequest{OperationID: r.OperationID, ExpectedRevision: r.ExpectedRevision, Reason: t.Reason})(ctx, tx, b)
		}
		if before == creationDigest(issue) {
			return issue, nil
		}
		issue.Revision++
		issue.UpdatedAt = now()
		if err := saveIssue(ctx, tx, &issue); err != nil {
			return nil, err
		}
		return issue, nil
	}, func() { s.queueEditedSessionTitle(ctx, titleBindingID) })
	if err == nil && r.Transition != nil {
		commitGate("lifecycle_after_commit")
	}
	return result, err
}

func (s *Store) updateMCPTicket(ctx context.Context, b SessionBinding, raw []byte) (any, error) {
	var r updateTicketArgs
	if b.Role == "ticket" {
		if err := decodeStrict(raw, &r.editTicketFields); err != nil {
			return nil, err
		}
	} else if err := decodeStrict(raw, &r); err != nil {
		return nil, err
	}
	setMCPAction(ctx, r.Transition)
	if err := validateTransition(r.Transition); err != nil {
		return nil, err
	}
	if r.Transition != nil && r.SessionInput != nil {
		return nil, problem("invalid_argument", "a Session input cannot accompany a lifecycle transition")
	}
	urls, err := validateMCPPRs(r.PullRequests)
	if err != nil {
		return nil, err
	}
	if r.Materials != nil && len(r.Materials.Add) == 0 {
		return nil, problem("invalid_argument", "materials.add requires at least one material")
	}
	if r.Title == nil && r.Goal == nil && r.Materials == nil && len(urls) == 0 && r.Blockers == nil && r.SessionInput == nil && r.Transition == nil {
		return nil, problem("invalid_argument", "provide at least one Ticket update")
	}
	var titleBindingID string
	result, err := s.commitWorkMutation(ctx, b, "update_ticket", r.OperationID, true, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		var ticket Ticket
		var issue Issue
		if b.Role == "ticket" {
			ticket, _, err = currentBoundTicket(ctx, tx, b)
			if err == nil && len(urls) > 0 {
				issue, err = readIssue(ctx, tx, ticket.IssueID)
			}
		} else {
			ticket, err = issueTicket(ctx, tx, b, r.TicketID)
			if err == nil {
				markMCPTicketTarget(ctx, ticket.ID)
				issue, err = currentIssue(ctx, tx, b)
			}
		}
		if err != nil {
			return nil, err
		}
		if err := checkRevision(ticket.ID, r.ExpectedRevision, ticket.Revision); err != nil {
			return nil, err
		}
		if terminal(ticket.Status) && (r.Transition == nil || r.Transition.Action != "reopen") {
			return nil, problem("failed_precondition", "reopen a terminal Ticket before editing")
		}
		before := creationDigest(ticket)
		if r.Title != nil {
			if strings.TrimSpace(*r.Title) == "" {
				return nil, problem("invalid_argument", "title must not be blank")
			}
			if ticket.Title != *r.Title {
				titleBindingID = ticket.CurrentSessionBindingID
			}
			ticket.Title = *r.Title
		}
		if r.Goal != nil {
			if err := validateGoal(*r.Goal); err != nil {
				return nil, err
			}
			if *r.Goal != ticket.Requirements {
				ticket.Requirements = *r.Goal
				ticket.RequirementsRevision++
			}
		}
		var materials []Material
		if r.Materials != nil {
			materials = r.Materials.Add
			if err := validateMaterials(ctx, tx, ticket.IssueID, materials); err != nil {
				return nil, err
			}
			appendMaterials(&ticket, materials)
		}
		beforeLinks := len(issue.PullRequests)
		if err := addIssuePullRequests(ctx, tx, &issue, urls); err != nil {
			return nil, err
		}
		if len(issue.PullRequests) != beforeLinks {
			issue.Revision++
			issue.UpdatedAt = now()
			if err := saveIssue(ctx, tx, &issue); err != nil {
				return nil, err
			}
		}
		var retired *SessionBinding
		if r.Blockers != nil {
			var err error
			retired, err = applyBlockerChanges(ctx, tx, b, &ticket, *r.Blockers)
			if err != nil {
				return nil, err
			}
			for _, resolved := range r.Blockers.Resolve {
				if resolved.MessageID != "" {
					materials = append(materials, Material{MessageID: resolved.MessageID})
				}
			}
		}
		if r.Transition != nil {
			if err := saveTicket(ctx, tx, &ticket); err != nil {
				return nil, err
			}
			t := r.Transition
			if t.Action == "complete" {
				return completeTicket(CompleteTicketRequest{OperationID: r.OperationID, ExpectedRevision: r.ExpectedRevision, Reason: t.Reason, Evidence: t.Evidence, TicketID: ticket.ID})(ctx, tx, b)
			}
			return changeTicketLifecycle("ticket_"+t.Action, TicketLifecycleRequest{OperationID: r.OperationID, ExpectedRevision: r.ExpectedRevision, Reason: t.Reason, TicketID: ticket.ID})(ctx, tx, b)
		}
		if before == creationDigest(ticket) && r.SessionInput == nil {
			return WorkReceipt{Ticket: ticket}, nil
		}
		ticket.Revision++
		ticket.UpdatedAt = now()
		if r.SessionInput == nil {
			if err := saveTicket(ctx, tx, &ticket); err != nil {
				return nil, err
			}
			return WorkReceipt{Ticket: ticket, SessionBinding: retired}, nil
		}
		input := r.SessionInput
		if input.Content != nil {
			if err := input.Content.normalize(); err != nil {
				return nil, err
			}
		}
		kind := ticketSessionUpdateKind
		switch input.Mode {
		case "continue":
		case contextSupplement:
			kind = contextSupplement
			if input.Content == nil && len(materials) == 0 && r.Goal == nil {
				return nil, problem("invalid_argument", "context supplement requires content, materials or a goal update")
			}
		default:
			return nil, problem("invalid_argument", "sessionInput.mode must be continue or context_supplement")
		}
		prefix := "evt"
		if r.Goal != nil && kind == ticketSessionUpdateKind {
			prefix = "goal-update"
		}
		id := newID(prefix)
		if r.Goal != nil {
			ticket.LatestRequirementsEventID = id
		}
		if err := saveTicket(ctx, tx, &ticket); err != nil {
			return nil, err
		}
		if r.Goal != nil {
			commitGate("requirements_before_notification")
		}
		return notifyTicketSession(ctx, tx, ticket, id, kind, input.Content, materials)
	}, func() { s.queueEditedSessionTitle(ctx, titleBindingID) })
	if err == nil {
		if r.Transition != nil {
			commitGate("lifecycle_after_commit")
		}
		if r.Goal != nil && r.SessionInput != nil {
			commitGate("requirements_after_commit")
		}
	}
	return result, err
}
