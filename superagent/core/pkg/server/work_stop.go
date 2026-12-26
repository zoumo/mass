package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func retireTicketBinding(ctx context.Context, tx *sql.Tx, ticket ticketpkg.Ticket, at string, cancel bool) (sessionpkg.SessionBinding, error) {
	b, err := readBindingByID(ctx, tx, ticket.CurrentSessionBindingID)
	if err != nil {
		return b, err
	}
	if b.State == "revoked" || b.OwnerID != ticket.ID || b.IssueID != ticket.IssueID {
		return b, model.Problem("stale_binding", "Ticket Session no longer owns the current Ticket")
	}
	if b.State == "unassigned" {
		retireBinding(&b, at)
		b.RetiredReason = "unassigned_terminal"
		if err := supersedeTicketBindingEvents(ctx, tx, ticket.ID); err != nil {
			return b, err
		}
		return b, saveBinding(ctx, tx, b)
	}
	var dispatched bool
	if b.Close == nil {
		err = tx.QueryRowContext(ctx, `SELECT ? OR EXISTS (SELECT 1 FROM internal_events WHERE receiver_kind='ticket' AND receiver_id=?
 AND seq>=coalesce((SELECT seq FROM internal_events WHERE event_id=?),0)
 AND delivery_status IN ('dispatching','sent') AND attempts->>'$[#-1].bindingId'=?
 AND attempts->>'$[#-1].sessionId'=? AND attempts->>'$[#-1].sessionUid'=?)`,
			cancel, ticket.ID, b.StartEventID, b.ID, b.SessionID, b.SessionUID).Scan(&dispatched)
		if err != nil {
			return b, storageError()
		}
	}
	if err := supersedeTicketBindingEvents(ctx, tx, ticket.ID); err != nil {
		return b, err
	}
	if dispatched && (b.Stop == nil || b.Stop.Status != "dispatching" && b.Stop.Status != "requested") {
		b.Stop = &sessionpkg.StopRequest{Status: "requested", RequestedAt: at}
	}
	b.State, b.NextAttemptAt, b.ReminderEventID = "dormant", "", ""
	b.HandoffPending = b.PreparationStarted || b.SessionUID != ""
	b.Recovery = nil
	return b, saveBinding(ctx, tx, b)
}

func recoverStops(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=CASE
 WHEN (body->>'$.archive.requireStopped'=1 OR body->>'$.stop.boardEventId'<>'') AND session_uid IS NULL
 THEN json_remove(json_set(body,'$.stop.status','requested'),'$.stop.observedAt','$.stop.dispatchedAt')
 ELSE json_set(body,'$.stop.status','unknown',
 '$.stop.errorCode','stop_response_unconfirmed','$.stop.observationGap','core_stopped_before_stop_settlement',
 '$.stop.observedAt',?) END WHERE json_extract(body,'$.stop.status')='dispatching'`, model.Now())
	return err
}

func requestBindingStop(ctx context.Context, tx *sql.Tx, bindingID, at string) (*sessionpkg.StopRequest, error) {
	stop := &sessionpkg.StopRequest{Status: "requested", RequestedAt: at}
	err := putJSON(ctx, tx, "UPDATE session_bindings SET body=json_set(body,'$.stop',json(?2)) WHERE id=?1", stop, bindingID)
	return stop, err
}

func (s *Store) ticketHandoffRevision(ctx context.Context, b sessionpkg.SessionBinding) (int, error) {
	var revision int
	err := s.database().QueryRowContext(ctx, `SELECT revision FROM work_items
 WHERE type='ticket' AND id=? AND parent_id=? AND `+ticketBindingID+`=?
 AND NOT EXISTS(SELECT 1 FROM session_bindings WHERE role='ticket' AND owner_id=?
 AND json_extract(body,'$.stop.status') IN ('requested','dispatching'))`,
		b.OwnerID, b.IssueID, b.ID, b.OwnerID).Scan(&revision)
	return revision, err
}

func (s *Store) claimStop(ctx context.Context, bindingID string) (sessionpkg.StopRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var stop sessionpkg.StopRequest
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return stop, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	err = readJSON(ctx, tx, "SELECT json_extract(body,'$.stop') FROM session_bindings WHERE id=? AND json_extract(body,'$.stop.status')='requested'", &stop, bindingID)
	if err != nil {
		return stop, err
	}
	stop.Status, stop.DispatchedAt = "dispatching", model.Now()
	stop.ErrorCode, stop.ObservationGap, stop.SessionState = "", "", ""
	stop.Receipt, stop.Observation = nil, nil
	if err := putJSON(ctx, tx, "UPDATE session_bindings SET body=json_set(body,'$.stop',json(?2)) WHERE id=?1", stop, bindingID); err != nil {
		return stop, err
	}
	return stop, tx.Commit()
}

func (s *Server) stopBinding(life, call context.Context, b sessionpkg.SessionBinding) {
	operation := boardStopOperation(b)
	board := operation != ""
	if board {
		unlock, locked := s.store.trySessionLifecycle(b.SessionUID)
		if !locked {
			return
		}
		defer unlock()
	} else if b.SessionUID != "" {
		if _, busy := s.store.sessionInputs.LoadOrStore(b.SessionUID, struct{}{}); busy {
			return
		}
		defer s.store.sessionInputs.Delete(b.SessionUID)
	}
	stop, err := s.store.claimStop(life, b.ID)
	if err != nil {
		return
	}
	if b.PreparationStarted || board {
		var unlockResolved func()
		defer func() {
			if unlockResolved != nil {
				unlockResolved()
			}
		}()
		s.dispatchStop(call, b, &stop, func(found resource.Session) bool {
			if board && b.SessionUID == "" {
				var locked bool
				unlockResolved, locked = s.store.trySessionLifecycle(found.Metadata.UID)
				if !locked {
					stop.Status = "requested"
					return false
				}
				if !s.store.pinBoardStopTarget(call, b, operation, stop, found) {
					stop.Status = "requested"
					return false
				}
				b.SessionID, b.SessionUID = found.Status.SessionID, found.Metadata.UID
			}
			valid, err := s.store.stopTargetCurrent(call, b, stop)
			if board && err != nil {
				stop.Status = "requested"
			}
			return err == nil && valid
		})
	} else {
		stop.Status = "observed"
	}
	stop.ObservedAt = model.Now()
	for {
		// No retry of the native request. Only persist the already observed result.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(life), time.Second)
		err := s.store.finishStop(ctx, b.ID, stop)
		cancel()
		if err == nil || life.Err() != nil {
			return
		}
		select {
		case <-life.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func boardStopEventID(binding sessionpkg.SessionBinding) string {
	if binding.Stop != nil {
		return binding.Stop.BoardEventID
	}
	return ""
}

func boardStopOperation(binding sessionpkg.SessionBinding) string {
	if binding.Archive != nil && binding.Archive.RequireStopped {
		return binding.Archive.OperationID
	}
	return boardStopEventID(binding)
}

func (s *Store) pinBoardStopTarget(ctx context.Context, binding sessionpkg.SessionBinding, operation string, stop sessionpkg.StopRequest, found resource.Session) bool {
	result, err := s.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.sessionId',?1,'$.sessionUid',?2)
 WHERE id=?3 AND state='dormant' AND retired_at IS NULL AND generation=?4 AND session_uid IS NULL
 AND coalesce(body->>'$.stop.boardEventId',body->>'$.archive.operationId')=?5 AND body->>'$.stop.status'='dispatching'
 AND body->>'$.stop.requestedAt'=?6 AND body->>'$.stop.dispatchedAt'=?7
 AND NOT EXISTS(SELECT 1 FROM session_bindings WHERE id<>?3 AND (session_uid=?2 OR session_id=?1))`,
		found.Status.SessionID, found.Metadata.UID, binding.ID, binding.Generation, operation, stop.RequestedAt, stop.DispatchedAt)
	if err != nil {
		return false
	}
	count, err := result.RowsAffected()
	return err == nil && count == 1
}

func (s *Store) stopTargetCurrent(ctx context.Context, b sessionpkg.SessionBinding, stop sessionpkg.StopRequest) (bool, error) {
	var valid bool
	err := s.database().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_bindings b
 WHERE b.id=?1 AND b.session_uid=?2 AND b.generation=?3
 AND b.body->>'$.stop.requestedAt'=?4 AND b.body->>'$.stop.dispatchedAt'=?5
 AND (b.body->>'$.stop.status' IN ('dispatching','unknown') OR b.body->>'$.stop.status'='observed' AND b.body->>'$.stop.boardEventId'<>'')
 AND (b.retired_at IS NOT NULL OR (b.body->>'$.handoffPending'=1 AND
  (b.state='dormant' OR b.state='pending' AND coalesce(b.body->>'$.startEventId','')=?6)))
 AND NOT EXISTS(SELECT 1 FROM session_bindings other
  WHERE other.session_id=b.session_id AND other.id<>b.id AND other.retired_at IS NULL))`,
		b.ID, b.SessionUID, b.Generation, stop.RequestedAt, stop.DispatchedAt, b.StartEventID).Scan(&valid)
	return valid, err
}

const (
	stopReadbackDelay = 5 * time.Second
	stopTargetChanged = "stop_target_changed"
	stopQuiescent     = "stop_quiescent_work_unconfirmed"
)

func stopReadbackDue(stop *sessionpkg.StopRequest) bool {
	return stop != nil && (stop.Status == "unknown" || stop.Status == "observed" && stop.BoardEventID != "") &&
		stop.ObservationGap != stopTargetChanged && stop.ObservationGap != stopQuiescent &&
		(stop.ObservationGap == "core_stopped_before_stop_settlement" || stop.ObservedAt <= after(-stopReadbackDelay))
}

func (s *Server) observeStopReadback(ctx, call context.Context, b sessionpkg.SessionBinding) {
	stop := *b.Stop
	valid, err := s.store.stopTargetCurrent(ctx, b, stop)
	switch {
	case err != nil:
		stop.ObservationGap = "stop_target_unavailable"
	case !valid:
		stop.ObservationGap = stopTargetChanged
	default:
		stop.ObservationGap = "stop_target_unavailable"
		if c, err := s.massClient(); err == nil {
			defer func() { _ = c.Close() }()
			var found resource.Session
			if c.GetSession(call, bindingSessionRef(b), &found) == nil && sessionpkg.BindingMatches(b, found) {
				stillCurrent, err := s.store.stopTargetCurrent(ctx, b, stop)
				if err == nil && stillCurrent {
					stop.SessionState = string(found.Status.State)
					stop.ObservationGap = "stop_work_unconfirmed"
					if found.Status.State == "idle" || found.Status.State == "offline" || stop.BoardEventID != "" && found.Spec.Archived {
						stop.ObservationGap = stopQuiescent
					}
				}
			}
		}
	}
	stop.ObservedAt = model.Now()
	raw, err := json.Marshal(stop)
	if err != nil {
		return
	}
	_, _ = s.store.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.stop',json(?))
 WHERE id=? AND body->>'$.stop.status'=? AND body->>'$.stop.requestedAt'=?
 AND body->>'$.stop.dispatchedAt'=? AND coalesce(body->>'$.stop.observedAt','')=?`,
		raw, b.ID, stop.Status, stop.RequestedAt, stop.DispatchedAt, b.Stop.ObservedAt)
}

func (s *Store) finishStop(ctx context.Context, bindingID string, stop sessionpkg.StopRequest) error {
	raw, err := json.Marshal(stop)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.stop',json(?))
 WHERE id=? AND body->>'$.stop.status'='dispatching'
 AND body->>'$.stop.requestedAt'=? AND body->>'$.stop.dispatchedAt'=?`, raw, bindingID, stop.RequestedAt, stop.DispatchedAt)
	return err
}

func (s *Server) dispatchStop(ctx context.Context, b sessionpkg.SessionBinding, stop *sessionpkg.StopRequest, current func(resource.Session) bool) {
	stop.Status = "blocked"
	board := boardStopOperation(b) != ""
	c, err := s.massClient()
	if err != nil {
		stop.ErrorCode = "massd_configuration_invalid"
		return
	}
	defer func() { _ = c.Close() }()
	ref := bindingSessionRef(b)
	var session resource.Session
	if err := c.GetSession(ctx, ref, &session); err != nil {
		stop.ErrorCode = errorCode(err)
		if stop.ErrorCode == "unavailable" || board && b.SessionUID == "" && stop.ErrorCode == "not_found" {
			stop.Status = "requested"
		}
		return
	}
	if !sessionpkg.BindingMatches(b, session) {
		stop.ErrorCode = "session_configuration_conflict"
		return
	}
	ref = resource.SessionRef{SessionID: session.Status.SessionID}
	b.SessionID = session.Status.SessionID
	stop.SessionState = string(session.Status.State)
	if board && (session.Spec.Archived || session.Status.State == "offline") {
		if current(session) {
			stop.Status = "observed"
			if stop.BoardEventID != "" {
				stop.ObservationGap = stopQuiescent
			}
		}
		return
	}
	// Subscribe before interrupting; a fast live state transition can arrive before the RPC response.
	// The public event envelope omits native work identity, so even observed idle is not correlated termination.
	subCtx, cancelSub := context.WithTimeout(ctx, time.Second)
	sub, subErr := c.SubscribeBusiness(subCtx, ref)
	cancelSub()
	if subErr != nil {
		stop.ObservationGap = "stop_subscription_unavailable"
	} else {
		defer func() { _ = sub.Close() }()
	}
	if !current(session) {
		stop.ObservationGap = stopTargetChanged
		return
	}
	var receipt runtime.CancelReceipt
	err = c.Cancel(ctx, ref, &receipt)
	if err != nil {
		if hasCancelReceipt(receipt) {
			stop.Receipt = &receipt
		}
		stop.ErrorCode = errorCode(err)
		if receipt.Acceptance.Sent != nil && !*receipt.Acceptance.Sent {
			stop.Status = "blocked"
			if board && stop.ErrorCode == "unavailable" {
				stop.Status = "requested"
			}
			return
		}
		stop.Status = "unknown"
		if sessionpkg.WorkResponseUnconfirmed(err) {
			stop.ErrorCode = "stop_response_unconfirmed"
		}
		return
	}
	stop.Status, stop.Receipt = "observed", &receipt
	if sub != nil && receipt.Result != "noActiveWork" {
		recordStopObservation(ctx, sub, b, stop)
	}
}

func hasCancelReceipt(receipt runtime.CancelReceipt) bool {
	return receipt.Result != "" ||
		receipt.Acceptance.Sent != nil || receipt.Acceptance.NativeAccepted != nil || receipt.Acceptance.NativeRecorded != nil
}

func recordStopObservation(ctx context.Context, sub *client.Subscription, b sessionpkg.SessionBinding, stop *sessionpkg.StopRequest) {
	observe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		event, err := sub.Next(observe)
		if err != nil {
			stop.ObservationGap = "no_live_stop_fact"
			return
		}
		if event.Replay != nil || event.SessionID != b.SessionID || event.Namespace != b.Namespace || event.SessionName != b.Name || event.Type() != "session.state_update" {
			continue
		}
		var state struct {
			State      string `json:"state"`
			StopReason string `json:"stopReason"`
		}
		raw, err := json.Marshal(event.Payload())
		if err != nil || json.Unmarshal(raw, &state) != nil || state.State != "idle" {
			continue
		}
		stop.Observation = &sessionpkg.StopObservation{EventID: event.EventID, At: event.Time.UTC().Format(time.RFC3339Nano), State: state.State, StopReason: state.StopReason}
		stop.ObservationGap = "idle_observed"
		return
	}
}
