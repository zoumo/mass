package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type bindingReplacementInput struct {
	OperationID             string                    `json:"operationId" pattern:"^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"`
	ExpectedConfigRevision  int                       `json:"expectedConfigRevision" minimum:"1"`
	RuntimeRef              *string                   `json:"runtimeRef,omitempty" minLength:"1"`
	Config                  *sessionpkg.BindingConfig `json:"config,omitempty"`
	Reconciliation          string                    `json:"reconciliation,omitempty" minLength:"1" maxLength:"4096"`
	AcceptPossibleDuplicate bool                      `json:"acceptPossibleDuplicate,omitempty"`
	StopRuntime             bool                      `json:"stopRuntime,omitempty"`
}

type bindingReplacementResult struct {
	OperationID           string `json:"operationId"`
	BindingID             string `json:"bindingId"`
	ReplacementBindingID  string `json:"replacementBindingId,omitempty"`
	ReplacementGeneration int    `json:"replacementGeneration,omitempty"`
	Status                string `json:"status" enum:"completed"`
}

func (s *Server) replaceBindingInput(w http.ResponseWriter, r *http.Request, id string) {
	if !s.authorizeOperator(w, r) {
		return
	}
	data, err := readRequestBody(w, r, 8192)
	if err != nil {
		s.fail(w, err)
		return
	}
	var input bindingReplacementInput
	if err := decodeBindingMutation(data, &input); err != nil {
		s.fail(w, err)
		return
	}
	if input.ExpectedConfigRevision < 1 || input.RuntimeRef != nil && *input.RuntimeRef == "" ||
		(input.Reconciliation != "" || input.AcceptPossibleDuplicate) &&
			(strings.TrimSpace(input.Reconciliation) == "" || !input.AcceptPossibleDuplicate) {
		s.fail(w, model.Problem("invalid_argument", "expectedConfigRevision and a valid target are required; reconciliation requires acknowledgement of possible duplication"))
		return
	}
	target := sessionpkg.ReplacementTarget{ExpectedConfigRevision: input.ExpectedConfigRevision}
	if input.RuntimeRef != nil {
		target.RuntimeRef = *input.RuntimeRef
	}
	if input.Config != nil {
		target.Config, target.ConfigSpecified = *input.Config, true
	}
	s.applyInputRecovery(w, r, sessionpkg.RecoveryRequest{
		SessionBindingID: id, OperationID: input.OperationID, Mode: "replace", Replacement: target,
		Reconciliation: input.Reconciliation, AcceptPossibleDuplicate: input.AcceptPossibleDuplicate, StopRuntime: input.StopRuntime,
	})
}

func (s *Server) writeRecovery(w http.ResponseWriter, recovery sessionpkg.Recovery) {
	if recovery.Replacement.ExpectedConfigRevision == 0 {
		s.write(w, http.StatusOK, publicRecovery(recovery))
		return
	}
	s.write(w, http.StatusOK, bindingReplacementResult{
		OperationID: recovery.OperationID, BindingID: recovery.SessionBindingID,
		ReplacementBindingID: recovery.ReplacementSessionBindingID, ReplacementGeneration: recovery.ReplacementGeneration,
		Status: recovery.Status,
	})
}

func checkReplacementTarget(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, req sessionpkg.RecoveryRequest) error {
	target := req.Replacement
	if err := checkOperatorWork(ctx, tx, b, target.ExpectedConfigRevision); err != nil {
		return err
	}
	if b.Stop != nil && (b.Stop.Status == "requested" || b.Stop.Status == "dispatching" || b.Stop.Status == "unknown") ||
		b.State == "pending" && b.PreparationStarted && b.SessionUID == "" {
		return model.Problem("conflict", "binding still has a Session lifecycle operation in flight")
	}
	profile := sessionpkg.ExecutionProfile{RuntimeRef: b.RuntimeRef}
	if target.RuntimeRef != "" {
		profile.RuntimeRef = target.RuntimeRef
	}
	if target.ConfigSpecified {
		profile.Model, profile.Effort = target.Config.Model, target.Config.Effort
	}
	if err := profile.Validate("replacement"); err != nil {
		return err
	}
	if b.SessionUID == "" {
		return nil
	}
	if err := settleParticipantEvents(ctx, tx, b); err != nil {
		return storageError()
	}
	var unsettled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM internal_events
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status='dispatching'
 AND attempts->>'$[#-1].bindingId'=? AND attempts->>'$[#-1].sessionUid'=?)`,
		b.Role, b.EventRecipientID(), b.ID, b.SessionUID).Scan(&unsettled); err != nil {
		return storageError()
	}
	if unsettled && (strings.TrimSpace(req.Reconciliation) == "" || !req.AcceptPossibleDuplicate) {
		return model.Problem("failed_precondition", "review the original Session input and acknowledge possible duplication before replacement")
	}
	return nil
}

func replacementConfig(b sessionpkg.SessionBinding, r *sessionpkg.Recovery) (string, sessionpkg.BindingConfig) {
	ref, config := b.RuntimeRef, b.Config
	if participantReplacement(b.Role) && r.ObservedConfig != nil {
		config = *r.ObservedConfig
	}
	if r.Replacement.RuntimeRef != "" {
		ref = r.Replacement.RuntimeRef
	}
	if r.Replacement.ConfigSpecified {
		config = r.Replacement.Config
	}
	return ref, config
}

func (s *Store) replaceUnassignedBinding(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding, r *sessionpkg.Recovery) error {
	ticket, err := ticketpkg.ReadInIssue(ctx, tx, b.IssueID, b.OwnerID)
	if err != nil {
		return err
	}
	at := model.Now()
	retireBinding(&b, at)
	r.Status, r.CompletedAt = "completed", at
	r.Close = &sessionpkg.BindingClose{At: at, Method: "preparation_never_started"}
	b.Recovery, b.Close = r, r.Close
	next := s.newTicketBinding(ticket, at, "", b.Generation+1)
	next.RuntimeRef, next.Config = replacementConfig(b, r)
	r.ReplacementSessionBindingID, r.ReplacementGeneration, r.ReplacementName = next.ID, next.Generation, next.Name
	if err := saveBinding(ctx, tx, b); err != nil {
		return err
	}
	if _, err := s.insertBinding(ctx, tx, next, b); err != nil {
		return err
	}
	return putJSON(ctx, tx, `UPDATE session_bindings SET recovery_operations=json_insert(recovery_operations,?2,json(?3)) WHERE id=?1`,
		r, b.ID, recoveryPath(r.RecoveryRequest))
}
