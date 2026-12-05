package exporter

import (
	"context"
	"errors"
)

const (
	CardWrite   = "card"
	ReportWrite = "report"

	IntentPrepared      = "prepared"
	IntentResultUnknown = "result_unknown"
	IntentAcknowledged  = "acknowledged"
)

// WriteIntent is scoped to one candidate and, for a report, to the current
// binding in Core meta. The create attempt identifies one card write, not a
// Core instance or a Multica card. An empty attempt can be read from v1 state.
type WriteIntent struct {
	Kind          string
	Phase         string
	ReportID      string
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
UPDATE candidate SET intent_kind = ?, intent_phase = ?, report_id = ?, create_attempt = ?
WHERE kind = ? AND source_id = ? AND claim = ? AND claim <> ''
  AND intent_kind = ? AND intent_phase = ? AND report_id = ? AND create_attempt = ?`,
		next.Kind, next.Phase, next.ReportID, next.CreateAttempt, claim.Kind, claim.ID, claim.token,
		current.Kind, current.Phase, current.ReportID, current.CreateAttempt)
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
	return (i.Kind == CardWrite && i.ReportID == "" && i.CreateAttempt != "") ||
		(i.Kind == ReportWrite && i.CreateAttempt == "" && candidateKind == TicketCandidate && i.ReportID != "")
}

func intentTransition(current, next WriteIntent) bool {
	if next == (WriteIntent{}) || next == current {
		return true
	}
	if current == (WriteIntent{}) {
		return next.Phase == IntentPrepared
	}
	if current.Kind != next.Kind || current.ReportID != next.ReportID || current.CreateAttempt != next.CreateAttempt {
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
