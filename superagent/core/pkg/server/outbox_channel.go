package server

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

const outboxProjection = `json_patch(json_object('id',outbox.id,'messageId',outbox.message_id,'content',json(outbox.content),'status',outbox.status),
 json_object('receipt',json(outbox.receipt)))`

const channelOutboxProjection = `(SELECT CASE WHEN target IS NOT NULL
 THEN json_set(item,'$.replyTarget',json(target)) ELSE item END FROM (
 SELECT json_patch(` + outboxProjection + `,json_object(
  'source',source,'accountId',account_id)) AS item,
  body->'$.replyTarget' AS target FROM trigger_messages WHERE id=outbox.message_id))`

const channelOutboxScope = ` AND EXISTS(SELECT 1 FROM trigger_messages
 WHERE id=outbox.message_id AND source=? AND account_id=?)`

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

type outboxWriteReceipt struct {
	ID string `json:"id"`
	delivery.OutboxState
}

type OutboxCommand struct {
	OutboxID  string               `json:"outboxId"`
	Expected  delivery.OutboxState `json:"expected"`
	Outcome   string               `json:"outcome"`
	TaskID    string               `json:"taskId,omitempty"`
	ErrorCode string               `json:"errorCode,omitempty"`
}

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
