package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"errors"
	"slices"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	batchWindow  = 200 * time.Millisecond
	batchLimit   = 20
	batchBytes   = 64 * 1024
	previewBytes = 8 * 1024
)

func (s *Server) dispatchSessionInput(ctx context.Context, b sessionpkg.SessionBinding, spec resource.SessionSpec, a sessionpkg.Attempt,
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
	case errorCode(err) == "not_found" || err == nil && !sessionpkg.BindingMatches(b, spec, session):
		a.Status, a.ErrorCode = "blocked", "session_configuration_conflict"
		return a, nil
	case err != nil:
		a.Status, a.ErrorCode = "pending", "massd_session_read_unavailable"
		return a, nil
	case session.Spec.Archived || session.Status.State == "offline" || session.Status.State == "closing" || session.Status.State == "opening" ||
		(b.Role == "ticket" && ownershipUnconfirmed(session)):
		a.Status, a.ErrorCode, a.ErrorReason = "pending", "conflict", "session_resume_required"
		return a, nil
	}
	reconciled, err := s.store.reconcileEventInput(ctx, c, b, batch)
	if err != nil || reconciled || batch.historyOnly {
		a.Status, a.ErrorCode = "pending", "dispatch_recheck"
		if reconciled && err == nil {
			a.Status, a.ErrorCode = "delivered", ""
		}
		return a, nil
	}
	if batch.items[0].Kind == replyReminderKind && (session.Status.State != "idle" || !ownedOnlineSession(session) || session.Status.AppliedGeneration != session.Metadata.Generation) {
		a.Status, a.ErrorCode = "pending", "session_busy"
		return a, nil
	}
	method, input := batch.method, batch.input
	var watch *ticketWatch
	if b.Role == "ticket" {
		for _, item := range slices.Backward(batch.items) {
			if item.observesTicketExecution() {
				watch = s.prepareTicketWatch(ctx, b, spec)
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
		return sessionpkg.ClassifyAttempt(a, receipt.Acceptance, "", false, err), nil
	}
	var receipt runtime.InputReceipt
	err = c.SendPrompt(ctx, ref, input, &receipt)
	a = sessionpkg.ClassifyAttempt(a, receipt.Acceptance, string(receipt.Result), true, err)
	return a, watch
}
