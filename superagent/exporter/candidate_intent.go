package exporter

import (
	"context"
	"errors"
)

const (
	CardWrite  = "card"
	ReplyWrite = "reply"

	IntentPrepared      = "prepared"
	IntentResultUnknown = "result_unknown"
	IntentAcknowledged  = "acknowledged"
)

// WriteIntent is scoped to one candidate and, for a reply, to the current
// binding in Core meta. The create attempt identifies one card write, not a
// Core instance or a Multica card.
type WriteIntent struct {
	Kind          string
	Phase         string
	ReplyID       string
	CreateAttempt string
}

// SetIntent compares the claim's current intent and persists the next phase.
// Commit ResultUnknown before calling Multica. An acknowledged result also
// needs marker recovery after a restart if Core meta lacks the result.
// Clear with the zero value after the outcome is resolved. Returning from
// ResultUnknown to Prepared requires proof that the remote write had no effect.
func (q *CandidateQueue) SetIntent(ctx context.Context, claim *CandidateClaim, next WriteIntent) error {
	if claim == nil {
		return ErrCandidateClaimLost
	}
	current := claim.Intent
	if !next.validFor(claim.Kind) || !intentTransition(current, next) {
		return errors.New("invalid candidate intent transition")
	}
	result, err := q.db.ExecContext(ctx, `
UPDATE candidate SET intent_kind = ?, intent_phase = ?, reply_id = ?, create_attempt = ?
WHERE kind = ? AND source_id = ? AND claim = ? AND claim <> ''
  AND intent_kind = ? AND intent_phase = ? AND reply_id = ? AND create_attempt = ?`,
		next.Kind, next.Phase, next.ReplyID, next.CreateAttempt, claim.Kind, claim.ID, claim.token,
		current.Kind, current.Phase, current.ReplyID, current.CreateAttempt)
	if err := requireCandidateClaim(result, err); err != nil {
		return err
	}
	claim.Intent = next
	return nil
}

func (i WriteIntent) validFor(candidateKind string) bool {
	if i == (WriteIntent{}) {
		return true
	}
	if i.Phase != IntentPrepared && i.Phase != IntentResultUnknown && i.Phase != IntentAcknowledged {
		return false
	}
	return (i.Kind == CardWrite && i.ReplyID == "" && i.CreateAttempt != "") ||
		(i.Kind == ReplyWrite && i.CreateAttempt == "" && candidateKind == TicketCandidate && i.ReplyID != "")
}

func intentTransition(current, next WriteIntent) bool {
	if next == (WriteIntent{}) || next == current {
		return true
	}
	if current == (WriteIntent{}) {
		return next.Phase == IntentPrepared
	}
	if current.Kind != next.Kind || current.ReplyID != next.ReplyID || current.CreateAttempt != next.CreateAttempt {
		return false
	}
	switch current.Phase {
	case IntentPrepared:
		return next.Phase == IntentResultUnknown
	case IntentResultUnknown:
		return next.Phase == IntentPrepared || next.Phase == IntentAcknowledged
	default:
		return false
	}
}
