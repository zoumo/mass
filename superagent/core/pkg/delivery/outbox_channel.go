package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// Each branch applies the account and cursor before taking its first rows.
// Pin both indexes so SQLite cannot use a rowid range scan to satisfy ORDER BY.
// The retry index limits the sort to due failures. The page bounds payload
// projection to the rows returned by the merge.
const outboxDeliveryPage = `WITH pending AS (
 SELECT rowid AS seq FROM outbox INDEXED BY outbox_delivery_pending
 WHERE status='pending' AND rowid>? AND rowid<=?` + channelOutboxScope + `
 ORDER BY rowid LIMIT ?
), retry AS (
 SELECT rowid AS seq FROM outbox INDEXED BY outbox_delivery_retry
 WHERE status='failed' AND json_extract(receipt,'$.retryAt') IS NOT NULL
 AND json_extract(receipt,'$.retryAt')<=? AND rowid>? AND rowid<=?` + channelOutboxScope + `
 ORDER BY rowid LIMIT ?
), page AS (
 SELECT seq FROM pending UNION ALL SELECT seq FROM retry ORDER BY seq LIMIT ?
)
SELECT ` + channelOutboxProjection + `,printf('%020d',page.seq),outbox.id
 FROM page CROSS JOIN outbox ON outbox.rowid=page.seq ORDER BY page.seq`

func (s *Service) ListOutboxDelivery(ctx context.Context, source Source, token string, limit int) (model.Page, error) {
	p := model.Page{Items: []json.RawMessage{}}
	c := cursor{
		Kind: "outbox",
		Scope: strings.ReplaceAll(url.PathEscape(source.Source), ":", "%3A") + ":" +
			strings.ReplaceAll(url.PathEscape(source.AccountID), ":", "%3A"),
	}
	var after int64
	if token != "" {
		if err := c.resume(token); err != nil {
			return p, err
		}
		// Keep the existing cursor format. Compare the stored rowid as an integer.
		var err error
		after, err = strconv.ParseInt(c.At, 10, 64)
		if err != nil || after < 1 || after > c.Upper {
			return p, model.Problem("invalid_argument", "invalid or mismatched cursor")
		}
	}

	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	// Bind the high-water mark and the first page to the same read snapshot.
	if token == "" {
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(rowid),0) FROM outbox").Scan(&c.Upper); err != nil {
			return p, storageError()
		}
	}

	args := []any{
		after, c.Upper, source.Source, source.AccountID, limit + 1,
		time.Now().UTC().Format(model.UTCTimestamp), after, c.Upper, source.Source, source.AccountID, limit + 1,
		limit + 1,
	}
	return readListPage(ctx, tx, outboxDeliveryPage, args, limit, c)
}

type outboxWriteReceipt struct {
	ID string `json:"id"`
	OutboxState
}

const outboxRetryDelay = time.Minute

func (r OutboxCommand) validate() error {
	if r.OutboxID == "" || (r.Expected.Status != "pending" && r.Expected.Status != "failed") {
		return model.Problem("invalid_argument", "outboxId and expected pending or failed state are required")
	}
	if r.TaskID != "" && strings.TrimSpace(r.TaskID) == "" {
		return model.Problem("invalid_argument", "taskId cannot be blank")
	}
	switch r.Outcome {
	case "pending":
		if r.TaskID == "" || r.ErrorCode != "" {
			return model.Problem("invalid_argument", "pending requires a taskId alone")
		}
	case "sent":
		if r.ErrorCode != "" {
			return model.Problem("invalid_argument", "sent omits errorCode")
		}
	case "retryable_failure", "permanent_failure", "unknown":
		if !safeIdentifier(r.ErrorCode) {
			return model.Problem("invalid_argument", "unsuccessful outcomes require a safe errorCode")
		}
	default:
		return model.Problem("invalid_argument", "invalid Outbox outcome")
	}
	return nil
}

func (r OutboxCommand) result(at time.Time) OutboxState {
	state := OutboxState{Status: r.Outcome}
	receipt := OutboxReceipt{
		TaskID: r.TaskID, ErrorCode: r.ErrorCode,
		Uncertain: receiptValue(r.Expected).Uncertain || r.Outcome == "unknown",
	}
	switch r.Outcome {
	case "unknown", "retryable_failure", "permanent_failure":
		state.Status = "failed"
		if r.Outcome != "permanent_failure" {
			receipt.RetryAt = at.Add(outboxRetryDelay).Format(model.UTCTimestamp)
		}
	}
	if receipt != (OutboxReceipt{}) {
		state.Receipt = &receipt
	}
	return state
}

func receiptValue(state OutboxState) OutboxReceipt {
	if state.Receipt == nil {
		return OutboxReceipt{}
	}
	return *state.Receipt
}

func (s *Service) ChangeOutbox(ctx context.Context, source Source, req OutboxCommand) (item OutboxItem, retErr error) {

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return item, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := readJSON(ctx, tx, "SELECT "+outboxProjection+" FROM outbox WHERE id=?"+channelOutboxScope,
		&item, req.OutboxID, source.Source, source.AccountID); err != nil {
		return item, err
	}
	at := time.Now().UTC()
	current, expected := receiptValue(item.OutboxState), receiptValue(req.Expected)
	next := req.result(at)
	expectedResult := receiptValue(next)
	if item.Status != req.Expected.Status || current != expected {
		// The server sets retryAt. An otherwise identical replay returns the
		// stored deadline and has no effect on later polling.
		currentForReplay := current
		if currentForReplay.RetryAt != "" && expectedResult.RetryAt != "" {
			currentForReplay.RetryAt = expectedResult.RetryAt
		}
		if item.Status == next.Status && currentForReplay == expectedResult {

			return item, nil
		}
		return item, model.Problem("conflict", "Outbox receipt changed since the pull")
	}
	if item.Status == "failed" && (current.RetryAt == "" || current.RetryAt > at.Format(model.UTCTimestamp)) {
		return item, model.Problem("failed_precondition", "Outbox is not eligible for retry")
	}
	if item.Status == "pending" && current.TaskID != "" && current.TaskID != req.TaskID {
		return item, model.Problem("conflict", "result must refer to the recorded channel task")
	}
	if item.Status == next.Status && current == expectedResult {

		return item, nil
	}
	var receipt any
	if next.Receipt != nil {
		raw, err := json.Marshal(next.Receipt)
		if err != nil {
			return item, storageError()
		}
		receipt = string(raw)
	}
	_, err = tx.ExecContext(ctx, `UPDATE outbox SET status=?,receipt=? WHERE id=?`, next.Status, receipt, item.ID)
	if err != nil {
		return item, storageError()
	}

	item.OutboxState = next

	if req.Outcome == "permanent_failure" {
		if err := enqueueOutboxFailure(ctx, tx, item); err != nil {
			return item, err
		}
	}
	if err := tx.Commit(); err != nil {
		return item, storageError()
	}
	return item, nil
}

func enqueueOutboxFailure(ctx context.Context, tx *sql.Tx, item OutboxItem) error {
	var kind, id string
	if err := tx.QueryRowContext(ctx, "SELECT author_kind,author_id FROM outbox WHERE id=?", item.ID).Scan(&kind, &id); err != nil {
		return storageError()
	}
	body, err := json.Marshal(map[string]string{"errorCode": item.Receipt.ErrorCode})
	if err != nil {
		return storageError()
	}
	return EnqueueEvent(ctx, tx, Event{
		ID: model.NewID("evt"), Kind: outboxFailedKind, Sender: Identity{Kind: "core"}, Recipient: participant(kind, id),
		InternalInfo: body, Refs: []Reference{
			{Kind: "outbox", ID: item.ID}, {Kind: messageRefKind, ID: item.MessageID},
		},
	})
}

var safeIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func safeIdentifier(value string) bool { return safeIdentifierPattern.MatchString(value) }
