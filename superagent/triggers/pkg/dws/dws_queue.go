package dws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	_ "embed"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
	"github.com/zoumo/mass/superagent/triggers/pkg/dws/internal/queueent"
	"github.com/zoumo/mass/superagent/triggers/pkg/dws/internal/queueent/submission"
)

const dwsDatabaseApplicationID = 0x44575354 // DWST

//go:embed schema/v6.sql
var dwsQueueSchema string

var errDWSQueueConflict = errors.New("pending_message_conflict")

type dwsQueueItem struct {
	sequence   int64
	observedAt time.Time
	submission queuedSubmission
}

type dwsQueue struct {
	db        *sql.DB
	client    *queueent.Client
	accountID string
}

func dwsDatabaseIdentity(c dwsConfig) triggerdb.Identity {
	return triggerdb.Identity{
		ApplicationID: dwsDatabaseApplicationID, Version: 6,
		Source: c.Source, AccountID: c.AccountID,
	}
}

func openDWSQueue(ctx context.Context, c dwsConfig) (dwsQueue, func(), error) {
	db, closeDB, err := triggerdb.Open(ctx, c.DatabasePath, dwsDatabaseIdentity(c), dwsQueueSchema)
	if err != nil {
		return dwsQueue{}, nil, err
	}
	return newDWSQueue(db, c.AccountID), closeDB, nil
}

func newDWSQueue(db *sql.DB, accountID string) dwsQueue {
	// triggerdb owns the connection and closes it before releasing the lock.
	driver := entsql.OpenDB(dialect.SQLite, db)
	return dwsQueue{db: db, client: queueent.NewClient(queueent.Driver(driver)), accountID: accountID}
}

const rejectedSubmission = "failure IS NOT NULL AND failure NOT IN ('outbound_echo','released')"

func (q dwsQueue) rejected(ctx context.Context, messageID string) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	var rejected bool
	err := q.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM dws_submissions WHERE account_id=? AND native_message_id=? AND `+rejectedSubmission+`)`,
		q.accountID, messageID).Scan(&rejected)
	return rejected, err
}

// Read both status counts in one SQLite snapshot.
func (q dwsQueue) counts(ctx context.Context) (pending, failed int, err error) {
	ctx = context.WithoutCancel(ctx)
	err = q.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM dws_submissions WHERE failure IS NULL),
		(SELECT count(*) FROM dws_submissions WHERE `+rejectedSubmission+`)`).
		Scan(&pending, &failed)
	return pending, failed, err
}

// Queue transactions run to completion during Trigger shutdown.
func (q dwsQueue) transaction(ctx context.Context, apply func(*queueent.SubmissionClient) error) error {
	ctx = context.WithoutCancel(ctx)
	tx, err := q.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := apply(tx.Submission); err != nil {
		return err
	}
	return tx.Commit()
}

func (q dwsQueue) enqueue(ctx context.Context, s queuedSubmission, observedAt time.Time) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	payload, err := json.Marshal(s)
	if err != nil {
		return false, err
	}
	digest, err := dwsInputDigest(s)
	if err != nil {
		return false, err
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var storedDigest []byte
	err = tx.QueryRowContext(ctx, `SELECT input_digest FROM dws_forwarded_messages
		WHERE native_message_id=?`, s.Message.SourceMessageID).Scan(&storedDigest)
	if err == nil {
		if !bytes.Equal(storedDigest, digest) {
			return false, errDWSQueueConflict
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	var storedPayload []byte
	err = tx.QueryRowContext(ctx, `SELECT payload FROM dws_submissions
		WHERE account_id=? AND native_message_id=?`, q.accountID, s.Message.SourceMessageID).Scan(&storedPayload)
	if err == nil {
		stored, err := decodeQueuedSubmission(storedPayload)
		if err != nil {
			return false, err
		}
		original, err := dwsInputDigest(stored)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(original, digest) {
			return false, errDWSQueueConflict
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	_, err = tx.ExecContext(ctx, `INSERT INTO dws_submissions
		(account_id, native_message_id, observed_at, payload) VALUES (?,?,?,?)`,
		q.accountID, s.Message.SourceMessageID, observedAt.UTC().Format(time.RFC3339Nano), payload)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func dwsInputDigest(input queuedSubmission) ([]byte, error) {
	// The original input defines a replay. Matching and delivery decisions can change while it is queued.
	input.Message.Meta = nil
	input.Message.ThreadID = ""
	input.RootMessageID = ""
	input.ReleaseReason = ""
	input.Prepared = false
	input.QuoteVerified = false
	input.InReplyToOutboxID = ""
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	return digest[:], nil
}

func (q dwsQueue) forwarded(ctx context.Context, ref nativeMessageRef, includeRoot bool) (discussionThread, error) {
	ctx = context.WithoutCancel(ctx)
	var thread discussionThread
	err := q.db.QueryRowContext(ctx, `SELECT root_message_id, thread_id FROM dws_forwarded_messages
		WHERE conversation_id=? AND native_message_id=?`, ref.ConversationID, ref.MessageID).Scan(&thread.rootID, &thread.id)
	if errors.Is(err, sql.ErrNoRows) && includeRoot {
		err = q.db.QueryRowContext(ctx, `SELECT root_message_id, thread_id FROM dws_forwarded_messages
			WHERE conversation_id=? AND root_message_id=? LIMIT 1`, ref.ConversationID, ref.MessageID).Scan(&thread.rootID, &thread.id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return discussionThread{}, nil
	}
	return thread, err
}

func (q dwsQueue) pendingParent(ctx context.Context, ref nativeMessageRef, sequence int64) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	var payload []byte
	var parentSequence int64
	err := q.db.QueryRowContext(ctx, `SELECT sequence, payload FROM dws_submissions
		WHERE account_id=? AND native_message_id=? AND failure IS NULL AND NOT EXISTS (
			SELECT 1 FROM dws_forwarded_messages WHERE conversation_id=? AND
				(native_message_id=? OR root_message_id=?)
		)`, q.accountID, ref.MessageID, ref.ConversationID, ref.MessageID, ref.MessageID).Scan(&parentSequence, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	parent, err := decodeQueuedSubmission(payload)
	if err != nil || parent.ConversationID != ref.ConversationID {
		return false, err
	}
	// An earlier parent may itself be waiting. A later parent is safe to wait
	// for only when its admission decision does not depend on another quote.
	return parentSequence < sequence || (parentSequence > sequence && (parent.Quote == nil || parent.Prepared)), nil
}

const dwsQueueReadLimit = 16

func (q dwsQueue) pending(ctx context.Context, after int64) ([]dwsQueueItem, error) {
	ctx = context.WithoutCancel(ctx)
	rows, err := q.client.Submission.Query().
		Where(submission.FailureIsNil(), submission.IDGT(after)).
		Order(submission.ByID()).
		Limit(dwsQueueReadLimit).
		Select(submission.FieldID, submission.FieldObservedAt, submission.FieldPayload).
		All(ctx)
	if err != nil {
		return nil, err
	}
	var items []dwsQueueItem
	for _, row := range rows {
		item, err := decodeDWSQueueItem(row.ID, row.ObservedAt, row.Payload)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func decodeDWSQueueItem(sequence int64, observedAt string, payload []byte) (dwsQueueItem, error) {
	at, err := time.Parse(time.RFC3339Nano, observedAt)
	if err != nil {
		return dwsQueueItem{}, err
	}
	s, err := decodeQueuedSubmission(payload)
	return dwsQueueItem{sequence: sequence, observedAt: at, submission: s}, err
}

func (q dwsQueue) prepare(ctx context.Context, item dwsQueueItem, thread discussionThread, outboxID string) (queuedSubmission, error) {
	ctx = context.WithoutCancel(ctx)
	s := item.submission
	if s.Prepared {
		return s, nil
	}
	s.Prepared = true
	s.Message.ThreadID = thread.id
	s.RootMessageID = thread.rootID
	s.QuoteVerified = thread.quoteVerified
	s.InReplyToOutboxID = outboxID
	payload, err := json.Marshal(s)
	if err != nil {
		return s, err
	}
	err = q.client.Submission.Update().
		Where(submission.IDEQ(item.sequence), submission.FailureIsNil()).
		SetPayload(payload).
		Exec(ctx)
	return s, err
}

func (item dwsQueueItem) classify(evidence *sendEvidenceStore) (string, string) {
	s := item.submission
	if s.Prepared {
		return "ready", s.InReplyToOutboxID
	}
	ref := nativeMessageRef{ConversationID: s.ConversationID, MessageID: s.Message.SourceMessageID}
	a, unresolved := evidence.match(ref, item.observedAt)
	if a.OutboxID != "" {
		return "outbound_echo", a.OutboxID
	}
	if s.ReleaseReason != "" {
		return "released", ""
	}
	if s.SelfSent && unresolved {
		return "held", ""
	}
	if s.Quote != nil {
		a, unresolved = evidence.match(*s.Quote, item.observedAt)
		if a.Settled {
			return "quoted_reply", a.OutboxID
		}
		if unresolved || a.OutboxID != "" {
			return "held", a.OutboxID
		}
	}
	return "ready", ""
}

func (q dwsQueue) finish(ctx context.Context, sequence int64, failure string) error {
	ctx = context.WithoutCancel(ctx)
	var rows int
	var err error
	if failure == "" {
		rows, err = q.client.Submission.Delete().
			Where(submission.IDEQ(sequence), submission.FailureIsNil()).
			Exec(ctx)
	} else {
		rows, err = q.client.Submission.Update().
			Where(submission.IDEQ(sequence), submission.FailureIsNil()).
			SetFailure(failure).
			Save(ctx)
	}
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("DWS queue head changed")
	}
	return nil
}

// confirmForwarded commits the success index and the queue disposition together.
func (q dwsQueue) confirmForwarded(ctx context.Context, item dwsQueueItem, confirmedAt time.Time) error {
	ctx = context.WithoutCancel(ctx)
	s := item.submission
	digest, err := dwsInputDigest(s)
	if err != nil {
		return err
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO dws_forwarded_messages
		(conversation_id, native_message_id, root_message_id, thread_id, confirmed_at, input_digest)
		VALUES (?,?,?,?,?,?)`, s.ConversationID, s.Message.SourceMessageID, s.RootMessageID,
		s.Message.ThreadID, confirmedAt.UTC().Format(time.RFC3339Nano), digest)
	if err != nil {
		return err
	}
	query := `DELETE FROM dws_submissions WHERE sequence=? AND failure IS NULL`
	if s.ReleaseReason != "" {
		query = `UPDATE dws_submissions SET failure='released' WHERE sequence=? AND failure IS NULL`
	}
	result, err := tx.ExecContext(ctx, query, item.sequence)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("DWS queue head changed")
	}
	return tx.Commit()
}
