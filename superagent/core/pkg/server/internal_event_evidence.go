package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

// The attempt belongs to the actual Session, independent of the logical
// participant. Store a digest, not another copy of the Session input.
type eventAttempt struct {
	ID                string `json:"id"`
	PromptID          string `json:"promptId,omitempty"`
	BindingID         string `json:"bindingId"`
	BindingGeneration int    `json:"bindingGeneration,omitempty"`
	StartEventID      string `json:"startEventId,omitempty"`
	SessionID         string `json:"sessionId"`
	SessionUID        string `json:"sessionUid"`
	Method            string `json:"method"`
	InputHash         string `json:"inputHash"`
	StartedAt         string `json:"startedAt"`
	DeferredBy        string `json:"deferredBy,omitempty"`
	RetryApproved     bool   `json:"retryApproved,omitempty"`
	ResumeInput       bool   `json:"resumeInput,omitempty"`
	Outcome           string `json:"outcome,omitempty"`
	ErrorReason       string `json:"errorReason,omitempty"`
	ObservationGap    string `json:"observationGap,omitempty"`
	ConfirmedBy       string `json:"confirmedBy,omitempty"`
}

func (a eventAttempt) belongsTo(b sessionpkg.SessionBinding) bool {
	return a.BindingID == b.ID && a.SessionID == b.SessionID && a.SessionUID == b.SessionUID &&
		(a.BindingGeneration == 0 || a.BindingGeneration == b.Generation)
}

func (a eventAttempt) approvedRetry(b sessionpkg.SessionBinding) bool {
	return a.RetryApproved && a.DeferredBy == "" && a.BindingGeneration > 0 &&
		a.belongsTo(b) && a.StartEventID == b.StartEventID
}

func (a eventAttempt) approvedContextRetry(b sessionpkg.SessionBinding, item internalEvent) bool {
	return item.Kind == contextSupplement && a.approvedRetry(b)
}

func (a eventAttempt) recoverablePrompt(b sessionpkg.SessionBinding) string {
	if a.Method != "start_or_steer" || a.RetryApproved || a.DeferredBy != "" || a.InputHash == "" ||
		a.ErrorReason == "prompt_acceptance_unconfirmed" || a.ErrorReason == promptSendUnconfirmed ||
		a.BindingGeneration <= 0 || !a.belongsTo(b) || a.StartEventID != b.StartEventID {
		return ""
	}
	if a.PromptID != "" {
		if runtime.ValidInputID(a.PromptID) {
			return a.PromptID
		}
		return ""
	}
	if runtime.ValidInputID(a.ID) {
		return a.ID
	}
	return ""
}

func settleParticipantEvents(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='sent',sent_at=coalesce(sent_at,?3)
 WHERE receiver_kind=?1 AND receiver_id=?2 AND delivery_status IN ('pending','dispatching')
 AND EXISTS (SELECT 1 FROM json_each(attempts)
 WHERE (value->>'$.outcome'='delivered' OR value->>'$.confirmedBy' IN ('history','input_evidence'))
 AND (value->>'$.bindingGeneration' IS NULL OR (
  value->>'$.bindingId'=?4 AND value->>'$.bindingGeneration'=?5
  AND coalesce(value->>'$.startEventId','')=?6 AND value->>'$.sessionId'=?7 AND value->>'$.sessionUid'=?8
 )))`, b.Role, b.EventRecipientID(), model.Now(), b.ID, b.Generation, b.StartEventID, b.SessionID, b.SessionUID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE internal_events AS event SET attempts=json_remove(attempts,'$[#-1].deferredBy')
 WHERE receiver_kind=?1 AND receiver_id=?2 AND delivery_status IN ('pending','dispatching')
 AND EXISTS (SELECT 1 FROM internal_events dependency WHERE dependency.event_id=event.attempts->>'$[#-1].deferredBy'
 AND dependency.receiver_kind=?1 AND dependency.receiver_id=?2 AND dependency.seq>event.seq
 AND dependency.delivery_status IN ('sent','superseded'))`, b.Role, b.EventRecipientID())
	if err != nil {
		return err
	}
	const retryable = `attempts->>'$[#-1].deferredBy' IS NULL
 AND NOT EXISTS (SELECT 1 FROM json_each(attempts) WHERE
  coalesce(value->>'$.outcome','')<>'pending' AND
  NOT (value->>'$.outcome' IS 'blocked' AND coalesce(value->>'$.observationGap','')=''))`
	const nextStatus = `CASE WHEN ` + retryable + ` THEN 'pending' ELSE 'dispatching' END`
	_, err = tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status=`+nextStatus+`
 WHERE receiver_kind=?1 AND receiver_id=?2 AND delivery_status IN ('pending','dispatching')
 AND json_array_length(attempts)>0 AND delivery_status<>(`+nextStatus+`)`, b.Role, b.EventRecipientID())
	return err
}

func inputHash(content []events.ContentBlock) string {
	raw, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func deliveryStatus(outcome, gap string) string {
	switch {
	case outcome == "delivered":
		return "sent"
	case outcome == "pending" || outcome == "blocked" && gap == "":
		return "pending"
	default:
		// Includes calls interrupted before any receipt was persisted.
		return "dispatching"
	}
}
