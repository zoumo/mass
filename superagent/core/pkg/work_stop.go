package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type StopRequest struct {
	Status         string                 `json:"status"`
	RequestedAt    string                 `json:"requestedAt"`
	DispatchedAt   string                 `json:"dispatchedAt,omitempty"`
	ObservedAt     string                 `json:"observedAt,omitempty"`
	Receipt        *runtime.CancelReceipt `json:"receipt,omitempty"`
	ErrorCode      string                 `json:"errorCode,omitempty"`
	SessionState   string                 `json:"sessionState,omitempty"`
	Observation    *StopObservation       `json:"observation,omitempty"`
	ObservationGap string                 `json:"observationGap,omitempty"`
}

type StopObservation struct {
	EventID    string `json:"eventId"`
	At         string `json:"at"`
	State      string `json:"state"`
	StopReason string `json:"stopReason,omitempty"`
}

func retireTicketBinding(ctx context.Context, tx *sql.Tx, ticket ticketpkg.Ticket, at string, cancel bool) (SessionBinding, error) {
	b, err := readBindingByID(ctx, tx, ticket.CurrentSessionBindingID)
	if err != nil {
		return b, err
	}
	if b.State == "revoked" || b.OwnerID != ticket.ID || b.IssueID != ticket.IssueID {
		return b, model.Problem("stale_binding", "Ticket Session no longer owns the current Ticket")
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
		b.Stop = &StopRequest{Status: "requested", RequestedAt: at}
	}
	b.State, b.NextAttemptAt, b.ReminderEventID = "dormant", "", ""
	b.HandoffPending = b.PreparationStarted || b.SessionUID != ""
	b.Recovery = nil
	return b, saveBinding(ctx, tx, b)
}

func recoverStops(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.stop.status','unknown',
 '$.stop.errorCode','stop_response_unconfirmed','$.stop.observationGap','core_stopped_before_stop_settlement',
 '$.stop.observedAt',?) WHERE json_extract(body,'$.stop.status')='dispatching'`, model.Now())
	return err
}

func requestBindingStop(ctx context.Context, tx *sql.Tx, bindingID, at string) (*StopRequest, error) {
	stop := &StopRequest{Status: "requested", RequestedAt: at}
	err := putJSON(ctx, tx, "UPDATE session_bindings SET body=json_set(body,'$.stop',json(?2)) WHERE id=?1", stop, bindingID)
	return stop, err
}

func (s *Store) ticketHandoffRevision(ctx context.Context, b SessionBinding) (int, error) {
	var revision int
	err := s.database().QueryRowContext(ctx, `SELECT json_extract(body,'$.revision') FROM tickets
 WHERE id=? AND issue_id=? AND `+ticketBindingID+`=?
 AND NOT EXISTS(SELECT 1 FROM session_bindings WHERE role='ticket' AND owner_id=?
 AND json_extract(body,'$.stop.status') IN ('requested','dispatching'))`,
		b.OwnerID, b.IssueID, b.ID, b.OwnerID).Scan(&revision)
	return revision, err
}

func (s *Store) claimStop(ctx context.Context, bindingID string) (StopRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var stop StopRequest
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
	if err := putJSON(ctx, tx, "UPDATE session_bindings SET body=json_set(body,'$.stop',json(?2)) WHERE id=?1", stop, bindingID); err != nil {
		return stop, err
	}
	return stop, tx.Commit()
}

func (s *Server) stopBinding(life, call context.Context, b SessionBinding, spec resource.SessionSpec) {
	stop, err := s.store.claimStop(life, b.ID)
	if err != nil {
		return
	}
	if b.PreparationStarted {
		s.dispatchStop(call, b, spec, &stop)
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

func (s *Store) finishStop(ctx context.Context, bindingID string, stop StopRequest) error {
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

func (s *Server) dispatchStop(ctx context.Context, b SessionBinding, spec resource.SessionSpec, stop *StopRequest) {
	stop.Status = "blocked"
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
		return
	}
	if !bindingMatches(b, spec, session) {
		stop.ErrorCode = "session_configuration_conflict"
		return
	}
	ref = resource.SessionRef{SessionID: session.Status.SessionID}
	b.SessionID = session.Status.SessionID
	stop.SessionState = string(session.Status.State)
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
	var receipt runtime.CancelReceipt
	err = c.Cancel(ctx, ref, &receipt)
	if err != nil {
		if hasCancelReceipt(receipt) {
			stop.Receipt = &receipt
		}
		stop.ErrorCode = errorCode(err)
		if receipt.Acceptance.Sent != nil && !*receipt.Acceptance.Sent {
			stop.Status = "blocked"
			return
		}
		stop.Status = "unknown"
		if workResponseUnconfirmed(err) {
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

func recordStopObservation(ctx context.Context, sub *client.Subscription, b SessionBinding, stop *StopRequest) {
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
		stop.Observation = &StopObservation{EventID: event.EventID, At: event.Time.UTC().Format(time.RFC3339Nano), State: state.State, StopReason: state.StopReason}
		stop.ObservationGap = "idle_observed"
		return
	}
}
