package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

// The attempt belongs to the actual Session, independent of the logical
// participant. Store a digest, not another copy of the Session input.
type eventAttempt struct {
	ID                string `json:"id"`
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
	return a.RetryApproved && a.DeferredBy == "" && a.belongsTo(b) && a.StartEventID == b.StartEventID
}

func (a eventAttempt) approvedContextRetry(b sessionpkg.SessionBinding, item internalEvent) bool {
	return item.Kind == contextSupplement && a.approvedRetry(b)
}

func routerHistoryOnly(b sessionpkg.SessionBinding, attempts []eventAttempt) bool {
	last := attempts[len(attempts)-1]
	if last.ID != "" && last.InputHash != "" && last.approvedRetry(b) {
		return false
	}
	// An uncertain resend still carries the earlier unresolved effect. A
	// new attempt needs its own approval even if it used SendPrompt.
	return slices.ContainsFunc(attempts, func(a eventAttempt) bool {
		return a.belongsTo(b) && (a.ResumeInput || a.Outcome == "blocked_unknown")
	})
}

func settleParticipantEvents(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
	_, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='sent',sent_at=coalesce(sent_at,?3)
 WHERE receiver_kind=?1 AND receiver_id=?2 AND delivery_status IN ('pending','dispatching')
 AND EXISTS (SELECT 1 FROM json_each(attempts)
 WHERE value->>'$.outcome'='delivered' OR value->>'$.confirmedBy'='history')`, b.Role, b.EventRecipientID(), model.Now())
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

type unresolvedInput struct {
	event *internalEvent
	index int
}

// Only a matching committed user input on the verified Session can settle
// a lost response. A failed history read leaves the attempt unresolved.
func (s *Store) reconcileEventInput(ctx context.Context, c *client.Client, b sessionpkg.SessionBinding, batch internalEventBatch) (bool, error) {
	pending := make(map[string][]unresolvedInput)
	for i := range batch.items {
		item := &batch.items[i]
		if item.deliveryStatus != "dispatching" {
			continue
		}
		var attempts []eventAttempt
		if err := json.Unmarshal([]byte(item.attempts), &attempts); err != nil {
			return false, storageError()
		}
		for index, prev := range attempts {
			if prev.ConfirmedBy == "history" || deliveryStatus(prev.Outcome, prev.ObservationGap) != "dispatching" {
				continue
			}
			if prev.ID == "" || prev.InputHash == "" || !prev.belongsTo(b) {
				continue
			}
			// Identical retries share one piece of evidence. Attribute it
			// once, to the earliest unresolved attempt for this event.
			matches := pending[prev.InputHash]
			if len(matches) > 0 && matches[len(matches)-1].event == item {
				continue
			}
			pending[prev.InputHash] = append(matches, unresolvedInput{item, index})
		}
	}
	if len(pending) == 0 {
		return false, nil
	}
	q := store.HistoryQuery{Types: []string{string(agent.EventUserMessage)}, Order: store.HistoryOrderDesc, Limit: 100}
	for {
		page, err := readSessionHistoryPage(ctx, c, resource.SessionRef{SessionID: b.SessionID}, q)
		if err != nil {
			return false, err
		}
		for _, e := range page.Events {
			msg, ok := e.Payload().(events.UserMessage)
			if !ok {
				continue
			}
			hash := inputHash(msg.Content)
			if matches := pending[hash]; len(matches) > 0 {
				return true, s.confirmHistoryInput(ctx, b, matches)
			}
		}
		if page.Next == "" {
			return false, nil
		}
		q.After = page.Next
	}
}

func (s *Store) confirmHistoryInput(ctx context.Context, b sessionpkg.SessionBinding, matches []unresolvedInput) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return err
	}
	var delivered string
	for _, match := range matches {
		item := match.event
		path := "$[" + strconv.Itoa(match.index) + "].confirmedBy"
		// Fence receipts and retries that changed the ledger during History.
		result, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='sent',sent_at=?,attempts=json_set(attempts,?,'history')
 WHERE event_id=? AND delivery_status='dispatching' AND attempts=?`, model.Now(), path, item.ID, item.attempts)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 1 {
			delivered = item.ID
		}
	}
	if delivered != "" && b.Role == "issue" {
		if err := scheduleFollowupArchive(ctx, tx, b.ID, delivered); err != nil {
			return err
		}
	}
	return tx.Commit()
}
