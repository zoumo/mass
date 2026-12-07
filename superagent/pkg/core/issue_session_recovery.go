package core

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	sessionNativeOwnerUnknown = "session_native_owner_unknown"
	sessionResumeFailed       = "session_resume_failed"
	sessionResumeUnconfirmed  = "session_resume_outcome_unknown"
	sessionRebuildConflict    = "session_rebuild_conflict"
	issueOwnerRecheckInterval = 2 * time.Second
)

type issueOwnerRetryOutcome string

const (
	issueOwnerRetryAttempted   issueOwnerRetryOutcome = "attempted"
	issueOwnerRetryAccepted    issueOwnerRetryOutcome = "accepted"
	issueOwnerRetrySettled     issueOwnerRetryOutcome = "settled"
	issueOwnerRetryFailed      issueOwnerRetryOutcome = "failed"
	issueOwnerRetryUnconfirmed issueOwnerRetryOutcome = "outcome_unknown"
)

type issueOwnerRetryResult struct {
	Outcome        issueOwnerRetryOutcome `json:"outcome"`
	ErrorCode      string                 `json:"errorCode,omitempty"`
	ErrorReason    string                 `json:"errorReason,omitempty"`
	Classification string                 `json:"classification,omitempty"`
}

func (result issueOwnerRetryResult) classification() string {
	switch result.Outcome {
	case issueOwnerRetryAttempted:
		return "attempting"
	case issueOwnerRetryAccepted:
		return "waiting_online"
	case issueOwnerRetrySettled:
		return "recovered"
	case issueOwnerRetryUnconfirmed:
		return "outcome_unknown"
	case issueOwnerRetryFailed:
		if result.ErrorCode == "conflict" {
			switch result.ErrorReason {
			case runtime.ResumeReasonCapacity, runtime.ResumeReasonRuntimeUnavailable:
				return "temporarily_unavailable"
			case runtime.ResumeReasonOwnerConflict:
				return "owner_conflict"
			case runtime.ResumeReasonRecoveryMaterialMissing, resource.SessionReasonRecoveryMissing:
				return "recovery_material_missing"
			}
		}
		return "failed"
	default:
		return ""
	}
}

type issueOwnerUnknownRetry struct {
	SessionID       string `json:"sessionId"`
	SessionUID      string `json:"sessionUid"`
	SpecGeneration  uint64 `json:"specGeneration"`
	ObservedVersion string `json:"observedVersion"`
	issueOwnerRetryResult
}

const (
	issueRebuildCloseRequested = "requested"
	issueRebuildCloseSent      = "close_sent"
	issueRebuildCloseUnknown   = "close_unknown"
	issueRebuildCloseObserved  = "settled_offline"
)

type issueOwnerRebuild struct {
	SessionID                   string `json:"sessionId"`
	SessionUID                  string `json:"sessionUid"`
	SpecGeneration              uint64 `json:"specGeneration"`
	ExpectedVersion             string `json:"expectedVersion"`
	CloseState                  string `json:"closeState"`
	CloseAttempts               int    `json:"closeAttempts,omitempty"`
	CloseSentAt                 string `json:"closeSentAt,omitempty"`
	ClosedVersion               string `json:"closedVersion,omitempty"`
	ReplacementSessionBindingID string `json:"replacementSessionBindingId,omitempty"`
}

func (rebuild issueOwnerRebuild) classification() string {
	if rebuild.ReplacementSessionBindingID != "" {
		return "rebuilt"
	}
	return "rebuilding"
}

type issueOwnerResumeProof struct {
	SessionID      string `json:"sessionId"`
	SessionUID     string `json:"sessionUid"`
	SpecGeneration uint64 `json:"specGeneration"`
	ReleaseVersion string `json:"releaseVersion"`
}

type issueOwnerRecheckState struct {
	SessionBinding
	Proof issueOwnerResumeProof   `json:"issueOwnerResume"`
	Retry *issueOwnerUnknownRetry `json:"issueOwnerUnknownRetry"`
}

func (b SessionBinding) recheckableIssueOwner() bool {
	return b.Role == "issue" && b.State == "blocked" && b.LastError == sessionNativeOwnerUnknown &&
		b.RetiredAt == "" && b.SessionID != "" && b.SessionUID != "" && !b.PreviousOwnerUnknown
}

func issueOwnerRebuildEligible(retry *issueOwnerUnknownRetry) bool {
	if retry == nil {
		return false
	}
	return issueOwnerRebuildResultEligible(retry.issueOwnerRetryResult)
}

func issueOwnerRebuildResultEligible(result issueOwnerRetryResult) bool {
	if result.Outcome != issueOwnerRetryFailed || result.ErrorCode != "conflict" {
		return false
	}
	switch result.ErrorReason {
	case runtime.ResumeReasonRecoveryMaterialMissing, resource.SessionReasonRecoveryMissing:
		return true
	default:
		return false
	}
}

// Keep blocked bindings out of the hot event candidate scan. Admit a bounded
// batch, oldest due first, so a persistently unknown owner does not starve others.
func (s *Store) issueOwnerRecheckCandidates(ctx context.Context) []eventCandidate {
	rows, err := s.db.QueryContext(ctx, `SELECT b.id FROM session_bindings b
 JOIN issues i ON i.id=b.owner_id AND json_extract(i.body,'$.sessionBindingId')=b.id
 WHERE b.role='issue' AND b.state='blocked' AND b.next_attempt_at<=?
 AND json_extract(b.body,'$.lastError')=?
 AND COALESCE(json_extract(b.body,'$.retiredAt'),'')=''
 AND COALESCE(json_extract(b.body,'$.sessionId'),'')<>''
 AND COALESCE(json_extract(b.body,'$.sessionUid'),'')<>''
 AND NOT COALESCE(json_extract(b.body,'$.previousOwnerUnknown'),0)
 AND NOT EXISTS (SELECT 1 FROM internal_events WHERE status='dispatching'
   AND `+eventRecipientKind+`='issue' AND `+eventRecipientOwner+`=+b.owner_id)
 ORDER BY b.next_attempt_at,b.seq LIMIT 4`, now(), sessionNativeOwnerUnknown)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var candidates []eventCandidate
	for rows.Next() {
		candidate := eventCandidate{role: "issue"}
		if rows.Scan(&candidate.id) != nil {
			return nil
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

func (s *Server) reconcileIssueOwner(ctx, call context.Context, c *client.Client, b SessionBinding, spec resource.SessionSpec, found resource.Session, readErr error) string {
	var observed *resource.Session
	if readErr == nil && s.config.matchesSessionTools(b, spec) {
		observed = &found
	}
	switch action := s.store.recordIssueOwnerRecheck(ctx, b, spec, observed, nil); action {
	case "resume_unknown":
		result := resumeUnknownIssueOwner(call, c, b, spec, found.Metadata.Generation)
		var latest *resource.Session
		if issueOwnerRebuildResultEligible(result) {
			var read resource.Session
			if c.GetSession(call, bindingSessionRef(b), &read) == nil && s.config.matchesSessionTools(b, spec) {
				latest = &read
			}
		}
		return s.store.recordIssueOwnerRecheck(ctx, b, spec, latest, &result)
	case "resume_released":
		if resumed, err := resumeOriginalSession(call, c, bindingSessionRef(b), b, spec); err == nil {
			return s.store.recordIssueOwnerRecheck(ctx, b, spec, &resumed, nil)
		}
		return "blocked"
	case "close_rebuild", "finish_rebuild":
		return s.rebuildIssueOwner(ctx, call, c, b, spec, action)
	default:
		return action
	}
}

// A rebuild is admitted only from the persisted terminal resume result. The
// close intent is durable before any close RPC, and replacement commits only
// after the same native identity is observed offline.
func (s *Server) rebuildIssueOwner(ctx, call context.Context, c *client.Client, b SessionBinding, spec resource.SessionSpec, action string) string {
	stored, storedSpec, err := s.store.bindingSnapshot(ctx, b.ID)
	if err != nil || storageMatchesIssueRebuild(stored.SessionBinding, b) == false || !reflect.DeepEqual(storedSpec, spec) ||
		stored.IssueOwnerRebuild == nil || !issueOwnerRebuildEligible(stored.Retry) {
		return "blocked"
	}
	rebuild := *stored.IssueOwnerRebuild
	if rebuild.SessionID != b.SessionID || rebuild.SessionUID != b.SessionUID ||
		rebuild.SpecGeneration != stored.Retry.SpecGeneration {
		return "blocked"
	}
	var found resource.Session
	if err := c.GetSession(call, bindingSessionRef(b), &found); err != nil ||
		!bindingMatches(b, spec, found) || found.Metadata.Generation != rebuild.SpecGeneration {
		return "blocked"
	}
	candidate := func(observed resource.Session) bool {
		return rebuildSettlementMatches(rebuild, b, spec, observed)
	}
	if action == "finish_rebuild" {
		switch rebuild.CloseState {
		case issueRebuildCloseSent, issueRebuildCloseUnknown, issueRebuildCloseObserved:
		default:
			return "blocked"
		}
		if !candidate(found) {
			return "blocked"
		}
		return s.finishIssueOwnerRebuild(ctx, b, rebuild, found, spec)
	}
	if found.Status.State == "offline" {
		if !candidate(found) {
			return s.store.failIssueOwnerRebuild(ctx, b, rebuild)
		}
		return s.finishIssueOwnerRebuild(ctx, b, rebuild, found, spec)
	}
	if found.Status.State != "unknown" {
		return s.store.failIssueOwnerRebuild(ctx, b, rebuild)
	}
	if found.Metadata.ResourceVersion != rebuild.ExpectedVersion {
		if rebuild.CloseState == issueRebuildCloseSent || rebuild.CloseState == issueRebuildCloseUnknown {
			return "blocked"
		}
		return s.store.failIssueOwnerRebuild(ctx, b, rebuild)
	}
	var marked issueOwnerRebuild
	if marked, err = s.store.markIssueOwnerRebuildClose(ctx, b, rebuild); err != nil {
		return "blocked"
	}
	settled := func(observed resource.Session) bool {
		return rebuildSettlementMatches(marked, b, spec, observed)
	}
	var closed resource.Session
	if err = c.CloseSessionWithPrecondition(call, resource.SessionRef{SessionID: b.SessionID}, marked.ExpectedVersion, &closed); err != nil {
		code := errorCode(err)
		if code == "conflict" || code == "invalid_argument" || code == "not_found" {
			return s.store.failIssueOwnerRebuild(ctx, b, marked)
		}
		if s.store.markIssueOwnerRebuildUnknown(ctx, b, marked) != nil {
			return "blocked"
		}
		durable, _, err := s.store.bindingSnapshot(ctx, b.ID)
		if err != nil || durable.IssueOwnerRebuild == nil {
			return "blocked"
		}
		marked = *durable.IssueOwnerRebuild
		reconcile, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var observed resource.Session
		if c.GetSession(reconcile, bindingSessionRef(b), &observed) == nil && settled(observed) {
			return s.finishIssueOwnerRebuild(ctx, b, marked, observed, spec)
		}
		return "blocked"
	}
	if closed.Status.State != "offline" || !bindingMatches(b, spec, closed) ||
		closed.Metadata.ResourceVersion == "" || closed.Metadata.ResourceVersion == marked.ExpectedVersion {
		_ = s.store.markIssueOwnerRebuildUnknown(ctx, b, marked)
		return "blocked"
	}
	var readback resource.Session
	if err = c.GetSession(call, bindingSessionRef(b), &readback); err != nil || !settled(readback) {
		_ = s.store.markIssueOwnerRebuildUnknown(ctx, b, marked)
		return "blocked"
	}
	return s.finishIssueOwnerRebuild(ctx, b, marked, readback, spec)
}

func rebuildSettlementMatches(rebuild issueOwnerRebuild, b SessionBinding, spec resource.SessionSpec, session resource.Session) bool {
	if session.Status.State != "offline" || session.Metadata.ResourceVersion == "" ||
		!bindingMatches(b, spec, session) || session.Metadata.Generation != rebuild.SpecGeneration {
		return false
	}
	switch rebuild.CloseState {
	case issueRebuildCloseSent, issueRebuildCloseUnknown:
		return session.Metadata.ResourceVersion != rebuild.ExpectedVersion
	case issueRebuildCloseObserved:
		return rebuild.ClosedVersion != "" && session.Metadata.ResourceVersion == rebuild.ClosedVersion &&
			session.Status.Reason == resource.SessionReasonRecoveryMissing
	default:
		return false
	}
}

func storageMatchesIssueRebuild(current, expected SessionBinding) bool {
	return current.ID == expected.ID && current.Role == expected.Role && current.OwnerID == expected.OwnerID &&
		current.Generation == expected.Generation && current.SessionID == expected.SessionID &&
		current.SessionUID == expected.SessionUID && current.Namespace == expected.Namespace && current.Name == expected.Name
}

func (s *Server) finishIssueOwnerRebuild(ctx context.Context, b SessionBinding, rebuild issueOwnerRebuild, closed resource.Session, spec resource.SessionSpec) string {
	if err := s.store.finishIssueOwnerRebuild(ctx, b, rebuild, closed, spec); err != nil {
		return "blocked"
	}
	return "recovering"
}

func (s *Store) issueRebuildCurrent(ctx context.Context, tx *sql.Tx, b SessionBinding, rebuild issueOwnerRebuild) (issueOwnerRecheckState, error) {
	var current issueOwnerRecheckState
	err := readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE id=?", &current, b.ID)
	if err != nil || !current.recheckableIssueOwner() || !sameBinding(current.SessionBinding, b) ||
		!storageMatchesIssueRebuild(current.SessionBinding, b) || !issueOwnerRebuildEligible(current.Retry) ||
		current.IssueOwnerRebuild == nil || *current.IssueOwnerRebuild != rebuild {
		return current, problem("stale_binding", "Issue Session rebuild evidence changed")
	}
	issue, err := readIssue(ctx, tx, b.OwnerID)
	if err != nil || issue.SessionBindingID != b.ID {
		return current, problem("stale_binding", "Issue has a newer Session binding")
	}
	unsettled, err := hasUnsettledBindingInput(ctx, tx, current.SessionBinding)
	if err != nil || unsettled {
		return current, problem("stale_binding", "Issue input remains unsettled")
	}
	return current, nil
}

func (s *Store) markIssueOwnerRebuildClose(ctx context.Context, b SessionBinding, rebuild issueOwnerRebuild) (issueOwnerRebuild, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return rebuild, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := s.issueRebuildCurrent(ctx, tx, b, rebuild)
	if err != nil {
		return rebuild, err
	}
	next := *current.IssueOwnerRebuild
	next.CloseState, next.CloseSentAt = issueRebuildCloseSent, now()
	next.CloseAttempts++
	current.IssueOwnerRebuild = &next
	if err := saveBindingBody(ctx, tx, current.SessionBinding); err != nil {
		return rebuild, err
	}
	return next, tx.Commit()
}

func (s *Store) markIssueOwnerRebuildUnknown(ctx context.Context, b SessionBinding, rebuild issueOwnerRebuild) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := s.issueRebuildCurrent(ctx, tx, b, rebuild)
	if err != nil {
		return err
	}
	next := *current.IssueOwnerRebuild
	next.CloseState = issueRebuildCloseUnknown
	current.IssueOwnerRebuild = &next
	current.LastError, current.NextAttemptAt = sessionNativeOwnerUnknown, after(issueOwnerRecheckInterval)
	if err := saveBinding(ctx, tx, current.SessionBinding); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) failIssueOwnerRebuild(ctx context.Context, b SessionBinding, rebuild issueOwnerRebuild) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "blocked"
	}
	defer func() { _ = tx.Rollback() }()
	current, err := s.issueRebuildCurrent(ctx, tx, b, rebuild)
	if err != nil {
		return "blocked"
	}
	current.LastError, current.NextAttemptAt = sessionRebuildConflict, ""
	if saveBinding(ctx, tx, current.SessionBinding) != nil || tx.Commit() != nil {
		return "blocked"
	}
	return "blocked"
}

func (s *Store) finishIssueOwnerRebuild(ctx context.Context, b SessionBinding, rebuild issueOwnerRebuild, closed resource.Session, spec resource.SessionSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storageError()
	}
	defer func() { _ = tx.Rollback() }()
	current, err := s.issueRebuildCurrent(ctx, tx, b, rebuild)
	if err != nil {
		return err
	}
	if !rebuildSettlementMatches(rebuild, current.SessionBinding, spec, closed) {
		return problem("failed_precondition", "rebuilt Session close evidence does not match")
	}
	current.State, current.LastError, current.NextAttemptAt = "revoked", "", ""
	current.SessionID, current.SessionUID = closed.Status.SessionID, closed.Metadata.UID
	current.Close = &BindingClose{
		At: now(), ResourceVersion: closed.Metadata.ResourceVersion,
		Method: rebuildCloseMethod(rebuild), Reusable: false,
	}
	next := *current.IssueOwnerRebuild
	next.ClosedVersion = closed.Metadata.ResourceVersion
	current.IssueOwnerRebuild = &next
	replacement := Recovery{}
	if err := s.replaceBinding(ctx, tx, current.SessionBinding, &replacement); err != nil {
		return err
	}
	next.ReplacementSessionBindingID = replacement.ReplacementSessionBindingID
	current.IssueOwnerRebuild = &next
	if err := saveBindingBody(ctx, tx, current.SessionBinding); err != nil {
		return err
	}
	return tx.Commit()
}

func rebuildCloseMethod(rebuild issueOwnerRebuild) string {
	if rebuild.CloseState == issueRebuildCloseObserved {
		return resource.SessionReasonRecoveryMissing
	}
	return "conditional_close"
}

func resumeUnknownIssueOwner(ctx context.Context, c *client.Client, b SessionBinding, spec resource.SessionSpec, generation uint64) issueOwnerRetryResult {
	var resumed resource.Session
	if err := c.ResumeSession(ctx, bindingSessionRef(b), &resumed); err != nil {
		if operation, ok := errors.AsType[*runtime.OperationError](err); ok {
			outcome := issueOwnerRetryFailed
			if operation.Code == "outcome_unknown" {
				outcome = issueOwnerRetryUnconfirmed
			}
			return issueOwnerRetryResult{Outcome: outcome, ErrorCode: operation.Code, ErrorReason: operation.Reason}
		}
		return issueOwnerRetryResult{Outcome: issueOwnerRetryUnconfirmed, ErrorCode: "outcome_unknown", ErrorReason: "operation_unconfirmed"}
	}
	if resumed.Archived || resumed.Metadata.Generation != generation ||
		resumed.Status.AppliedGeneration != generation || !bindingMatches(b, spec, resumed) {
		return issueOwnerRetryResult{Outcome: issueOwnerRetryUnconfirmed, ErrorCode: "outcome_unknown", ErrorReason: "resume_response_unverified"}
	}
	return issueOwnerRetryResult{Outcome: issueOwnerRetryAccepted}
}

// The coordinator holds bindingOperations across this attempt. Revalidate in
// the store at both boundaries because Issue lifecycle changes need not take
// that lock. Keep the binding blocked during RPC so it cannot admit input.
func (s *Store) recordIssueOwnerRecheck(ctx context.Context, b SessionBinding, spec resource.SessionSpec, observed *resource.Session, result *issueOwnerRetryResult) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "blocked"
	}
	defer func() { _ = tx.Rollback() }()
	var stored issueOwnerRecheckState
	err = readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE id=?", &stored, b.ID)
	current := stored.SessionBinding
	if err != nil || !current.recheckableIssueOwner() || !sameBinding(current, b) ||
		current.SessionID != b.SessionID || current.SessionUID != b.SessionUID ||
		current.Namespace != b.Namespace || current.Name != b.Name {
		return "blocked"
	}
	issue, err := readIssue(ctx, tx, b.OwnerID)
	if err != nil || issue.SessionBindingID != b.ID {
		return "blocked"
	}
	currentSpec, err := readBindingSpec(ctx, tx, b.ID)
	if err != nil || !reflect.DeepEqual(currentSpec, spec) {
		return "blocked"
	}
	unsettled, err := hasUnsettledBindingInput(ctx, tx, b)
	if err != nil || unsettled {
		return "blocked"
	}

	patch := struct {
		State                string                  `json:"state"`
		LastError            string                  `json:"lastError"`
		NextAttemptAt        string                  `json:"nextAttemptAt"`
		PreviousOwnerUnknown bool                    `json:"previousOwnerUnknown,omitempty"`
		Proof                *issueOwnerResumeProof  `json:"issueOwnerResume,omitempty"`
		Retry                *issueOwnerUnknownRetry `json:"issueOwnerUnknownRetry,omitempty"`
		Rebuild              *issueOwnerRebuild      `json:"issueOwnerRebuild,omitempty"`
	}{State: current.State, LastError: current.LastError, NextAttemptAt: after(issueOwnerRecheckInterval)}
	action := "blocked"
	matched := observed != nil && !observed.Archived && observed.Metadata.ResourceVersion != "" && bindingMatches(current, spec, *observed)
	retry, rebuild := stored.Retry, stored.IssueOwnerRebuild
	if rebuild != nil {
		if rebuild.SessionID != current.SessionID || rebuild.SessionUID != current.SessionUID ||
			rebuild.SpecGeneration == 0 || rebuild.ExpectedVersion == "" {
			return "blocked"
		}
		patch.Rebuild = rebuild
		if matched && observed.Metadata.Generation != rebuild.SpecGeneration {
			matched = false
		}
		switch {
		case rebuild.ReplacementSessionBindingID != "":
			action = "blocked"
		case observed == nil:
			action = "blocked"
			patch.NextAttemptAt = after(issueOwnerRecheckInterval)
		case matched && observed.Status.State == "offline" &&
			rebuildSettlementMatches(*rebuild, current, spec, *observed):
			action = "finish_rebuild"
		case matched && observed.Status.State == "unknown" && observed.Metadata.ResourceVersion == rebuild.ExpectedVersion:
			action = "close_rebuild"
		case matched && observed.Status.State == "closing" &&
			(rebuild.CloseState == issueRebuildCloseSent || rebuild.CloseState == issueRebuildCloseUnknown):
			action = "blocked"
			patch.NextAttemptAt = after(issueOwnerRecheckInterval)
		default:
			patch.LastError, patch.NextAttemptAt = sessionRebuildConflict, ""
		}
		goto save
	}
	switch {
	case retry != nil && retry.Outcome != issueOwnerRetrySettled:
		if retry.SessionID != current.SessionID || retry.SessionUID != current.SessionUID {
			return "blocked"
		}
		switch {
		case retry.Outcome == issueOwnerRetryAttempted:
			if result == nil {
				result = &issueOwnerRetryResult{Outcome: issueOwnerRetryUnconfirmed, ErrorCode: "outcome_unknown", ErrorReason: "resume_interrupted"}
			}
			retry.issueOwnerRetryResult = *result
			patch.Retry = retry
			switch retry.Outcome {
			case issueOwnerRetryFailed:
				patch.LastError, patch.NextAttemptAt = sessionResumeFailed, ""
			case issueOwnerRetryUnconfirmed:
				patch.LastError, patch.NextAttemptAt = sessionResumeUnconfirmed, ""
			}
		case retry.Outcome == issueOwnerRetryAccepted && matched && ownedOnlineSession(*observed) &&
			observed.Metadata.ResourceVersion != retry.ObservedVersion && observed.Metadata.Generation == retry.SpecGeneration &&
			observed.Status.AppliedGeneration == retry.SpecGeneration:
			retry.Outcome = issueOwnerRetrySettled
			patch.Retry = retry
			patch.State, patch.LastError, patch.NextAttemptAt = "ready", "", ""
			patch.PreviousOwnerUnknown = true
			action = "ready"
		}
		if retry.Outcome == issueOwnerRetryFailed && issueOwnerRebuildEligible(retry) {
			switch {
			case observed == nil:
				patch.LastError, patch.NextAttemptAt = sessionNativeOwnerUnknown, after(issueOwnerRecheckInterval)
			case matched && observed.Metadata.Generation == retry.SpecGeneration &&
				observed.Status.State == "unknown" && observed.Metadata.ResourceVersion != "":
				patch.Rebuild = &issueOwnerRebuild{
					SessionID: current.SessionID, SessionUID: current.SessionUID,
					SpecGeneration: retry.SpecGeneration, ExpectedVersion: observed.Metadata.ResourceVersion,
					CloseState: issueRebuildCloseRequested,
				}
				patch.LastError, patch.NextAttemptAt = sessionNativeOwnerUnknown, after(issueOwnerRecheckInterval)
				action = "close_rebuild"
			case matched && observed.Metadata.Generation == retry.SpecGeneration &&
				observed.Status.State == "offline" && observed.Status.Reason == resource.SessionReasonRecoveryMissing &&
				observed.Metadata.ResourceVersion != "":
				patch.Rebuild = &issueOwnerRebuild{
					SessionID: current.SessionID, SessionUID: current.SessionUID,
					SpecGeneration: retry.SpecGeneration, ExpectedVersion: observed.Metadata.ResourceVersion,
					ClosedVersion: observed.Metadata.ResourceVersion, CloseState: issueRebuildCloseObserved,
				}
				patch.LastError, patch.NextAttemptAt = sessionNativeOwnerUnknown, ""
				action = "finish_rebuild"
			default:
				patch.LastError, patch.NextAttemptAt = sessionRebuildConflict, ""
			}
		}
	case result != nil:
		return "blocked"
	case matched:
		version := observed.Metadata.ResourceVersion
		proof := stored.Proof
		if retry == nil && observed.Status.State == "offline" &&
			observed.Status.Reason == resource.SessionReasonRecoveryMissing &&
			observed.Metadata.Generation != 0 {
			patch.Retry = &issueOwnerUnknownRetry{
				SessionID: current.SessionID, SessionUID: current.SessionUID,
				SpecGeneration: observed.Metadata.Generation, ObservedVersion: version,
				issueOwnerRetryResult: issueOwnerRetryResult{
					Outcome: issueOwnerRetryFailed, ErrorCode: "conflict", ErrorReason: resource.SessionReasonRecoveryMissing,
				},
			}
			patch.Rebuild = &issueOwnerRebuild{
				SessionID: current.SessionID, SessionUID: current.SessionUID,
				SpecGeneration: observed.Metadata.Generation, ExpectedVersion: version,
				ClosedVersion: version, CloseState: issueRebuildCloseObserved,
			}
			patch.LastError, patch.NextAttemptAt = sessionNativeOwnerUnknown, ""
			action = "finish_rebuild"
			break
		}
		if ownedOnlineSession(*observed) && proof.ReleaseVersion != "" && proof.ReleaseVersion != version &&
			proof.SessionID == current.SessionID && proof.SessionUID == current.SessionUID && proof.SpecGeneration == observed.Metadata.Generation {
			current.State, current.LastError, current.NextAttemptAt = "ready", "", ""
			if saveBinding(ctx, tx, current) == nil && tx.Commit() == nil {
				return "ready"
			}
			return "blocked"
		}
		if observed.Status.State == "offline" && observed.Status.Reason == resource.SessionReasonOwnerReleased && proof.ReleaseVersion != version {
			patch.Proof = &issueOwnerResumeProof{
				SessionID:      current.SessionID,
				SessionUID:     current.SessionUID,
				SpecGeneration: observed.Metadata.Generation,
				ReleaseVersion: version,
			}
			action = "resume_released"
		}
		if retry == nil && proof.ReleaseVersion == "" && observed.Status.State == "unknown" && observed.Metadata.Generation != 0 {
			patch.Retry = &issueOwnerUnknownRetry{
				SessionID:       current.SessionID,
				SessionUID:      current.SessionUID,
				SpecGeneration:  observed.Metadata.Generation,
				ObservedVersion: version,
			}
			patch.Retry.Outcome = issueOwnerRetryAttempted
			action = "resume_unknown"
		}
	}
	if patch.Retry != nil {
		patch.Retry.Classification = patch.Retry.classification()
	}
save:
	if putJSON(ctx, tx, `UPDATE session_bindings SET state=?2,next_attempt_at=?3,body=json_patch(body,json(?4)) WHERE id=?1`,
		patch, current.ID, patch.State, patch.NextAttemptAt) != nil || tx.Commit() != nil {
		return "blocked"
	}
	return action
}
