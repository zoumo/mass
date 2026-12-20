package delivery

import (
	"context"
	"database/sql"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const recordedReplyProjection = `CASE WHEN body->>'$.inReplyToOutboxId' IS NOT NULL
 THEN json_object('outboxId',body->>'$.inReplyToOutboxId') END`

func validateReplyReference(ctx context.Context, tx *sql.Tx, m model.Message) error {
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outbox o
 JOIN trigger_messages origin ON origin.id=o.message_id
 WHERE o.id=? AND o.status='sent' AND origin.source=? AND origin.account_id=? AND origin.thread_id=?)`,
		m.InReplyToOutboxID, m.Source, m.AccountID, m.ThreadID).Scan(&valid)
	if err != nil {
		return storageError()
	}
	if !valid {
		return model.Problem("failed_precondition", "inReplyToOutboxId must refer to a sent Outbox item in the Message account and Thread")
	}
	return nil
}
