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
	if !s.store.recordIssueOwnerRecheck(ctx, b, spec, false) {
		return "blocked"
	}
	if readErr != nil || found.Archived || found.Status.State != "offline" || found.Status.Reason != resource.SessionReasonOwnerReleased ||
		!bindingMatches(b, spec, found) || !s.config.matchesSessionTools(b, spec) {
		return "blocked"
	}
	if resumed, err := resumeOriginalSession(call, c, bindingSessionRef(b), b, spec); err != nil || resumed.Archived {
		return "blocked"
	}
	if !s.store.recordIssueOwnerRecheck(ctx, b, spec, true) {
		return "blocked"
	}
	return "ready"
}

// The coordinator holds bindingOperations across this attempt. Revalidate in
// the store at both boundaries because Issue lifecycle changes need not take
// that lock. Keep the binding blocked during RPC so it cannot admit input.
func (s *Store) recordIssueOwnerRecheck(ctx context.Context, b SessionBinding, spec resource.SessionSpec, ready bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil || !current.recheckableIssueOwner() || !sameBinding(current, b) ||
		current.SessionID != b.SessionID || current.SessionUID != b.SessionUID ||
		current.Namespace != b.Namespace || current.Name != b.Name {
		return false
	}
	issue, err := readIssue(ctx, tx, b.OwnerID)
	if err != nil || issue.SessionBindingID != b.ID {
		return false
	}
	currentSpec, err := readBindingSpec(ctx, tx, b.ID)
	if err != nil || !reflect.DeepEqual(currentSpec, spec) {
		return false
	}
	unsettled, err := hasUnsettledBindingInput(ctx, tx, b)
	if err != nil || unsettled {
		return false
	}
	if ready {
		current.State, current.LastError, current.NextAttemptAt = "ready", "", ""
	} else {
		current.NextAttemptAt = after(issueOwnerRecheckInterval)
	}
	return saveBinding(ctx, tx, current) == nil && tx.Commit() == nil
}
