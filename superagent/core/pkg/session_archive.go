package core

import (
	"context"
	"database/sql"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
)

// BindingArchive belongs to one completion or follow-up and one binding.
// A replacement or a new turn must never inherit its receipt.
type BindingArchive struct {
	OperationID      string `json:"operationId"`
	ExpectedRevision int    `json:"expectedRevision"`
	NextAttemptAt    string `json:"nextAttemptAt"`
	LastError        string `json:"lastError,omitempty"`
}

func scheduleIssueArchives(ctx context.Context, tx *sql.Tx, issue Issue, eventID string) error {
	// Give the caller time to consume the tool result. MASS checks for active
	// work at Archive admission, including work that started after our read.
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive',
 json_object('operationId',?1||':'||id,'expectedRevision',CASE role WHEN 'issue' THEN ?2
 ELSE (SELECT body->>'$.revision' FROM tickets WHERE id=owner_id) END,'nextAttemptAt',?3))
 WHERE (role='issue' AND owner_id=?4 OR role='ticket' AND owner_id IN (SELECT id FROM tickets WHERE issue_id=?4))
 AND (session_uid IS NOT NULL OR body->>'$.preparationStarted')`, eventID, issue.Revision, after(time.Second), issue.ID)
	return err
}

func cancelArchive(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_remove(body,'$.archive') WHERE id=? AND retired_at IS NULL`, id)
	return err
}

type archiveExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Re-arm in the transaction that confirms delivery, including history
// reconciliation. Direct chat holds the UID reservation through its RPC.
func scheduleFollowupArchive(ctx context.Context, db archiveExecutor, bindingID, eventID string) error {
	_, err := db.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive',
 json_object('operationId',?1||':'||id,'expectedRevision',(SELECT body->>'$.revision' FROM issues WHERE id=session_bindings.owner_id),
 'nextAttemptAt',?3))
 WHERE role='issue' AND id=?2 AND retired_at IS NULL
 AND EXISTS(SELECT 1 FROM issues WHERE id=session_bindings.owner_id AND body->>'$.status'='completed')`, eventID, bindingID, after(time.Second))
	return err
}

func (s *Store) archiveReady(ctx context.Context, b SessionBinding) (bool, error) {
	var ready bool
	err := s.database().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_bindings b WHERE id=?1
 AND body->>'$.archive.operationId'=?2 AND session_uid IS ?3
 AND (retired_at IS NOT NULL OR (
  NOT EXISTS(SELECT 1 FROM internal_events WHERE receiver_kind=b.role AND receiver_id=b.owner_id
   AND delivery_status IN ('pending','dispatching'))
  AND CASE role WHEN 'issue' THEN
   EXISTS(SELECT 1 FROM issues WHERE id=b.owner_id AND body->>'$.status'='completed' AND body->>'$.revision'=?4)
   AND NOT EXISTS(SELECT 1 FROM outbox WHERE author_kind='issue' AND author_id=b.owner_id
    AND (status='pending' OR receipt->>'$.retryAt' IS NOT NULL))
  WHEN 'ticket' THEN EXISTS(SELECT 1 FROM tickets WHERE id=b.owner_id AND body->>'$.revision'=?4
    AND body->>'$.status' IN ('completed','canceled')) END)))`,
		b.ID, b.Archive.OperationID, b.SessionUID, b.Archive.ExpectedRevision).Scan(&ready)
	return ready, err
}

// coordinateBinding holds the binding reservation across stop, preparation,
// dispatch and archive. Chat also takes the Session UID reservation.
func (s *Server) archiveBinding(ctx, call context.Context, b SessionBinding, spec resource.SessionSpec) bool {
	c, err := s.massClient()
	if err != nil {
		s.store.deferArchive(ctx, b, "massd_configuration_invalid")
		return true
	}
	defer func() { _ = c.Close() }()
	var found resource.Session
	if err := c.GetSession(call, bindingSessionRef(b), &found); err != nil {
		s.store.deferArchive(ctx, b, errorCode(err))
		return true
	}
	if !bindingMatches(b, spec, found) {
		s.store.deferArchive(ctx, b, "session_configuration_conflict")
		return true
	}
	if b.SessionUID == "" {
		// A Create response may have been lost while the Ticket was completed.
		_, err = s.store.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.sessionId',?,'$.sessionUid',?)
   WHERE id=? AND session_uid IS NULL AND body->>'$.archive.operationId'=?`,
			found.Status.SessionID, found.Metadata.UID, b.ID, b.Archive.OperationID)
		if err != nil {
			return true
		}
		b.SessionID, b.SessionUID = found.Status.SessionID, found.Metadata.UID
	}
	if _, busy := s.store.sessionInputs.LoadOrStore(b.SessionUID, struct{}{}); busy {
		return true
	}
	defer s.store.sessionInputs.Delete(b.SessionUID)
	ready, err := s.store.archiveReady(ctx, b)
	if err != nil || !ready {
		s.store.deferArchive(ctx, b, "awaiting_settlement")
		return false
	}
	if !found.Spec.Archived {
		// Only MASS can check foreground, background and input admission
		// together. An unknown projection alone does not imply busy work.
		if b.Stop != nil && b.Stop.Status != "observed" && found.Status.State != "idle" && found.Status.State != "offline" {
			s.store.deferArchive(ctx, b, "stop_unconfirmed")
			return true
		}
		var result resource.Session
		if err := c.ArchiveSession(call, bindingSessionRef(b), &result); err != nil {
			s.store.deferArchive(ctx, b, errorCode(err))
			return true
		}
		if !result.Spec.Archived || !bindingMatches(b, spec, result) {
			s.store.deferArchive(ctx, b, "archive_unconfirmed")
			return true
		}
	}
	s.store.finishArchive(ctx, b)
	return true
}

func (s *Store) deferArchive(ctx context.Context, b SessionBinding, reason string) {
	if !diagnosticToken.MatchString(reason) {
		reason = "unavailable"
	}
	_, _ = s.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive.nextAttemptAt',?,'$.archive.lastError',?)
 WHERE id=? AND body->>'$.archive.operationId'=?`, after(time.Second), reason, b.ID, b.Archive.OperationID)
}

func (s *Store) finishArchive(ctx context.Context, b SessionBinding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	current, err := readBindingByID(ctx, tx, b.ID)
	if err != nil || current.Archive == nil || current.Archive.OperationID != b.Archive.OperationID || !sameBinding(current, b) {
		return
	}
	current.Archive = nil
	current.LastError = "session_archived"
	if current.Role == "issue" && current.RetiredAt == "" {
		current.State, current.NextAttemptAt = "pending", after(2*time.Second)
	}
	if saveBinding(ctx, tx, current) == nil {
		_ = tx.Commit()
	}
}
