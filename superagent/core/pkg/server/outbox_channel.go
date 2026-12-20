package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/core/internal/ent/outbox"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

func decodeOutboxResult(w http.ResponseWriter, r *http.Request, request any) error {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return model.Problem("invalid_argument", "Content-Type must be application/json")
	}
	dec := json.NewDecoder(httpMaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if err = dec.Decode(request); err != nil || dec.Decode(new(any)) != io.EOF {
		return model.Problem("invalid_argument", "invalid Outbox command JSON")
	}
	return nil
}

func (s *Server) readOutboxDelivery(w http.ResponseWriter, r *http.Request, id string, list bool, source delivery.Source) {
	var result any
	var err error
	if list {
		q := r.URL.Query()
		limit := 50
		if value := q.Get("limit"); value != "" {
			limit, err = strconv.Atoi(value)
			if err != nil {
				s.fail(w, model.Problem("invalid_argument", "limit must be an integer"))
				return
			}
		}
		result, err = s.store.listScoped(r.Context(), QueryRequest{
			Collection: "outbox", Cursor: q.Get("cursor"), Limit: limit,
		}, nil, &source)
	} else {
		result, err = s.store.getScoped(r.Context(), "outbox", id, nil, &source)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, result)
}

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

func (s *Store) listOutboxDelivery(ctx context.Context, source delivery.Source, token string, limit int) (model.Page, error) {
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
	delivery.OutboxState
}

func (s *Server) writeOutboxResult(w http.ResponseWriter, r *http.Request, source delivery.Source, req OutboxCommand) {
	if err := req.validate(); err != nil {
		s.fail(w, err)
		return
	}
	result, err := s.store.delivery.ChangeOutbox(r.Context(), delivery.Source{Source: source.Source, AccountID: source.AccountID}, delivery.OutboxCommand{OutboxID: req.OutboxID, Expected: req.Expected, Outcome: req.Outcome, TaskID: req.TaskID, ErrorCode: req.ErrorCode})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, outboxWriteReceipt{ID: result.ID, OutboxState: result.OutboxState})
}

type OutboxCommand struct {
	OutboxID  string               `json:"outboxId"`
	Expected  delivery.OutboxState `json:"expected"`
	Outcome   string               `json:"outcome"`
	TaskID    string               `json:"taskId,omitempty"`
	ErrorCode string               `json:"errorCode,omitempty"`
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
		if !triggeridentity.ValidIdentifier(r.ErrorCode) {
			return model.Problem("invalid_argument", "unsuccessful outcomes require a safe errorCode")
		}
	default:
		return model.Problem("invalid_argument", "invalid Outbox outcome")
	}
	return nil
}

func (r OutboxCommand) result(at time.Time) delivery.OutboxState {
	state := delivery.OutboxState{Status: r.Outcome}
	receipt := delivery.OutboxReceipt{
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
	if receipt != (delivery.OutboxReceipt{}) {
		state.Receipt = &receipt
	}
	return state
}

func receiptValue(state delivery.OutboxState) delivery.OutboxReceipt {
	if state.Receipt == nil {
		return delivery.OutboxReceipt{}
	}
	return *state.Receipt
}

func (s *Store) changeOutbox(ctx context.Context, source delivery.Source, req OutboxCommand) (item delivery.OutboxItem, retErr error) {
	ctx, finish := s.telemetry.startOperation(ctx, "outbox.settle", "")
	outcome := req.Outcome // The channel handler validates the finite outcome set.
	defer func() { finish(operationOutcome(retErr, outcome)) }()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return item, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if err := readJSON(ctx, tx, "SELECT "+outboxProjection+" FROM outbox WHERE id=?"+channelOutboxScope,
		&item, req.OutboxID, source.Source, source.AccountID); err != nil {
		return item, err
	}
	if s.telemetry.tracesEnabled {
		addTraceLinks(ctx, outboxEnqueue.links(ctx, tx, nil, item.ID, 0))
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
			outcome = "duplicate"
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
		outcome = "duplicate"
		return item, nil
	}
	update := storage.EntClientForTx(tx).Outbox.Update().Where(outbox.IDEQ(item.ID)).SetStatus(outbox.Status(next.Status))
	if next.Receipt == nil {
		update.ClearReceipt()
	} else {
		raw, err := json.Marshal(next.Receipt)
		if err != nil {
			return item, storageError()
		}
		update.SetReceipt(string(raw))
	}
	item.OutboxState = next
	if err := update.Exec(ctx); err != nil {
		return item, storageError()
	}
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

func enqueueOutboxFailure(ctx context.Context, tx *sql.Tx, item delivery.OutboxItem) error {
	var kind, id string
	if err := tx.QueryRowContext(ctx, "SELECT author_kind,author_id FROM outbox WHERE id=?", item.ID).Scan(&kind, &id); err != nil {
		return storageError()
	}
	body, err := json.Marshal(map[string]string{"errorCode": item.Receipt.ErrorCode})
	if err != nil {
		return storageError()
	}
	return enqueueInternalEvent(ctx, tx, internalEvent{
		ID: model.NewID("evt"), Kind: outboxFailedKind, Sender: eventIdentity{Kind: "core"}, Recipient: participant(kind, id),
		InternalInfo: body, Refs: []ticketpkg.EventReference{
			{Kind: "outbox", ID: item.ID}, {Kind: delivery.MessageRefKind, ID: item.MessageID},
		},
	})
}
