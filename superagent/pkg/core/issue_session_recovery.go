package core

import (
	"context"
	"reflect"
	"time"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const (
	sessionNativeOwnerUnknown = "session_native_owner_unknown"
	issueOwnerRecheckInterval = 2 * time.Second
)

type issueOwnerResumeProof struct {
	SessionID      string `json:"sessionId"`
	SessionUID     string `json:"sessionUid"`
	SpecGeneration uint64 `json:"specGeneration"`
	ReleaseVersion string `json:"releaseVersion"`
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

func (s *Server) reconcileReleasedIssueOwner(ctx, call context.Context, c *client.Client, b SessionBinding, spec resource.SessionSpec, found resource.Session, readErr error) string {
	var observed *resource.Session
	if readErr == nil && s.config.matchesSessionTools(b, spec) {
		observed = &found
	}
	action := s.store.recordIssueOwnerRecheck(ctx, b, spec, observed)
	if action != "resume" {
		return action
	}
	if resumed, err := resumeOriginalSession(call, c, bindingSessionRef(b), b, spec); err == nil {
		return s.store.recordIssueOwnerRecheck(ctx, b, spec, &resumed)
	}
	return "blocked"
}

// The coordinator holds bindingOperations across this attempt. Revalidate in
// the store at both boundaries because Issue lifecycle changes need not take
// that lock. Keep the binding blocked during RPC so it cannot admit input.
func (s *Store) recordIssueOwnerRecheck(ctx context.Context, b SessionBinding, spec resource.SessionSpec, observed *resource.Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "blocked"
	}
	defer func() { _ = tx.Rollback() }()
	var stored struct {
		SessionBinding
		Proof issueOwnerResumeProof `json:"issueOwnerResume"`
	}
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
		NextAttemptAt string                 `json:"nextAttemptAt"`
		Proof         *issueOwnerResumeProof `json:"issueOwnerResume,omitempty"`
	}{NextAttemptAt: after(issueOwnerRecheckInterval)}
	action := "blocked"
	if observed != nil && !observed.Archived && observed.Metadata.ResourceVersion != "" && bindingMatches(current, spec, *observed) {
		version := observed.Metadata.ResourceVersion
		proof := stored.Proof
		if ownedOnlineSession(*observed) && proof.ReleaseVersion != "" && proof.ReleaseVersion != version &&
			proof.SessionID == current.SessionID && proof.SessionUID == current.SessionUID && proof.SpecGeneration == observed.Metadata.Generation {
			current.State, current.LastError, current.NextAttemptAt = "ready", "", ""
			if saveBinding(ctx, tx, current) == nil && tx.Commit() == nil {
				s.queueReadySessionTitle(current)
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
			action = "resume"
		}
	}
	if putJSON(ctx, tx, `UPDATE session_bindings SET next_attempt_at=?2,body=json_patch(body,json(?3)) WHERE id=?1`,
		patch, current.ID, patch.NextAttemptAt) != nil || tx.Commit() != nil {
		return "blocked"
	}
	return action
}
