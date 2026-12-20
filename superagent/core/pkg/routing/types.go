// Package routing owns Core trigger admission, route decisions, and routing state.
package routing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const ScheduledTaskThreadPrefix = "core%3Ascheduled-task:"

const (
	returnedRefKind           = "internal_event"
	ReturnedEventIDExpression = "json_extract(refs,'$[1].id')"
)

const CurrentRequestProjection = `CASE WHEN routing_state='pending' THEN (
 SELECT event_id FROM routing_events WHERE kind='route_request' AND message_id=trigger_messages.id
 ORDER BY seq DESC LIMIT 1) END`

const AgentRoutingProjection = `json_patch(json_object('state',routing_state),
 json_object('requestEventId',` + CurrentRequestProjection + `))`

const RoutingStateColumn = "routing_state"

const ActiveRoutePredicate = `d.kind='routed_message' AND d.status<>'superseded'
 AND NOT EXISTS(SELECT 1 FROM internal_events WHERE kind='route_request' AND ` + ReturnedEventIDExpression + `=d.event_id)`

type NewIssue struct {
	Title     string `json:"title"`
	Workspace string `json:"workspace"`
}

type RouteTarget struct {
	IssueID    string            `json:"issueId,omitempty"`
	Create     *NewIssue         `json:"create,omitempty"`
	MessageIDs []string          `json:"messageIds"`
	EventIDs   map[string]string `json:"eventIds,omitempty"`
}

type RouteRequest struct {
	OperationID     string            `json:"operationId"`
	MessageIDs      []string          `json:"messageIds"`
	RequestEventIDs map[string]string `json:"requestEventIds"`
	Targets         []RouteTarget     `json:"targets,omitempty"`
	Reason          string            `json:"reason"`
}

type RouteDecision struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	RouteRequest
	CreatedAt string `json:"createdAt"`
}

type DeclineMessageRequest struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason"`
}

type Relation struct {
	ID         string `json:"id"`
	MessageID  string `json:"messageId"`
	IssueID    string `json:"issueId"`
	Action     string `json:"action"`
	Reason     string `json:"reason"`
	DecisionID string `json:"decisionId,omitempty"`
	CreatedAt  string `json:"createdAt"`
	Status     string `json:"status,omitempty"`
	EventID    string `json:"eventId,omitempty"`
	Returned   bool   `json:"returned,omitempty"`
}

type Subscription struct {
	ID            string `json:"id"`
	IssueID       string `json:"issueId"`
	ThreadID      string `json:"threadId"`
	MessageID     string `json:"messageId,omitempty"`
	PullRequestID string `json:"pullRequestId,omitempty"`
	CreatedAt     string `json:"createdAt"`
}

type IssueCreator func(context.Context, *sql.Tx, string, string, NewIssue, string) (string, error)

type TraceHooks struct {
	StartOperation   func(context.Context, string, string, ...trace.SpanStartOption) (context.Context, func(string))
	OperationOutcome func(error, string) string
	TracesEnabled    bool
	SetMessageID     func(context.Context, string)
	AddLinks         func(context.Context, []trace.Link)
	MessageLinks     func(context.Context, *sql.Tx, []trace.Link, string, int) []trace.Link
	EventLinks       func(context.Context, *sql.Tx, []trace.Link, string, int) []trace.Link
	SaveAdmission    func(context.Context, *sql.Tx, string, int) error
}

type Service struct {
	persistence storage.Handle
	mu          *sync.Mutex
	createIssue IssueCreator
	trace       TraceHooks
}

type Options struct {
	Persistence storage.Handle
	Lock        *sync.Mutex
	CreateIssue IssueCreator
	Trace       TraceHooks
}

func New(options Options) *Service {
	lock := options.Lock
	if lock == nil {
		lock = &sync.Mutex{}
	}
	return &Service{persistence: options.Persistence, mu: lock, createIssue: options.CreateIssue, trace: options.Trace}
}

func (s *Service) database() *sql.DB { return s.persistence.DB() }
func (s *Service) beginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	return s.persistence.BeginTx(ctx, options)
}

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

func operationOutcome(hooks TraceHooks, err error, success string) string {
	if hooks.OperationOutcome != nil {
		return hooks.OperationOutcome(err, success)
	}
	if err != nil {
		return "error"
	}
	return success
}

func (s *Service) startOperation(ctx context.Context, operation, role string, opts ...trace.SpanStartOption) (context.Context, func(string)) {
	if s.trace.StartOperation == nil {
		return ctx, func(string) {}
	}
	return s.trace.StartOperation(ctx, operation, role, opts...)
}

func putJSON(ctx context.Context, tx *sql.Tx, query string, value any, args ...any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return storageError()
	}
	args = append(args, body)
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return storageError()
	}
	return nil
}

func readJSON(ctx context.Context, tx *sql.Tx, query string, dest any, args ...any) error {
	var body []byte
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Problem("not_found", "resource not found")
		}
		return storageError()
	}
	if json.Unmarshal(body, dest) != nil {
		return storageError()
	}
	return nil
}

func validateRoute(r RouteRequest, kind string) error {
	if strings.TrimSpace(r.OperationID) == "" || len(r.MessageIDs) == 0 || len(r.RequestEventIDs) != len(r.MessageIDs) || strings.TrimSpace(r.Reason) == "" {
		return model.Problem("invalid_argument", "operationId, explicit messageIds, requestEventIds and reason are required")
	}
	ids := map[string]bool{}
	for _, id := range r.MessageIDs {
		if id == "" || ids[id] || r.RequestEventIDs[id] == "" {
			return model.Problem("invalid_argument", "messageIds must be unique and each needs a request event ID")
		}
		ids[id] = true
	}
	if kind == "ignore" {
		if len(r.Targets) > 0 {
			return model.Problem("invalid_argument", "ignore cannot have targets")
		}
		return nil
	}
	covered := map[string]bool{}
	targets := map[string]bool{}
	for _, target := range r.Targets {
		if len(target.EventIDs) != 0 || (target.Create == nil) == (target.IssueID == "") || len(target.MessageIDs) == 0 {
			return model.Problem("invalid_argument", "each target needs one issueId or create and explicit messageIds")
		}
		if target.Create != nil {
			if strings.TrimSpace(target.Create.Title) == "" || !filepath.IsAbs(target.Create.Workspace) {
				return model.Problem("invalid_argument", "new Issue needs title and an absolute workspace selected by Router")
			}
		} else {
			if targets[target.IssueID] {
				return model.Problem("invalid_argument", "combine duplicate target Issue entries")
			}
			targets[target.IssueID] = true
		}
		seen := map[string]bool{}
		for _, id := range target.MessageIDs {
			if !ids[id] || seen[id] {
				return model.Problem("invalid_argument", "target messageIds must be a unique subset of decision messageIds")
			}
			seen[id] = true
			covered[id] = true
		}
	}
	if len(covered) != len(ids) {
		return model.Problem("invalid_argument", "route must cover every decision Message")
	}
	return nil
}
