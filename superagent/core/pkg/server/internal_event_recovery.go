package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

type bindingRecoveryInput struct {
	OperationID             string `json:"operationId" pattern:"^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"`
	Mode                    string `json:"mode" enum:"retry,replace,settle"`
	Reconciliation          string `json:"reconciliation" minLength:"1" maxLength:"4096"`
	AcceptPossibleDuplicate bool   `json:"acceptPossibleDuplicate" doc:"Must be true"`
	StopRuntime             bool   `json:"stopRuntime,omitempty"`
}

type bindingRecoveryFlight struct {
	request sessionpkg.RecoveryRequest
	done    chan struct{}
}

func (s *Server) recoverBindingInput(w http.ResponseWriter, r *http.Request, id string) {
	if !s.authorizeOperator(w, r) {
		return
	}
	data, err := readRequestBody(w, r, 8192)
	if err != nil {
		s.fail(w, err)
		return
	}
	var input bindingRecoveryInput
	if decodeStrict(data, &input) != nil {
		s.fail(w, model.Problem("invalid_argument", "invalid recovery request"))
		return
	}
	s.applyInputRecovery(w, r, sessionpkg.RecoveryRequest{
		SessionBindingID: id, OperationID: input.OperationID, Mode: input.Mode,
		Reconciliation: input.Reconciliation, AcceptPossibleDuplicate: input.AcceptPossibleDuplicate, StopRuntime: input.StopRuntime,
	})
}

func (s *Server) applyInputRecovery(w http.ResponseWriter, r *http.Request, req sessionpkg.RecoveryRequest) {
	explicitReplacement := req.Replacement.ExpectedConfigRevision != 0
	if !triggeridentity.ValidIdentifier(req.OperationID) ||
		req.SessionBindingID == "" || (req.Mode != "retry" && req.Mode != "replace" && req.Mode != "settle") ||
		req.Mode == "retry" && req.StopRuntime ||
		len(req.Reconciliation) > 4096 || !explicitReplacement && (strings.TrimSpace(req.Reconciliation) == "" || !req.AcceptPossibleDuplicate) {
		s.fail(w, model.Problem("invalid_argument", "invalid operationId, binding, mode or recovery acknowledgement"))
		return
	}
	// Completed requests are reads, even while another operation owns the binding.
	saved, err := readOperatorRecovery(r.Context(), s.store.database(), req)
	if err != nil {
		s.fail(w, err)
		return
	}
	if saved.Status == "completed" {
		s.writeRecovery(w, saved)
		return
	}
	flight := &bindingRecoveryFlight{request: req, done: make(chan struct{})}
	defer close(flight.done)
	_, unlock, err := s.lockOperatorBinding(r.Context(), req.SessionBindingID, req.StopRuntime, flight)
	if err != nil {
		if explicitReplacement && errorCode(err) == "conflict" {
			other, _ := s.bindingOperations.Load(req.SessionBindingID)
			if pending, ok := other.(*bindingRecoveryFlight); ok && pending.request == req {
				select {
				case <-pending.done:
				case <-r.Context().Done():
					return
				}
			}
			replay, replayErr := readOperatorRecovery(r.Context(), s.store.database(), req)
			if replayErr != nil {
				s.fail(w, replayErr)
				return
			}
			if replay.Status == "completed" {
				s.writeRecovery(w, replay)
				return
			}
		}
		s.fail(w, err)
		return
	}
	defer unlock()
	recovery, b, err := s.store.beginRecovery(r.Context(), req)
	if err != nil {
		s.fail(w, err)
		return
	}
	if recovery.Status != "completed" {
		// Once recorded, recovery owns its bounded external call and readback,
		// even if the operator's HTTP connection disconnects.
		operation := context.WithoutCancel(r.Context())
		call, cancel := context.WithTimeout(operation, 7*time.Second)
		if recovery.Mode == "retry" {
			err = s.reconcileSession(call, b, &recovery)
		} else {
			err = s.reconcileRetirement(call, b, &recovery)
		}
		cancel()
		if err == nil {
			saveCtx, cancelSave := context.WithTimeout(operation, time.Second)
			recovery, err = s.store.completeRecovery(saveCtx, b, recovery)
			cancelSave()
		}
		if err != nil {
			recovery.Status, recovery.LastError = "blocked", err.Error()
			saveCtx, cancelSave := context.WithTimeout(operation, time.Second)
			_ = s.store.saveRecoveryFailure(saveCtx, recovery)
			cancelSave()
			s.fail(w, err)
			return
		}
	}
	s.writeRecovery(w, recovery)
}

func recoveryPath(req sessionpkg.RecoveryRequest) string {
	kind := "recovery"
	if req.Replacement.ExpectedConfigRevision != 0 {
		kind = "replacement"
	}
	return "$." + model.CreationKey(kind, req.SessionBindingID, req.OperationID)
}

type recoveryReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readOperatorRecovery(ctx context.Context, db recoveryReader, req sessionpkg.RecoveryRequest) (sessionpkg.Recovery, error) {
	var raw sql.NullString
	err := db.QueryRowContext(ctx, "SELECT json_extract(recovery_operations,?) FROM session_bindings WHERE id=?", recoveryPath(req), req.SessionBindingID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionpkg.Recovery{}, model.Problem("not_found", "binding not found")
	}
	if err != nil {
		return sessionpkg.Recovery{}, storageError()
	}
	if !raw.Valid {
		return sessionpkg.Recovery{}, nil
	}
	var saved sessionpkg.Recovery
	if json.Unmarshal([]byte(raw.String), &saved) != nil || saved.ID != req.OperationID {
		return sessionpkg.Recovery{}, storageError()
	}
	if saved.RecoveryRequest != req {
		return sessionpkg.Recovery{}, model.Problem("conflict", "operationId already has different recovery input")
	}
	return saved, nil
}

func (s *Store) beginRecovery(ctx context.Context, req sessionpkg.RecoveryRequest) (sessionpkg.Recovery, sessionpkg.SessionBinding, error) {
	var r sessionpkg.Recovery
	var b sessionpkg.SessionBinding
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return r, b, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	// Another request may have committed between the HTTP lookup and admission.
	r, err = readOperatorRecovery(ctx, tx, req)
	if err != nil || r.Status == "completed" {
		return r, b, err
	}
	b, err = readBindingByID(ctx, tx, req.SessionBindingID)
	if err != nil {
		return r, b, err
	}
	known := r.ID != ""
	if known {
		if b.Recovery == nil || b.Recovery.RecoveryRequest != req {
			return r, b, model.Problem("stale_binding", "recovery operation no longer owns this binding")
		}
		r = *b.Recovery
	}
	explicitReplacement := req.Replacement.ExpectedConfigRevision != 0
	if explicitReplacement {
		if err := checkReplacementTarget(ctx, tx, b, req); err != nil {
			return r, b, err
		}
	}
	if b.State == "unassigned" {
		if explicitReplacement && !known {
			r = sessionpkg.Recovery{ID: req.OperationID, RecoveryRequest: req, CreatedAt: model.Now()}
			if err := s.replaceUnassignedBinding(ctx, tx, b, &r); err != nil {
				return r, b, err
			}
			return r, b, tx.Commit()
		}
		return r, b, model.Problem("failed_precondition", "binding has not been assigned work")
	}
	if b.RetiredAt != "" {
		return r, b, model.Problem("stale_binding", "binding was replaced")
	}
	suspended := b.State == "dormant" || b.HandoffPending && req.Mode == "settle"
	if suspended {
		if req.Mode == "retry" || b.Role == "router" {
			return r, b, model.Problem("failed_precondition", "dormant bindings require settlement or replacement")
		}
		stopping := b.Stop != nil && (b.Stop.Status == "requested" || b.Stop.Status == "dispatching")
		if stopping {
			return r, b, model.Problem("failed_precondition", "the binding's cancellation request is still queued or in flight")
		}
	} else {
		if req.Mode == "settle" {
			return r, b, model.Problem("failed_precondition", "settle requires a dormant binding or pending handoff")
		}
		if known && b.State != "recovering" {
			return r, b, model.Problem("stale_binding", "recovery operation no longer owns this binding")
		}
	}
	if !known && (b.ReplacementStarted || b.Recovery != nil && b.Recovery.Status == "reconciling") {
		return r, b, model.Problem("failed_precondition", "retry the in-flight recovery with its original operationId")
	}
	if req.Mode == "retry" && (b.HandoffPending || b.ConfigChange != nil) {
		return r, b, model.Problem("failed_precondition", "writer release or configuration confirmation required")
	}
	if !known {
		if req.Mode == "retry" {
			retryable, err := hasOperatorRetryInput(ctx, tx, b)
			if err != nil {
				return r, b, storageError()
			}
			if !retryable && b.State != "blocked" && b.State != "recovering" {
				return r, b, model.Problem("failed_precondition", "binding has no operator-retryable input on this Session")
			}
		}
		r = sessionpkg.Recovery{ID: req.OperationID, RecoveryRequest: req, CreatedAt: model.Now(), Status: "reconciling", SessionID: b.SessionID, SessionUID: b.SessionUID}
		if req.Mode == "replace" && participantReplacement(b.Role) && !explicitReplacement {
			r.TargetRevision, err = replacementRevision(ctx, tx, b)
			if err != nil {
				return r, b, err
			}
		}
		if err := putJSON(ctx, tx, `UPDATE session_bindings
 SET recovery_operations=json_insert(recovery_operations,?2,json(?3)) WHERE id=?1`, r, b.ID, recoveryPath(req)); err != nil {
			return r, b, err
		}
		b.Recovery = &r
		if !suspended {
			b.State, b.NextAttemptAt = "recovering", ""
		}
		if err := saveBinding(ctx, tx, b); err != nil {
			return r, b, err
		}
	}
	return r, b, tx.Commit()
}

func (c Config) validateRetryTools(b sessionpkg.SessionBinding, spec resource.SessionSpec) error {
	if !c.matchesSessionTools(b, spec) {
		if c.codeModeConfigurationDiffers(b, spec) {
			return model.Problem("failed_precondition", "Code Mode configuration changed; use replace")
		}
		return model.Problem("failed_precondition", "role MCP or remote computer configuration changed; use replace")
	}
	return nil
}

func (s *Server) reconcileSession(ctx context.Context, b sessionpkg.SessionBinding, r *sessionpkg.Recovery) error {
	// An interrupted retry may predate a configuration change. Fail it through
	// the normal recovery path so the Operator can start a new replacement.
	c, err := s.massClient()
	if err != nil {
		return model.Problem("unavailable", "cannot connect to massd")
	}
	defer func() { _ = c.Close() }()
	ref := bindingSessionRef(b)
	var found resource.Session
	if err := c.GetSession(ctx, ref, &found); err != nil || !sessionpkg.BindingMatches(b, found) {
		return model.Problem("failed_precondition", "cannot verify original Session identity and configuration in massd")
	}
	if err := s.config.validateRetryTools(b, found.Spec); err != nil {
		return err
	}
	ref = resource.SessionRef{SessionID: found.Status.SessionID}
	switch found.Status.State {
	case "offline", "unknown":
		// The same authority may use the public resume path. Neither state
		// certifies old work stopped or allows a replacement binding.
		if ownershipUnconfirmed(found) {
			marked, err := s.store.markBindingFlag(ctx, b, "recovering", "$.previousOwnerUnknown")
			if err != nil {
				return storageError()
			}
			if !marked {
				return model.Problem("stale_binding", "binding changed before recovery")
			}
		}
	default:
		if !sessionOwnsClose(found) {
			return model.Problem("failed_precondition", "the original native Session owner is unconfirmed")
		}
		closed, err := closeOriginalSession(ctx, c, b, ref)
		if err != nil {
			return err
		}
		r.ClosedResource = closed.Metadata.ResourceVersion
	}
	found, err = resumeOriginalSession(ctx, c, ref, b)
	if err != nil {
		return err
	}
	r.ResumedResource = found.Metadata.ResourceVersion
	r.SessionID, r.SessionUID = found.Status.SessionID, found.Metadata.UID
	actual := observedBindingConfig(found)
	r.ObservedConfig = &actual
	return nil
}

func resumeOriginalSession(ctx context.Context, c *client.Client, ref resource.SessionRef, b sessionpkg.SessionBinding) (resource.Session, error) {
	var resumed, found resource.Session
	if err := c.ResumeSession(ctx, ref, &resumed); err != nil || !sessionpkg.BindingMatches(b, resumed) {
		return found, model.Problem("failed_precondition", "massd could not resume the verified original Session")
	}
	if err := c.GetSession(ctx, ref, &found); err != nil || !sessionpkg.BindingMatches(b, found) || !ownedOnlineSession(found) {
		return found, model.Problem("failed_precondition", "massd did not confirm the resumed Session binding")
	}
	return found, nil
}

func hasOperatorRetryInput(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (bool, error) {
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM internal_events
 WHERE receiver_kind=?1 AND receiver_id=?2 AND delivery_status='dispatching'
 AND (?1 NOT IN ('issue','ticket') OR (kind=?3 AND attempts->>'$[#-1].bindingId'=?4
 AND attempts->>'$[#-1].sessionId'=?5 AND attempts->>'$[#-1].sessionUid'=?6
 AND coalesce(attempts->>'$[#-1].startEventId','')=?7)))`,
		b.Role, b.EventRecipientID(), contextSupplement, b.ID, b.SessionID, b.SessionUID, b.StartEventID).Scan(&found)
	return found, err
}

func sessionOwnsClose(session resource.Session) bool {
	return ownedOnlineSession(session) || session.Status.State == "closing" && session.Status.AppliedGeneration != 0
}

func closeOriginalSession(ctx context.Context, c *client.Client, b sessionpkg.SessionBinding, ref resource.SessionRef) (resource.Session, error) {
	var closed resource.Session
	if err := c.CloseSession(ctx, ref, &closed); err != nil || closed.Status.State != "offline" || !sessionpkg.BindingMatches(b, closed) {
		return closed, model.Problem("failed_precondition", "massd did not confirm close of the original Session")
	}
	var readback resource.Session
	if err := c.GetSession(ctx, ref, &readback); err != nil || readback.Status.State != "offline" || !sessionpkg.BindingMatches(b, readback) {
		return readback, model.Problem("failed_precondition", "original Session is not verified offline after close")
	}
	return readback, nil
}

func ownedOnlineSession(session resource.Session) bool {
	switch session.Status.State {
	case "idle", "running", "requires_action":
		return session.Status.AppliedGeneration != 0
	default:
		return false
	}
}

func (s *Server) reconcileRetirement(ctx context.Context, b sessionpkg.SessionBinding, r *sessionpkg.Recovery) error {
	if b.PreviousOwnerUnknown {
		return model.Problem("failed_precondition", "a previously unreachable native owner remains unconfirmed after same-binding recovery")
	}
	if !b.PreparationStarted && b.SessionID == "" {
		r.Close = &sessionpkg.BindingClose{At: model.Now(), Method: "preparation_never_started"}
		return nil
	}
	c, err := s.massClient()
	if err != nil {
		return model.Problem("unavailable", "cannot connect to massd")
	}
	defer func() { _ = c.Close() }()
	ref := bindingSessionRef(b)
	var found resource.Session
	if err := c.GetSession(ctx, ref, &found); err != nil || !sessionpkg.BindingMatches(b, found) {
		return model.Problem("failed_precondition", "cannot verify original Session identity and configuration in massd")
	}
	if found.Status.State == "unknown" || found.Status.State == "opening" {
		return model.Problem("failed_precondition", "massd cannot account for the original Session owner")
	}
	ref = resource.SessionRef{SessionID: found.Status.SessionID}
	var targetRuntime resource.Runtime
	if err := c.GetRuntime(ctx, b.RuntimeRef, &targetRuntime); err != nil {
		return model.Problem("failed_precondition", "cannot verify the original Runtime type")
	}
	if verifiedIsolation(b, found, targetRuntime) {
		r.Close, r.ClosedResource = b.Close, b.Close.ResourceVersion
		actual := observedBindingConfig(found)
		r.ObservedConfig = &actual
		return nil
	}
	onlineLocal := appliedLocalRuntime(b, found, targetRuntime)
	if found.Status.State == "offline" && !boundLocalRuntime(b, targetRuntime) ||
		found.Status.State != "offline" && !onlineLocal {
		return model.Problem("failed_precondition", isolationUnconfirmed)
	}
	var method string
	var reusable bool
	var releaseVersion string
	switch {
	case found.Status.State == "offline" && b.RuntimeVersion != "" && boundLocalRuntime(b, targetRuntime) &&
		targetRuntime.Status.State == "stopped" &&
		(found.Status.Reason == resource.SessionReasonOwnerReleased || sessionpkg.ResumeRecoveryMissing(found)):
		method = stoppedRuntimeUID + targetRuntime.Metadata.UID
	case r.StopRuntime:
		if b.RuntimeUID != "" && (targetRuntime.Metadata.UID != b.RuntimeUID || found.Status.State == "offline" && targetRuntime.Metadata.ResourceVersion != b.RuntimeVersion) {
			return model.Problem("failed_precondition", "current Runtime cannot prove ownership of the original Session")
		}
		if found.Status.State == "offline" && b.RuntimeVersion == "" {
			return model.Problem("failed_precondition", "offline snapshot has no matching Runtime ownership evidence")
		}
		if err := stopOwnedRuntime(ctx, c, targetRuntime); err != nil {
			return err
		}
		method = "runtime_stopped"
	case targetRuntime.Spec.Type == "claude" && (goruntime.GOOS == "darwin" || goruntime.GOOS == "linux"):
		switch {
		case sessionOwnsClose(found):
			release, err := closeOwnedWriter(ctx, c, b, found)
			if err != nil {
				return err
			}
			releaseVersion = release.ResourceVersion
		case found.Status.State == "offline" && found.Status.Reason == resource.SessionReasonOwnerReleased &&
			found.Metadata.ResourceVersion != "" && b.RuntimeVersion != "" && b.RuntimeVersion == targetRuntime.Metadata.ResourceVersion &&
			targetRuntime.Status.State == "running" && targetRuntime.Status.AppliedGeneration == targetRuntime.Metadata.Generation:
			releaseVersion = found.Metadata.ResourceVersion
		default:
			return model.Problem("failed_precondition", "cannot confirm Claude owns a native process for this Session")
		}
		method, reusable = "native_session_closed", true
	default:
		return model.Problem("failed_precondition", "Session close alone does not establish Runtime process release; opt in to stopping the shared local Runtime")
	}
	if err := c.GetSession(ctx, ref, &found); err != nil || found.Status.State != "offline" || !sessionpkg.BindingMatches(b, found) ||
		releaseVersion != "" && found.Metadata.ResourceVersion != releaseVersion {
		return model.Problem("failed_precondition", "original Session identity was not verified offline after release")
	}
	r.SessionID, r.SessionUID = found.Status.SessionID, found.Metadata.UID
	actual := observedBindingConfig(found)
	r.ObservedConfig = &actual
	r.ClosedResource = found.Metadata.ResourceVersion
	r.Close = &sessionpkg.BindingClose{At: model.Now(), ResourceVersion: r.ClosedResource, Method: method, Reusable: reusable}
	if r.StopRuntime {
		r.RelatedReleases = s.observeRuntimeReleases(ctx, c, targetRuntime, b.ID)
	}
	return nil
}

func stopOwnedRuntime(ctx context.Context, c *client.Client, rt resource.Runtime) error {
	if !localRuntimeConfig(rt) || rt.Status.AppliedGeneration == 0 || rt.Status.AppliedGeneration != rt.Metadata.Generation ||
		(rt.Status.State != "running" && rt.Status.State != "stopping") {
		return model.Problem("failed_precondition", "original local Runtime is not verified running or stopping")
	}
	var stopped resource.Runtime
	if err := c.StopRuntime(ctx, rt.Metadata.Name, &stopped); err != nil ||
		stopped.Status.State != "stopped" || stopped.Metadata.UID != rt.Metadata.UID || stopped.Metadata.Generation != rt.Metadata.Generation {
		return model.Problem("failed_precondition", "original local Runtime did not settle its stop")
	}
	var observed resource.Runtime
	if err := c.GetRuntime(ctx, rt.Metadata.Name, &observed); err != nil || observed.Status.State != "stopped" ||
		observed.Metadata.UID != stopped.Metadata.UID || observed.Metadata.ResourceVersion != stopped.Metadata.ResourceVersion {
		return model.Problem("failed_precondition", "original local Runtime stop did not survive readback")
	}
	return nil
}

func (s *Store) saveRecoveryFailure(ctx context.Context, r sessionpkg.Recovery) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.recovery',json(?))
 WHERE id=? AND json_extract(body,'$.recovery.id')=? AND json_extract(body,'$.recovery.status')='reconciling'`, raw, r.SessionBindingID, r.ID)
	return err
}

func (s *Store) completeRecovery(ctx context.Context, b sessionpkg.SessionBinding, r sessionpkg.Recovery) (sessionpkg.Recovery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return r, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil {
		return r, err
	}
	settling := current.HandoffPending && r.Mode == "settle"
	if current.State != b.State || current.State != "dormant" && current.State != "recovering" && !settling {
		return r, model.Problem("stale_binding", "binding changed during recovery")
	}
	if current.Recovery == nil || current.Recovery.RecoveryRequest != r.RecoveryRequest || current.Recovery.Status == "completed" {
		return r, model.Problem("stale_binding", "binding has a newer recovery operation")
	}
	if r.Replacement.ExpectedConfigRevision != 0 {
		if err := checkOperatorWork(ctx, tx, current, r.Replacement.ExpectedConfigRevision); err != nil {
			return r, err
		}
	}
	if r.Mode == "replace" && participantReplacement(b.Role) {
		if !sameBinding(current, b) || current.Generation != b.Generation || current.StartEventID != b.StartEventID ||
			current.Stop != nil && (current.Stop.Status == "requested" || current.Stop.Status == "dispatching") {
			return r, model.Problem("stale_binding", "binding changed during replacement")
		}
		revision, err := replacementRevision(ctx, tx, current)
		if err != nil {
			return r, err
		}
		if r.TargetRevision != 0 {
			if err := checkRevision(current.OwnerID, r.TargetRevision, revision); err != nil {
				return r, err
			}
		}
	}
	b = current
	if participantReplacement(b.Role) && r.ObservedConfig != nil {
		setConfirmedConfig(&b, *r.ObservedConfig)
		b.ConfigChange = nil
	}
	if r.Mode != "retry" {
		b.Close = r.Close
		if r.SessionID != "" {
			b.SessionID, b.SessionUID = r.SessionID, r.SessionUID
		}
		if r.Mode == "replace" {
			release := *b.Close
			release.Reusable = false
			b.Close, r.Close = &release, &release
		}
		if err := saveBindingBody(ctx, tx, b); err != nil {
			return r, err
		}
		if err := saveRelatedReleases(ctx, tx, r.RelatedReleases); err != nil {
			return r, err
		}
		if r.Mode == "settle" {
			if b.Role == "issue" {
				b.State = "pending"
				if err := saveBinding(ctx, tx, b); err != nil {
					return r, err
				}
			}
		} else if b.Role == "ticket" {
			ticket, err := ticketpkg.ReadInIssue(ctx, tx, b.IssueID, b.OwnerID)
			if err != nil {
				return r, err
			}
			if err := s.installTicketReplacement(ctx, tx, ticket, b, &r); err != nil {
				return r, err
			}
		} else if err := s.replaceBinding(ctx, tx, b, &r); err != nil {
			return r, err
		}
	} else {
		b.State, b.LastError, b.NextAttemptAt = "ready", "", ""
		b.SessionID, b.SessionUID = r.SessionID, r.SessionUID
		_, err := tx.ExecContext(ctx, `UPDATE internal_events
 SET attempts=json_set(json_remove(attempts,'$[#-1].deferredBy'),'$[#-1].retryApproved',json('true'))
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status='dispatching'
 AND attempts->>'$[#-1].bindingId'=? AND attempts->>'$[#-1].sessionId'=? AND attempts->>'$[#-1].sessionUid'=?
 AND attempts->>'$[#-1].bindingGeneration'=? AND attempts->>'$[#-1].bindingGeneration'>0
 AND coalesce(attempts->>'$[#-1].startEventId','')=?
 AND (receiver_kind NOT IN ('issue','ticket') OR kind=?)`, b.Role, b.EventRecipientID(), b.ID, b.SessionID, b.SessionUID,
			b.Generation, b.StartEventID, contextSupplement)
		if err != nil {
			return r, err
		}
		if err := saveBinding(ctx, tx, b); err != nil {
			return r, err
		}
	}
	r.Status, r.LastError, r.CompletedAt = "completed", "", model.Now()
	if err := putJSON(ctx, tx, `UPDATE session_bindings SET body=json_set(body,'$.recovery',json(?3)),
 recovery_operations=json_set(recovery_operations,?2,json(?3)) WHERE id=?1`, r, b.ID, recoveryPath(r.RecoveryRequest)); err != nil {
		return r, err
	}
	if err := tx.Commit(); err != nil {
		return r, err
	}
	if r.Mode == "retry" {
		s.queueReadySessionTitle(b)
	}
	return r, nil
}

// The durable replacement relation, not a transient Create/Send receipt, owns
// the handoff. Looking up its creation key makes notification retries safe
// across Core restarts and across concurrent recovery paths.
func enqueueReplacementHandoff(ctx context.Context, tx *sql.Tx, next sessionpkg.SessionBinding) error {
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: handoffEventID(next), Kind: sessionHandoffKind, Sender: eventIdentity{Kind: "core"},
		Recipient: participant(next.Role, next.EventRecipientID()), InternalInfo: json.RawMessage(`{"replacement":true}`),
	})
}

func (s *Store) replaceBinding(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, r *sessionpkg.Recovery) error {
	if b.Role == "issue" {
		t, err := issuepkg.Read(ctx, tx, b.OwnerID)
		if err != nil {
			return err
		}
		if t.SessionBindingID != b.ID {
			return model.Problem("stale_binding", "Issue has a newer binding")
		}
		if err := settleParticipantEvents(ctx, tx, b); err != nil {
			return err
		}
		if err := supersedeInternalEvent(ctx, tx, handoffEventID(b)); err != nil {
			return err
		}
	}
	// Replacement follows verified release. Never replay an uncertain input
	// against a different Session or let it block later pending work.
	if _, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status='dispatching'
 AND attempts->>'$[#-1].bindingId'=?`, b.Role, b.EventRecipientID(), b.ID); err != nil {
		return storageError()
	}
	at := model.Now()
	retireBinding(&b, at)
	if err := saveBinding(ctx, tx, b); err != nil {
		return err
	}
	previous := b
	previous.RuntimeRef, previous.Config = replacementConfig(b, r)
	next, err := s.createRoleBinding(ctx, tx, b.Role, b.OwnerID, b.Workspace, at, b.Generation+1, previous)
	if err != nil {
		return err
	}
	r.ReplacementSessionBindingID, r.ReplacementGeneration, r.ReplacementName = next.ID, next.Generation, next.Name
	if b.Role == "issue" {
		if err := enqueueReplacementHandoff(ctx, tx, next); err != nil {
			return err
		}
		if r.Mode == "automatic" {
			return nil
		}
	}
	recipient := eventIdentity{Kind: b.Role, IssueID: b.OwnerID}
	kind := "binding_recovered"
	var content *model.StructuredContent
	if b.Role == "issue" {
		t, err := issuepkg.Read(ctx, tx, b.OwnerID)
		if err != nil {
			return err
		}
		if terminal(t.Status) {
			kind = contextSupplement
			content = &model.StructuredContent{Type: "markdown", Data: json.RawMessage(`{"text":"binding_recovered: Review the current Issue and its event history before continuing."}`)}
		}
	}
	payload, err := json.Marshal(map[string]string{"previousSessionBindingId": b.ID, "recovery": "binding_recovered"})
	if err != nil {
		return storageError()
	}
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: model.NewID("evt"), Kind: kind, Sender: eventIdentity{Kind: "core"}, Recipient: recipient,
		Content: content, InternalInfo: payload,
	})
}

// Commit the candidate and revoke the predecessor together, before publishing
// credentials or issuing Create. A restart runs normal pending preparation,
// which looks up the durable name and verifies the creation evidence.
func (s *Store) replaceSession(ctx context.Context, b sessionpkg.SessionBinding, revision int, release sessionpkg.BindingClose) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil {
		return err
	}
	ticket, err := s.checkPreparation(ctx, tx, current, b, revision)
	if err != nil {
		return err
	}
	r := current.Recovery
	if current.Role == "router" && current.PreviousOwnerUnknown || current.SessionID == "" || current.SessionUID == "" ||
		r == nil || r.ID != b.Recovery.ID || r.Status != "observing" {
		return model.Problem("stale_binding", "Session recovery changed before replacement")
	}
	if participantReplacement(current.Role) && (!current.ReplacementStarted || release.ResourceVersion == "" || !isolationMethod(release.Method)) ||
		current.Role == "router" && !writerReleased(current) {
		return model.Problem("conflict", "previous writer has not been isolated")
	}
	current.Close = &release
	r.Resume = b.Recovery.Resume
	r.ObservedConfig = b.Recovery.ObservedConfig
	if r.ObservedConfig != nil {
		setConfirmedConfig(&current, *r.ObservedConfig)
	}
	r.Status, r.CompletedAt, r.Close, r.ClosedResource = "completed", model.Now(), &release, release.ResourceVersion
	if current.Role == "ticket" {
		if err := s.installTicketReplacement(ctx, tx, ticket, current, r); err != nil {
			return err
		}
	} else {
		if err := s.replaceBinding(ctx, tx, current, r); err != nil {
			return err
		}
		if err := putJSON(ctx, tx, "UPDATE session_bindings SET body=json_set(body,'$.recovery',json(?2)) WHERE id=?1", r, current.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) installTicketReplacement(ctx context.Context, tx *sql.Tx, ticket ticketpkg.Ticket, current sessionpkg.SessionBinding, r *sessionpkg.Recovery) error {
	if ticket.CurrentSessionBindingID != current.ID {
		return model.Problem("stale_binding", "Ticket has a newer binding")
	}
	if err := settleParticipantEvents(ctx, tx, current); err != nil {
		return err
	}
	if err := supersedeInternalEvent(ctx, tx, handoffEventID(current)); err != nil {
		return err
	}
	// An unconfirmed attempt belongs exclusively to the original Session.
	if _, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='superseded'
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status='dispatching'
 AND attempts->>'$[#-1].bindingId'=?`, ticket.ID, current.ID); err != nil {
		return storageError()
	}
	var start string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT event_id FROM internal_events
 WHERE receiver_kind='ticket' AND receiver_id=? AND delivery_status='pending' AND kind<>?
 ORDER BY seq LIMIT 1),'')`, ticket.ID, sessionHandoffKind).Scan(&start); err != nil {
		return storageError()
	}
	at := model.Now()
	retireBinding(&current, at)
	next := s.newTicketBinding(ticket, at, start, current.Generation+1)
	next.RuntimeRef, next.Config = replacementConfig(current, r)
	next.State = "pending"
	if terminal(ticket.Status) || ticket.Status == "pending" {
		next.State = "dormant"
	}
	r.ReplacementSessionBindingID, r.ReplacementGeneration, r.ReplacementName = next.ID, next.Generation, next.Name
	current.Recovery = r
	if err := saveBinding(ctx, tx, current); err != nil {
		return err
	}
	if _, err := s.insertBinding(ctx, tx, next, current); err != nil {
		return err
	}
	if r.Replacement.ExpectedConfigRevision == 0 {
		ticket.CurrentSessionBindingID = next.ID
		ticket.Revision++
		if err := ticketpkg.Save(ctx, tx, &ticket); err != nil {
			return err
		}
	}
	return enqueueReplacementHandoff(ctx, tx, next)
}
