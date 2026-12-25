package server

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

// sessionpkg.BindingArchive belongs to one completion or follow-up and one binding.
// A replacement or a new turn must never inherit its receipt.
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
 AND EXISTS(SELECT 1 FROM issues WHERE id=session_bindings.owner_id AND body->>'$.status'='completed'
 AND NOT EXISTS(SELECT 1 FROM internal_events e WHERE e.receiver_kind='issue' AND e.receiver_id=issues.id
 AND e.sender_kind='core' AND e.kind='issue_completed' AND e.internal_info->>'$.afterRevision'=issues.body->>'$.revision'))`, eventID, bindingID, after(time.Second))
	return err
}

func recoverRetiredArchives(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive',
 json_object('operationId','retired:'||id,'expectedRevision',0,'nextAttemptAt',?))
 WHERE role IN ('issue','ticket') AND retired_reason='replaced' AND session_uid IS NOT NULL
 AND body->>'$.close.resourceVersion'<>''
 AND json_type(body,'$.archive') IS NULL
 AND coalesce(body->>'$.lastError','') NOT IN ('session_archived','archive_obsolete')`, model.Now())
	return err
}

type archiveDecision int

const (
	archiveObsolete archiveDecision = iota
	archiveWaiting
	archiveReady
)

func (s *Store) archiveDecision(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (archiveDecision, error) {
	var target, outbox, reused bool
	err := tx.QueryRowContext(ctx, `SELECT
 CASE WHEN retired_at IS NOT NULL THEN NOT ?7 WHEN role='issue' THEN
  EXISTS(SELECT 1 FROM issues WHERE id=b.owner_id AND body->>'$.status'='completed' AND body->>'$.revision'=?4)
 WHEN role='ticket' THEN EXISTS(SELECT 1 FROM tickets WHERE id=b.owner_id AND issue_id=b.body->>'$.issueId'
   AND body->>'$.revision'=?4 AND body->>'$.status' IN ('completed','canceled')
   AND (NOT ?7 OR `+ticketBindingID+`=b.id))
 ELSE 0 END,
 (retired_at IS NULL AND role='issue' AND EXISTS(SELECT 1 FROM outbox WHERE author_kind='issue' AND author_id=b.owner_id
  AND (status='pending' OR receipt->>'$.retryAt' IS NOT NULL))),
 EXISTS(SELECT 1 FROM session_bindings other WHERE other.id<>b.id AND other.retired_at IS NULL
  AND (other.session_uid=b.session_uid OR other.session_id=b.session_id))
 FROM session_bindings b WHERE id=?1 AND body->>'$.archive.operationId'=?2 AND session_uid IS nullif(?3,'')
 AND generation=?5 AND coalesce(retired_at,'')=?6`,
		b.ID, b.Archive.OperationID, b.SessionUID, b.Archive.ExpectedRevision, b.Generation, b.RetiredAt, b.Archive.RequireStopped).Scan(&target, &outbox, &reused)
	if errors.Is(err, sql.ErrNoRows) {
		return archiveObsolete, nil
	}
	if err != nil {
		return archiveWaiting, err
	}
	if !target || reused {
		return archiveObsolete, nil
	}
	if outbox {
		return archiveWaiting, nil
	}
	if b.RetiredAt != "" {
		return archiveReady, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+internalEventColumns+` FROM internal_events
 WHERE receiver_kind=? AND receiver_id=? AND delivery_status IN ('pending','dispatching') AND kind<>?`,
		b.Role, b.EventRecipientID(), sessionHandoffKind)
	if err != nil {
		return archiveWaiting, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item internalEvent
		var at string
		if err := scanInternalEvent(rows, &item, &at); err != nil {
			return archiveWaiting, err
		}
		if valid, err := s.prepareEvent(ctx, tx, b, &item); valid || err != nil {
			return archiveWaiting, err
		}
	}
	return archiveReady, rows.Err()
}

func (s *Store) checkArchive(ctx context.Context, b sessionpkg.SessionBinding) (archiveDecision, error) {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return archiveWaiting, err
	}
	defer func() { _ = tx.Rollback() }()
	return s.archiveDecision(ctx, tx, b)
}

// coordinateBinding holds the binding reservation across stop, preparation,
// dispatch and archive. Chat also takes the Session UID reservation.
func (s *Server) archiveBinding(ctx, call context.Context, b sessionpkg.SessionBinding, spec resource.SessionSpec) bool {
	decision, err := s.store.checkArchive(ctx, b)
	if err != nil || decision != archiveReady {
		s.store.settleArchiveDecision(ctx, b, decision, err)
		return false
	}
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
	if archiveUIDChanged(b, found) {
		s.store.settleArchiveDecision(ctx, b, archiveObsolete, nil)
		return false
	}
	if !sessionpkg.BindingMatches(b, spec, found) {
		s.store.deferArchive(ctx, b, "session_configuration_conflict")
		return true
	}
	unlock, locked := s.store.trySessionLifecycle(found.Metadata.UID)
	if !locked {
		return false
	}
	defer unlock()
	if b.SessionUID == "" {
		result, err := s.store.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.sessionId',?1,'$.sessionUid',?2)
 WHERE id=?3 AND session_uid IS NULL AND body->>'$.archive.operationId'=?4
 AND NOT EXISTS(SELECT 1 FROM session_bindings WHERE session_uid=?2 OR session_id=?1)`,
			found.Status.SessionID, found.Metadata.UID, b.ID, b.Archive.OperationID)
		if err != nil {
			return true
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			if err == nil {
				s.store.settleArchiveDecision(ctx, b, archiveObsolete, nil)
			}
			return false
		}
		b.SessionID, b.SessionUID = found.Status.SessionID, found.Metadata.UID
	}
	ref := bindingSessionRef(b)
	if err := c.GetSession(call, ref, &found); err != nil {
		s.store.deferArchive(ctx, b, "archive_target_unconfirmed")
		return true
	}
	if archiveUIDChanged(b, found) {
		s.store.settleArchiveDecision(ctx, b, archiveObsolete, nil)
		return false
	}
	if !sessionpkg.BindingMatches(b, spec, found) {
		s.store.deferArchive(ctx, b, "session_configuration_conflict")
		return true
	}
	decision, err = s.store.checkArchive(ctx, b)
	if err != nil || decision != archiveReady {
		s.store.settleArchiveDecision(ctx, b, decision, err)
		return false
	}
	if !found.Spec.Archived {
		// Only MASS can check foreground, background and input admission
		// together. An unknown projection alone does not imply busy work.
		if (b.Archive.RequireStopped || b.Stop != nil && b.Stop.Status != "observed") &&
			found.Status.State != "idle" && found.Status.State != "offline" {
			s.store.deferArchive(ctx, b, "stop_unconfirmed")
			return true
		}
		if err := c.ArchiveSession(call, ref, nil); err != nil {
			s.store.deferArchive(ctx, b, errorCode(err))
			return true
		}
		if c.GetSession(call, ref, &found) != nil || !found.Spec.Archived || !sessionpkg.BindingMatches(b, spec, found) {
			s.store.deferArchive(ctx, b, "archive_unconfirmed")
			return true
		}
	}
	s.store.finishArchive(ctx, b, string(found.Status.State))
	return true
}

func archiveUIDChanged(b sessionpkg.SessionBinding, found resource.Session) bool {
	return b.SessionUID != "" && found.Metadata.UID != "" && b.SessionUID != found.Metadata.UID && b.SessionID == found.Status.SessionID
}

func (s *Store) settleArchiveDecision(ctx context.Context, b sessionpkg.SessionBinding, decision archiveDecision, err error) {
	if err != nil || decision == archiveWaiting {
		s.deferArchive(ctx, b, "awaiting_settlement")
		return
	}
	if b.Archive.RequireStopped {
		s.deferArchive(ctx, b, "archive_target_changed")
		return
	}
	_, _ = s.database().ExecContext(ctx, `UPDATE session_bindings SET body=CASE WHEN retired_at IS NULL THEN json_remove(body,'$.archive')
 ELSE json_set(json_remove(body,'$.archive'),'$.lastError','archive_obsolete') END
 WHERE id=? AND body->>'$.archive.operationId'=? AND session_uid IS nullif(?,'') AND coalesce(retired_at,'')=?`,
		b.ID, b.Archive.OperationID, b.SessionUID, b.RetiredAt)
}

func (s *Store) deferArchive(ctx context.Context, b sessionpkg.SessionBinding, reason string) {
	if !diagnosticToken.MatchString(reason) {
		reason = "unavailable"
	}
	_, _ = s.database().ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive.nextAttemptAt',?,'$.archive.lastError',?)
 WHERE id=? AND body->>'$.archive.operationId'=? AND session_uid IS nullif(?,'') AND coalesce(retired_at,'')=?`,
		after(time.Second), reason, b.ID, b.Archive.OperationID, b.SessionUID, b.RetiredAt)
}

func (s *Store) finishArchive(ctx context.Context, b sessionpkg.SessionBinding, observedState string) {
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
	decision, err := s.archiveDecision(ctx, tx, b)
	if err != nil || decision != archiveReady {
		return
	}
	current.Archive = nil
	current.LastError = "session_archived"
	if b.Archive.RequireStopped && current.Stop != nil && current.Stop.Status == "unknown" {
		current.Stop.ObservationGap = stopQuiescent
		current.Stop.SessionState = observedState
	}
	if current.Role == "issue" && current.RetiredAt == "" {
		current.State, current.NextAttemptAt = "pending", after(2*time.Second)
	}
	if saveBinding(ctx, tx, current) == nil {
		_ = tx.Commit()
	}
}
