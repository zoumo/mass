package issue

import (
	"context"
	"database/sql"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func after(d time.Duration) string {
	return time.Now().UTC().Add(d).Format("2006-01-02T15:04:05.000000000Z")
}

// ScheduleArchives arms the Issue and all of its active Ticket bindings in the
// same transaction that records the terminal Issue decision.
func ScheduleArchives(ctx context.Context, tx *sql.Tx, value Issue, eventID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive',
 json_object('operationId',?1||':'||id,'expectedRevision',CASE role WHEN 'issue' THEN ?2
 ELSE (SELECT revision FROM work_items WHERE type='ticket' AND id=owner_id) END,'nextAttemptAt',?3))
 WHERE (role='issue' AND owner_id=?4 OR role='ticket' AND owner_id IN (SELECT id FROM work_items WHERE type='ticket' AND parent_id=?4))
 AND NOT coalesce(body->>'$.archive.requireStopped',0)
 AND (session_uid IS NOT NULL OR body->>'$.preparationStarted')`, eventID, value.Revision, after(time.Second), value.ID)
	return err
}

// CancelArchive removes the pending archive receipt for a current binding.
func CancelArchive(ctx context.Context, tx *sql.Tx, bindingID string) error {
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_bindings
 WHERE id=? AND retired_at IS NULL AND body->>'$.archive.requireStopped'=1)`, bindingID).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return model.Problem("failed_precondition", "Ticket Session stop and archive have not settled")
	}
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_remove(body,'$.archive') WHERE id=? AND retired_at IS NULL`, bindingID)
	return err
}
