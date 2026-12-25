package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
	batchWindow  = 200 * time.Millisecond
	batchLimit   = 20
	batchBytes   = 64 * 1024
	previewBytes = 8 * 1024
	sessionBusy  = "session_busy"
)

func (s *Server) dispatchSessionInput(ctx context.Context, b sessionpkg.SessionBinding, a sessionpkg.Attempt,
	batch internalEventBatch, admit func() error,
) (sessionpkg.Attempt, *ticketWatch) {
	c, err := s.massClient()
	if err != nil {
		a.Status, a.ErrorCode = "blocked", "massd_configuration_invalid"
		return a, nil
	}
	defer func() { _ = c.Close() }()
	if err = c.Initialize(ctx, nil, nil); err != nil {
		a.Status, a.ErrorCode = "pending", "massd_connect_unavailable"
		var op *runtime.OperationError
		if sessionpkg.PermanentHandshakeRejection(err) {
			a.Status, a.ErrorCode = "blocked", "massd_handshake_rejected"
		} else if errors.As(err, &op) && (op.Code == "unauthenticated" || op.Code == "permission_denied" || op.Code == "unsupported" || op.Code == "invalid_argument") {
			a.Status, a.ErrorCode, a.ErrorReason = "blocked", op.Code, op.Reason
		}
		return a, nil
	}
	ref := resource.SessionRef{SessionID: b.SessionID}
	var session resource.Session
	err = c.GetSession(ctx, ref, &session)
	switch {
	case b.Role == "ticket" && errorCode(err) == "not_found":
		a.Status, a.ErrorCode, a.ErrorReason = "pending", "not_found", "session_missing"
		return a, nil
	case errorCode(err) == "not_found" || err == nil && !sessionpkg.BindingMatches(b, session):
		a.Status, a.ErrorCode = "blocked", "session_configuration_conflict"
		return a, nil
	case err != nil:
		a.Status, a.ErrorCode = "pending", "massd_session_read_unavailable"
		return a, nil
	}
	reconciled, err := s.store.reconcileEventInput(ctx, c, b, batch)
	if err != nil {
		a.Status, a.ErrorCode = "pending", "dispatch_history_unavailable"
		return a, nil
	}
	if reconciled {
		a.Status, a.ErrorCode = "delivered", ""
		return a, nil
	}
	if batch.historyOnly {
		a.Status, a.ErrorCode = "pending", "dispatch_effect_unconfirmed"
		return a, nil
	}
	if !s.config.matchesSessionTools(b, session.Spec) {
		a.Status, a.ErrorCode = "blocked", s.config.sessionToolsMismatchReason(b, session.Spec)
		return a, nil
	}
	reminder := batch.items[0].Kind == replyReminderKind
	if !sessionPrepared(session) || session.Metadata.Generation != session.Status.AppliedGeneration {
		a.Status, a.ErrorCode = "pending", "session_not_ready"
		wake := !reminder && batch.method != "inject"
		if !wake {
			wake, err = s.store.hasPendingInput(ctx, b)
			if err != nil {
				a.ErrorCode = "dispatch_selection_unavailable"
				return a, nil
			}
		}
		if wake {
			a.ErrorReason = "session_resume_required"
		}
		return a, nil
	}
	busy := session.Status.State == "running" || session.Status.State == "requires_action"
	if session.Status.State != "idle" && (reminder || batchWaitsForIdle(b, batch)) {
		a.Status, a.ErrorCode = "pending", sessionBusy
		return a, nil
	}
	method, input := batch.method, batch.input
	var watch *ticketWatch
	if b.Role == "ticket" {
		for _, item := range slices.Backward(batch.items) {
			if item.observesTicketExecution() {
				watch = s.prepareTicketWatch(ctx, b)
				watch.eventID = item.ID
				break
			}
		}
	}
	if err := admit(); err != nil {
		watch.close()
		a.Status, a.ErrorCode = "pending", "dispatch_no_longer_admitted"
		return a, nil
	}
	if method == "inject" {
		var receipt runtime.InjectReceipt
		err := c.Inject(ctx, ref, input, &receipt)
		a = sessionpkg.ClassifyAttempt(a, receipt.Acceptance, "", false, err)
		return deferRejectedBusyInput(a, busy), nil
	}
	var receipt runtime.InputReceipt
	err = c.SendPrompt(ctx, ref, input, &receipt)
	a = sessionpkg.ClassifyAttempt(a, receipt.Acceptance, string(receipt.Result), true, err)
	return deferRejectedBusyInput(a, busy), watch
}

func batchWaitsForIdle(b sessionpkg.SessionBinding, batch internalEventBatch) bool {
	for _, item := range batch.items {
		var attempts []eventAttempt
		if json.Unmarshal([]byte(item.attempts), &attempts) == nil && len(attempts) > 0 {
			last := attempts[len(attempts)-1]
			if last.Outcome == "pending" && last.ErrorReason == sessionBusy && last.belongsTo(b) && last.StartEventID == b.StartEventID &&
				last.Method == batch.method {
				return true
			}
		}
	}
	return false
}

func deferRejectedBusyInput(a sessionpkg.Attempt, busy bool) sessionpkg.Attempt {
	if busy && a.ObservationGap == "" && a.Status != "delivered" &&
		a.ErrorReason != "session_resume_required" && a.ErrorReason != "input_in_flight" && a.ErrorReason != "session_delivery_overloaded" &&
		(a.Status == "pending" || a.ErrorCode == "not_applied" || a.Acceptance.NativeAccepted != nil && !*a.Acceptance.NativeAccepted) {
		a.Status, a.ErrorReason = "pending", sessionBusy
	}
	return a
}
