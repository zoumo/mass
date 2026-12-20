package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type mutationRevision struct {
	OperationID      string `json:"operationId"`
	ExpectedRevision int    `json:"expectedRevision"`
}

type issueChange struct {
	mutationRevision
	kind    string
	title   string
	content *model.StructuredContent
	refs    []EventReference
}

func decodeIssueChange(tool string, raw []byte) (issueChange, error) {
	var change issueChange
	switch tool {
	case "retitle_issue":
		var r struct {
			mutationRevision
			Title string `json:"title"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return change, err
		}
		if err := model.ValidateContentString(r.Title, "title"); err != nil {
			return change, err
		}
		change.mutationRevision, change.kind, change.title = r.mutationRevision, "issue_retitled", r.Title
		data, err := json.Marshal(struct {
			Text string `json:"text"`
		}{Text: r.Title})
		if err != nil {
			return change, err
		}
		change.content = &model.StructuredContent{Type: "markdown", Data: data}
	case "update_issue_summary":
		var r struct {
			mutationRevision
			Summary json.RawMessage `json:"summary"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return change, err
		}
		change.mutationRevision, change.kind = r.mutationRevision, "issue_summary_updated"
		if len(r.Summary) == 0 {
			return change, model.Problem("invalid_argument", "summary is required; pass null to clear it")
		}
		if err := decodeStrict(r.Summary, &change.content); err != nil {
			return change, err
		}
	case "update_issue_block":
		var r struct {
			mutationRevision
			Reason json.RawMessage `json:"reason"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return change, err
		}
		if len(r.Reason) == 0 {
			return change, model.Problem("invalid_argument", "reason is required; pass null to clear it")
		}
		if err := decodeStrict(r.Reason, &change.content); err != nil {
			return change, err
		}
		change.mutationRevision, change.kind = r.mutationRevision, "issue_blocked"
		if change.content == nil {
			change.kind = "issue_unblocked"
		}
	case "complete_issue":
		var r struct {
			mutationRevision
			Content model.StructuredContent `json:"content"`
			Refs    []struct {
				Kind string `json:"kind"`
				ID   string `json:"id"`
			} `json:"refs"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return change, err
		}
		change.mutationRevision, change.kind, change.content = r.mutationRevision, "issue_completed", &r.Content
		if len(r.Refs) == 0 {
			return change, model.Problem("invalid_argument", "completion requires evidence references")
		}
		for _, ref := range r.Refs {
			change.refs = append(change.refs, EventReference{Kind: ref.Kind, ID: ref.ID})
		}
	case "cancel_issue":
		var r struct {
			mutationRevision
			Content model.StructuredContent `json:"content"`
		}
		if err := decodeStrict(raw, &r); err != nil {
			return change, err
		}
		change.mutationRevision, change.kind, change.content = r.mutationRevision, "issue_canceled", &r.Content
	case "reopen_issue":
		change.kind = "issue_reopened"
		if err := decodeStrict(raw, &change.mutationRevision); err != nil {
			return change, err
		}
	default:
		return change, model.Problem("forbidden", "unknown Issue operation")
	}
	if change.content != nil {
		return change, change.content.Normalize()
	}
	return change, nil
}

type issueDecision struct {
	Digest string `json:"digest"`
	Result Issue  `json:"result"`
}

func (s *Store) mutateIssue(ctx context.Context, b SessionBinding, tool string, raw []byte) (any, error) {
	if b.Role != "issue" {
		return nil, model.Problem("forbidden", "only Issue may change its own state")
	}
	change, err := decodeIssueChange(tool, raw)
	if err != nil {
		return nil, err
	}
	var titleBindingID string
	return s.commitWorkMutation(ctx, b, tool, change.OperationID, true, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		owner := eventIdentity{Kind: "issue", IssueID: b.OwnerID}
		event := internalEvent{ID: model.CreationKey("evt", b.ID, change.OperationID), Sender: owner, Recipient: owner, Kind: change.kind, Content: change.content, Refs: change.refs}
		digest := model.CreationDigest(struct {
			Event    internalEvent
			Revision int
		}{event, change.ExpectedRevision})
		var prior issueDecision
		err := readJSON(ctx, tx, "SELECT internal_info FROM internal_events WHERE event_id=?", &prior, event.ID)
		if err == nil && prior.Digest == digest {
			return prior.Result, nil
		}
		if err == nil {
			return nil, model.Problem("conflict", "operationId already used for another Issue decision")
		}
		if errorCode(err) != "not_found" {
			return nil, err
		}
		issue, err := readIssue(ctx, tx, b.OwnerID)
		if err != nil {
			return nil, err
		}
		if issue.SessionBindingID != b.ID {
			return nil, model.Problem("stale_binding", "Issue binding changed")
		}
		if err := checkRevision(issue.ID, change.ExpectedRevision, issue.Revision); err != nil {
			return nil, err
		}
		if terminal(issue.Status) != (tool == "reopen_issue") {
			return nil, model.Problem("failed_precondition", "only terminal Issues may be reopened; reopen before editing")
		}
		if err := change.apply(ctx, tx, b, &issue); err != nil {
			return nil, err
		}
		issue.Revision++
		if err := saveIssue(ctx, tx, &issue); err != nil {
			return nil, err
		}
		if len(issue.PullRequests) > 0 {
			// The receipt keeps the subscriptions at decision time on replay.
			var snapshot Issue
			if err := readJSON(ctx, tx, "SELECT "+issueWithSubscriptions+" FROM issues WHERE id=?", &snapshot, issue.ID); err != nil {
				return nil, err
			}
			issue = snapshot
		}
		event.InternalInfo, err = json.Marshal(issueDecision{Digest: digest, Result: issue})
		if err != nil {
			return nil, err
		}
		if err := enqueueInternalEvent(ctx, tx, event); err != nil {
			return nil, err
		}
		switch tool {
		case "complete_issue":
			if err := scheduleIssueArchives(ctx, tx, issue, event.ID); err != nil {
				return nil, err
			}
		case "reopen_issue":
			if err := cancelArchive(ctx, tx, b.ID); err != nil {
				return nil, err
			}
		case "retitle_issue":
			titleBindingID = b.ID
		}
		return issue, nil
	}, func() { s.queueEditedSessionTitle(ctx, titleBindingID) })
}

func (change issueChange) apply(ctx context.Context, tx *sql.Tx, b SessionBinding, issue *Issue) error {
	switch change.kind {
	case "issue_retitled":
		issue.Title = change.title
	case "issue_summary_updated":
		issue.Summary = change.content
	case "issue_blocked":
		issue.Status, issue.StatusContent = "blocked", change.content
	case "issue_unblocked", "issue_reopened":
		issue.Status, issue.StatusContent = "active", nil
	case "issue_completed":
		for _, ref := range change.refs {
			if err := checkIssueEvidence(ctx, tx, issue.ID, ref); err != nil {
				return err
			}
		}
		if err := finishIssueTickets(ctx, tx, issue.ID, "completed", change.content, change.refs); err != nil {
			return err
		}
		issue.Status, issue.StatusContent = "completed", change.content
	case "issue_canceled":
		if err := cancelIssueWork(ctx, tx, b, change.content); err != nil {
			return err
		}
		issue.Status, issue.StatusContent = "canceled", change.content
	}
	return nil
}

func checkIssueEvidence(ctx context.Context, tx *sql.Tx, issueID string, ref EventReference) error {
	if ref.Kind == "internal_event" {
		return checkInternalEventRef(ctx, tx, ref.ID)
	}
	if ref.Kind != delivery.MessageRefKind {
		return model.Problem("invalid_argument", "unsupported Issue evidence kind")
	}
	var found int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM issue_message_history WHERE message_id=? AND issue_id=?", ref.ID, issueID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Problem("not_found", "evidence is unavailable to this Issue")
	}
	if err != nil {
		return storageError()
	}
	return nil
}
