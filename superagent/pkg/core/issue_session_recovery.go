package core

import (
	"context"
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
		return s.store.recordIssueOwnerRecheck(ctx, b, spec, nil, &result)
	case "resume_released":
		if resumed, err := resumeOriginalSession(call, c, bindingSessionRef(b), b, spec); err == nil {
			return s.store.recordIssueOwnerRecheck(ctx, b, spec, &resumed, nil)
		}
		return "blocked"
	default:
		return action
	}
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
	}{State: current.State, LastError: current.LastError, NextAttemptAt: after(issueOwnerRecheckInterval)}
	action := "blocked"
	matched := observed != nil && !observed.Archived && observed.Metadata.ResourceVersion != "" && bindingMatches(current, spec, *observed)
	retry := stored.Retry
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
	case result != nil:
		return "blocked"
	case matched:
		version := observed.Metadata.ResourceVersion
		proof := stored.Proof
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
	if putJSON(ctx, tx, `UPDATE session_bindings SET state=?2,next_attempt_at=?3,body=json_patch(body,json(?4)) WHERE id=?1`,
		patch, current.ID, patch.State, patch.NextAttemptAt) != nil || tx.Commit() != nil {
		return "blocked"
	}
	return action
}
