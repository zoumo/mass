package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

const (
	triggerMessagesPath = APIPrefix + "/trigger-messages"
	outboxMessagesPath  = APIPrefix + "/outbox-messages"
)

func (s *Server) observeMessageHTTP(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.store.telemetry.enabled {
			observed, request := s.store.telemetry.startHTTP(w, r)
			defer observed.finishRequest()
			next(observed, request)
			return
		}
		next(w, r)
	}
}

func (s *Server) authenticateTrigger(r *http.Request) (delivery.Source, error) {
	bearer := r.Header.Values("Authorization")
	if len(bearer) != 1 {
		return delivery.Source{}, model.Problem("unauthorized", "valid Core Trigger token is required")
	}
	token, ok := strings.CutPrefix(bearer[0], "Bearer ")
	if !ok || !s.credentials.acceptsTriggerToken(token) {
		return delivery.Source{}, model.Problem("unauthorized", "valid Core Trigger token is required")
	}
	source, account := r.Header.Values(triggeridentity.SourceHeader), r.Header.Values(triggeridentity.AccountHeader)
	if len(source) != 1 || len(account) != 1 {
		return delivery.Source{}, model.Problem("invalid_argument", "one X-Superagent-Source and X-Superagent-Account-Id header each is required")
	}
	if triggeridentity.ReservedSource(source[0]) {
		return delivery.Source{}, model.Problem("forbidden", "Source is reserved by Core")
	}
	if !triggeridentity.ValidSource(source[0]) || !triggeridentity.ValidAccount(account[0]) {
		return delivery.Source{}, model.Problem("invalid_argument", "X-Superagent-Source and X-Superagent-Account-Id must be valid identifiers")
	}
	return delivery.Source{Source: source[0], AccountID: account[0]}, nil
}

func (s *Server) postTriggerMessage(w http.ResponseWriter, r *http.Request) {
	source, err := s.authenticateTrigger(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		s.fail(w, model.Problem("invalid_argument", "Content-Type must be application/json"))
		return
	}
	body := httpMaxBytesReader(w, r.Body, corehttp.MaxRequestBytes)
	receipt, err := s.store.routingService.SubmitChannelMessage(r.Context(), source, body)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, receipt)
}

func (s *Server) readTriggerReceipt(w http.ResponseWriter, r *http.Request) {
	source, err := s.authenticateTrigger(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	ids := r.URL.Query()["sourceMessageId"]
	if len(ids) != 1 || strings.TrimSpace(ids[0]) == "" {
		s.fail(w, model.Problem("invalid_argument", "one nonblank sourceMessageId is required"))
		return
	}
	receipt, err := s.store.routingService.MessageReceipt(r.Context(), source, ids[0])
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, receipt)
}

func (s *Server) readTriggerMessages(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["view"]) > 1 {
		s.fail(w, model.Problem("invalid_argument", "invalid Trigger Message query"))
		return
	}
	if q.Has("sourceMessageId") {
		if len(q) != 1 {
			s.fail(w, model.Problem("invalid_argument", "sourceMessageId must be the only query parameter"))
			return
		}
		s.readTriggerReceipt(w, r)
		return
	}
	if hasOperatorMessageFilter(q) {
		if !s.authorizeOperator(w, r) {
			return
		}
		if q.Has("view") {
			s.fail(w, model.Problem("invalid_argument", "source and scheduledTaskId require the default Trigger Message view"))
			return
		}
		for _, key := range []string{"source", "scheduledTaskId"} {
			if values, ok := q[key]; ok && (len(values) != 1 || strings.TrimSpace(values[0]) == "") {
				s.fail(w, model.Problem("invalid_argument", key+" must be supplied as one nonblank value"))
				return
			}
		}
	}
	includeDirect := q["includeDirect"]
	if q.Has("includeDirect") && (len(includeDirect) != 1 || (includeDirect[0] != "true" && includeDirect[0] != "false") ||
		q.Get("view") != "router" || len(q["messageId"]) != 1 || strings.TrimSpace(q.Get("messageId")) == "" || q.Has("cursor")) {
		s.fail(w, model.Problem("invalid_argument", "includeDirect requires one messageId in the Router view without a cursor"))
		return
	}
	switch q.Get("view") {
	case "":
		s.listMessageRecords(w, r, "messages", q)
	case "router":
		s.listMessageRecords(w, r, "router-messages", q)
	default:
		s.fail(w, model.Problem("invalid_argument", "unsupported Trigger Message view"))
	}
}

func hasOperatorMessageFilter(q url.Values) bool {
	return q.Has("source") || q.Has("scheduledTaskId")
}

func (s *Server) readTriggerMessage(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || q.Has("sourceMessageId") || q.Has("view") || hasOperatorMessageFilter(q) {
		s.fail(w, model.Problem("invalid_argument", "invalid Trigger Message detail query"))
		return
	}
	s.readMessageRecord(w, r, "messages", chi.URLParam(r, "messageId"))
}

func (s *Server) readOutboxMessages(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["view"]) > 1 {
		s.fail(w, model.Problem("invalid_argument", "invalid Outbox Message query"))
		return
	}
	id := chi.URLParam(r, "outboxId")
	switch q.Get("view") {
	case "delivery":
		source, err := s.authenticateTrigger(r)
		if err != nil {
			s.fail(w, err)
			return
		}
		s.readOutboxDelivery(w, r, id, id == "", source)
	case "":
		if id == "" {
			s.listMessageRecords(w, r, "outbox", q)
			return
		}
		s.readMessageRecord(w, r, "outbox", id)
	default:
		s.fail(w, model.Problem("invalid_argument", "unsupported Outbox Message view"))
	}
}

func (s *Server) readMessageRecord(w http.ResponseWriter, r *http.Request, kind, id string) {
	result, err := s.store.getRecord(r.Context(), kind, id, nil, nil, r.URL.Query().Get("trace") == "true")
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, result)
}

func (s *Server) listMessageRecords(w http.ResponseWriter, r *http.Request, kind string, q url.Values) {
	limit := 50
	if kind == "router-messages" {
		limit = 20
	}
	if value := q.Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			s.fail(w, model.Problem("invalid_argument", "limit must be an integer"))
			return
		}
		limit = parsed
	}
	query := QueryRequest{
		Collection: kind, ThreadID: q.Get("threadId"), IssueID: q.Get("issueId"), TicketID: q.Get("ticketId"),
		MessageID: q.Get("messageId"), Source: q.Get("source"), ScheduledTaskID: q.Get("scheduledTaskId"), Cursor: q.Get("cursor"), Limit: limit,
		preview: q.Get("preview") == "true", newest: q.Get("order") == "newest", observerTrace: q.Get("trace") == "true",
	}
	var page model.Page
	var err error
	if kind == "router-messages" {
		if q.Get("order") != "" && !query.newest {
			s.fail(w, model.Problem("invalid_argument", "Router view uses newest order"))
			return
		}
		page, err = s.store.observerRouterMessages(r.Context(), query, q.Get("includeDirect") == "true")
	} else {
		page, err = s.store.listScoped(r.Context(), query, nil, nil)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.write(w, http.StatusOK, page)
}

type outboxPatch struct {
	Expected  delivery.OutboxState `json:"expected"`
	Outcome   string               `json:"outcome" enum:"pending,sent,retryable_failure,permanent_failure,unknown"`
	TaskID    string               `json:"taskId,omitempty"`
	ErrorCode string               `json:"errorCode,omitempty"`
}

func (s *Server) patchOutboxMessage(w http.ResponseWriter, r *http.Request) {
	source, err := s.authenticateTrigger(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var patch outboxPatch
	if err := decodeOutboxResult(w, r, &patch); err != nil {
		s.fail(w, err)
		return
	}
	s.writeOutboxResult(w, r, source, OutboxCommand{
		OutboxID: chi.URLParam(r, "outboxId"), Expected: patch.Expected, Outcome: patch.Outcome,
		TaskID: patch.TaskID, ErrorCode: patch.ErrorCode,
	})
}
