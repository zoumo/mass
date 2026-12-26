package issue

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
	refs    []delivery.Reference
}

func decodeIssueChange(tool string, raw []byte) (issueChange, error) {
	var change issueChange
	switch tool {
	case "retitle_issue":
		var request struct {
			mutationRevision
			Title string `json:"title"`
		}
		if err := decodeStrict(raw, &request); err != nil {
			return change, err
		}
		if err := model.ValidateContentString(request.Title, "title"); err != nil {
			return change, err
		}
		data, err := json.Marshal(struct {
			Text string `json:"text"`
		}{Text: request.Title})
		if err != nil {
			return change, err
		}
		change.mutationRevision, change.kind, change.title = request.mutationRevision, "issue_retitled", request.Title
		change.content = &model.StructuredContent{Type: "markdown", Data: data}
	case "update_issue_summary":
		var request struct {
			mutationRevision
			Summary json.RawMessage `json:"summary"`
		}
		if err := decodeStrict(raw, &request); err != nil {
			return change, err
		}
		if len(request.Summary) == 0 {
			return change, model.Problem("invalid_argument", "summary is required; pass null to clear it")
		}
		change.mutationRevision, change.kind = request.mutationRevision, "issue_summary_updated"
		if err := decodeStrict(request.Summary, &change.content); err != nil {
			return change, err
		}
	case "update_issue_block":
		var request struct {
			mutationRevision
			Reason json.RawMessage `json:"reason"`
		}
		if err := decodeStrict(raw, &request); err != nil {
			return change, err
		}
		if len(request.Reason) == 0 {
			return change, model.Problem("invalid_argument", "reason is required; pass null to clear it")
		}
		change.mutationRevision, change.kind = request.mutationRevision, "issue_blocked"
		if err := decodeStrict(request.Reason, &change.content); err != nil {
			return change, err
		}
		if change.content == nil {
			change.kind = "issue_unblocked"
		}
	case "complete_issue":
		var request struct {
			mutationRevision
			Content model.StructuredContent `json:"content"`
			Refs    []EventReference        `json:"refs"`
		}
		if err := decodeStrict(raw, &request); err != nil {
			return change, err
		}
		if len(request.Refs) == 0 {
			return change, model.Problem("invalid_argument", "completion requires evidence references")
		}
		change.mutationRevision, change.kind, change.content = request.mutationRevision, "issue_completed", &request.Content
		change.refs = make([]delivery.Reference, 0, len(request.Refs))
		for _, ref := range request.Refs {
			change.refs = append(change.refs, delivery.Reference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline})
		}
	case "cancel_issue":
		var request struct {
			mutationRevision
			Content model.StructuredContent `json:"content"`
		}
		if err := decodeStrict(raw, &request); err != nil {
			return change, err
		}
		change.mutationRevision, change.kind, change.content = request.mutationRevision, "issue_canceled", &request.Content
	case "reopen_issue":
		change.kind = "issue_reopened"
		if err := decodeStrict(raw, &change.mutationRevision); err != nil {
			return change, err
		}
	default:
		return change, model.Problem("forbidden", "unknown Issue operation")
	}
	if change.content != nil {
		if err := change.content.Normalize(); err != nil {
			return change, err
		}
	}
	return change, nil
}

func ValidateMutation(tool string, raw []byte) error {
	_, err := decodeIssueChange(tool, raw)
	return err
}

type issueDecision struct {
	Digest string `json:"digest"`
	Result Issue  `json:"result"`
}

// Mutate applies one Issue lifecycle decision with idempotent operation
// receipts, revision fencing, evidence checks, and archive scheduling.
func (s *Service) Mutate(ctx context.Context, b Binding, tool string, raw []byte) (any, error) {
	if b.Role != "issue" {
		return nil, model.Problem("forbidden", "only Issue may change its own state")
	}
	change, err := decodeIssueChange(tool, raw)
	if err != nil {
		return nil, err
	}
	var titleBindingID string
	result, err := s.commit(ctx, b, "issue.update", change.OperationID, func(ctx context.Context, tx *sql.Tx, b Binding) (any, error) {
		eventID := model.CreationKey("evt", b.ID, change.OperationID)
		event := delivery.Event{
			ID: eventID, Kind: change.kind,
			Sender: participant("issue", b.OwnerID), Recipient: participant("issue", b.OwnerID),
			Content: change.content, Refs: change.refs,
		}
		digest := model.CreationDigest(struct {
			Event    delivery.Event
			Revision int
		}{event, change.ExpectedRevision})
		var prior issueDecision
		err := readJSON(ctx, tx, "SELECT internal_info FROM internal_events WHERE event_id=?", &prior, eventID)
		if err == nil && prior.Digest == digest {
			return prior.Result, nil
		}
		if err == nil {
			return nil, model.Problem("conflict", "operationId already used for another Issue decision")
		}
		if errorCode(err) != "not_found" {
			return nil, err
		}
		value, err := Read(ctx, tx, b.OwnerID)
		if err != nil {
			return nil, err
		}
		if value.SessionBindingID != b.ID {
			return nil, model.Problem("stale_binding", "Issue binding changed")
		}
		if err := checkRevision(value.ID, change.ExpectedRevision, value.Revision); err != nil {
			return nil, err
		}
		if isTerminal(value.Status) != (tool == "reopen_issue") {
			return nil, model.Problem("failed_precondition", "only terminal Issues may be reopened; reopen before editing")
		}
		if err := s.applyChange(ctx, tx, b, &value, change); err != nil {
			return nil, err
		}
		value.Revision++
		if err := Save(ctx, tx, &value); err != nil {
			return nil, err
		}
		if len(value.PullRequests) > 0 {
			var snapshot Issue
			if err := readJSON(ctx, tx, "SELECT "+WithSubscriptionsProjection+" FROM work_items WHERE type='issue' AND id=?", &snapshot, value.ID); err != nil {
				return nil, err
			}
			value = snapshot
		}
		event.InternalInfo, err = json.Marshal(issueDecision{Digest: digest, Result: value})
		if err != nil {
			return nil, storageError()
		}
		if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
			return nil, err
		}
		switch tool {
		case "complete_issue":
			if err := ScheduleArchives(ctx, tx, value, event.ID); err != nil {
				return nil, err
			}
		case "reopen_issue":
			if err := CancelArchive(ctx, tx, b.ID); err != nil {
				return nil, err
			}
		case "retitle_issue":
			titleBindingID = b.ID
		}
		return value, nil
	}, func() {
		if s.queueSessionTitle != nil {
			s.queueSessionTitle(ctx, titleBindingID)
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) applyChange(ctx context.Context, tx *sql.Tx, b Binding, value *Issue, change issueChange) error {
	switch change.kind {
	case "issue_retitled":
		value.Title = change.title
	case "issue_summary_updated":
		value.Summary = change.content
	case "issue_blocked":
		value.Status, value.StatusContent = "blocked", change.content
	case "issue_unblocked", "issue_reopened":
		value.Status, value.StatusContent = "active", nil
	case "issue_completed":
		for _, ref := range change.refs {
			if err := checkIssueEvidence(ctx, tx, value.ID, ref); err != nil {
				return err
			}
		}
		if s.finishIssueTickets == nil {
			return model.Problem("unavailable", "Issue ticket lifecycle is not configured")
		}
		if err := s.finishIssueTickets(ctx, tx, value.ID, "completed", change.content, change.refs); err != nil {
			return err
		}
		value.Status, value.StatusContent = "completed", change.content
	case "issue_canceled":
		if s.cancelIssueWork == nil {
			return model.Problem("unavailable", "Issue Session lifecycle is not configured")
		}
		if err := s.cancelIssueWork(ctx, tx, b, change.content); err != nil {
			return err
		}
		value.Status, value.StatusContent = "canceled", change.content
	}
	return nil
}

func checkIssueEvidence(ctx context.Context, tx *sql.Tx, issueID string, ref delivery.Reference) error {
	switch ref.Kind {
	case "internal_event":
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM internal_events WHERE event_id=?)", ref.ID).Scan(&exists); err != nil {
			return storageError()
		}
		if !exists {
			return model.Problem("not_found", "internal event not found")
		}
		return nil
	case delivery.MessageRefKind:
		var found int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM issue_message_history WHERE message_id=? AND issue_id=?", ref.ID, issueID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return model.Problem("not_found", "evidence is unavailable to this Issue")
		}
		if err != nil {
			return storageError()
		}
		return nil
	default:
		return model.Problem("invalid_argument", "unsupported Issue evidence kind")
	}
}

func CheckEvidence(ctx context.Context, tx *sql.Tx, issueID string, ref EventReference) error {
	return checkIssueEvidence(ctx, tx, issueID, delivery.Reference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline})
}

func errorCode(err error) string {
	if value, ok := errors.AsType[*model.Error](err); ok {
		return value.Code
	}
	return ""
}
