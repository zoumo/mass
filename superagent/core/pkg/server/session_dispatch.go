package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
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
	reconciled, err := s.store.reconcileEventInput(ctx, c.InputEvidence, b, session, batch)
	if err != nil {
		a.Status, a.ErrorCode = "pending", "dispatch_history_unavailable"
		return a, nil
	}
	if reconciled {
		a.Status, a.ErrorCode = "delivered", ""
		return a, nil
	}
	if batch.historyOnly || slices.ContainsFunc(batch.items, func(item internalEvent) bool { return item.deliveryStatus == "dispatching" }) {
		a.Status, a.ErrorCode = "pending", "dispatch_effect_unconfirmed"
		return a, nil
	}
	if !s.config.matchesSessionTools(b, session.Spec) {
		a.Status, a.ErrorCode = "blocked", s.config.sessionToolsMismatchReason(b, session.Spec)
		return a, nil
	}
	reminder := batch.items[0].Kind == replyReminderKind
	canWake := !reminder && batch.method != "inject"
	canResumeWithInput := canWake && b.Role != "ticket"
	resume := canResumeWithInput && (session.Status.State == "offline" || session.Spec.Archived)
	if session.Status.State == "closing" || session.Status.State == "opening" {
		a.Status, a.ErrorCode = "pending", "session_not_ready"
		return a, nil
	}
	ready := sessionPrepared(session) && session.Metadata.Generation == session.Status.AppliedGeneration
	probeUnknown := canResumeWithInput && session.Status.State == "unknown" &&
		(session.Status.AppliedGeneration == 0 || session.Status.AppliedGeneration == session.Metadata.Generation)
	waitForIdle := !resume && session.Status.State != "idle" && (reminder || batchWaitsForIdle(b, batch))
	if !resume && !ready && (!probeUnknown || waitForIdle && ownershipUnconfirmed(session)) {
		a.Status, a.ErrorCode = "pending", "session_not_ready"
		wake := canWake
		if !wake {
			wake, err = s.store.hasPendingInput(ctx, b)
			if err != nil {
				a.ErrorCode = "dispatch_selection_unavailable"
				return a, nil
			}
		}
		if wake {
			a.ErrorReason = "session_preparation_required"
		}
		return a, nil
	}
	busy := session.Status.State == "running" || session.Status.State == "requires_action"
	if waitForIdle {
		a.Status, a.ErrorCode = "pending", sessionBusy
		return a, nil
	}
	method, input := batch.method, batch.input
	input.InputID, input.Purpose = a.ID, agent.UserInputPurposeInternal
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
	if !resume {
		err = c.SendPrompt(ctx, ref, input, &receipt)
		if !canWake || !promptRequiresResume(receipt, err) {
			a = classifyPromptAttempt(a, receipt, err)
			return deferRejectedBusyInput(a, busy), watch
		}
		if b.Role == "ticket" {
			a = classifyPromptAttempt(a, receipt, err)
			a.ResumeRequired = true
			return a, watch
		}
		var current resource.Session
		if err = c.GetSession(ctx, ref, &current); err != nil {
			a.Status, a.ErrorCode = "pending", "massd_session_read_unavailable"
			return a, watch
		}
		if !sessionpkg.BindingMatches(b, current) {
			a.Status, a.ErrorCode = "blocked", "session_configuration_conflict"
			return a, watch
		}
		if !s.config.matchesSessionTools(b, current.Spec) {
			a.Status, a.ErrorCode = "blocked", s.config.sessionToolsMismatchReason(b, current.Spec)
			return a, watch
		}
		if current.Status.State == "closing" || current.Status.State == "opening" ||
			current.Status.State != "offline" && current.Status.AppliedGeneration != 0 && current.Status.AppliedGeneration != current.Metadata.Generation {
			a.Status, a.ErrorCode = "pending", "session_not_ready"
			return a, watch
		}
		session = current
	}
	if err := s.store.admitResumeInput(ctx, b, batch, a.ID); err != nil {
		watch.close()
		a.Status, a.ErrorCode = "pending", "dispatch_no_longer_admitted"
		return a, nil
	}
	resumed, err := resumeInput(ctx, c, b, input)
	if err != nil {
		var acceptance runtime.Acceptance
		if op, ok := errors.AsType[*runtime.OperationError](err); ok && op.Code != "outcome_unknown" {
			acceptance.Sent = new(false)
		}
		diagnostic := resumeDiagnostic(err)
		if diagnostic.Classification == "recovery_material_missing" {
			a.ResumeFailure, a.MissingMaterialGeneration = diagnostic, session.Metadata.Generation
		} else if b.Role == "router" && diagnostic.Classification == "temporarily_unavailable" {
			a.ResumeFailure = diagnostic
		}
		return sessionpkg.ClassifyAttempt(a, acceptance, "", true, err), watch
	}
	receipt, err = resumeInputOutcome(resumed)
	return classifyPromptAttempt(a, receipt, err), watch
}

func promptRequiresResume(receipt runtime.InputReceipt, err error) bool {
	op, ok := errors.AsType[*runtime.OperationError](err)
	return ok && op.Code == "conflict" && op.Reason == "session_resume_required" && !promptMayHaveApplied(receipt)
}

func promptMayHaveApplied(receipt runtime.InputReceipt) bool {
	evidence := receipt.Acceptance
	return receipt.Submission != "" || receipt.Result == "applied" || evidence.Sent != nil && *evidence.Sent ||
		evidence.NativeAccepted != nil && *evidence.NativeAccepted || evidence.NativeRecorded != nil && *evidence.NativeRecorded
}

func classifyPromptAttempt(a sessionpkg.Attempt, receipt runtime.InputReceipt, err error) sessionpkg.Attempt {
	if a.ID != "" && promptMayHaveApplied(receipt) && receipt.InputID != a.ID {
		receipt = runtime.InputReceipt{}
		err = &runtime.OperationError{Code: "outcome_unknown", Reason: "dispatch_receipt_identity_mismatch", Message: "Input receipt did not match the dispatch request"}
	}
	a = sessionpkg.ClassifyAttempt(a, receipt.Acceptance, string(receipt.Result), true, err)
	if a.ErrorCode == "conflict" && !promptRequiresResume(receipt, err) && a.ErrorReason != "input_in_flight" &&
		a.ErrorReason != "session_delivery_overloaded" && receipt.Result != "not_applied" &&
		(promptMayHaveApplied(receipt) || receipt.Acceptance.Sent == nil) {
		a.Status, a.ObservationGap = "blocked_unknown", "missing_submission_evidence"
	}
	return a
}

func resumeInput(ctx context.Context, c *client.Client, b sessionpkg.SessionBinding, input runtime.Input) (resource.SessionResumed, error) {
	var resumed resource.SessionResumed
	if err := c.ResumeSessionWithOptions(ctx, bindingSessionRef(b), resource.SessionResume{InitialInput: &input}, &resumed); err != nil {
		return resource.SessionResumed{}, err
	}
	if !sessionpkg.BindingMatches(b, resumed.Session) {
		return resource.SessionResumed{}, &runtime.OperationError{
			Code: "outcome_unknown", Reason: "resume_session_mismatch",
			Message: "Resume did not confirm the Session binding; inspect the event stream before sending again",
		}
	}
	return resumed, nil
}

func resumeInputOutcome(resumed resource.SessionResumed) (runtime.InputReceipt, error) {
	var receipt runtime.InputReceipt
	if resumed.InitialInputReceipt != nil {
		receipt = *resumed.InitialInputReceipt
	}
	if failure := resumed.InputError(); failure != nil {
		if resumed.InitialInputReceipt == nil && failure.Code != "outcome_unknown" {
			return receipt, &runtime.OperationError{Code: "outcome_unknown", Reason: failure.Reason, Message: failure.Message}
		}
		return receipt, failure
	}
	return receipt, nil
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
