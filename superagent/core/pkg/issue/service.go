package issue

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/internal/ent/issue"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type TraceHooks struct {
	StartOperation   func(context.Context, string, string, ...trace.SpanStartOption) (context.Context, func(string))
	OperationOutcome func(error, string) string
}

type Options struct {
	Persistence        storage.Handle
	Lock               *sync.Mutex
	CheckBinding       func(context.Context, *sql.Tx, Binding) error
	CancelIssueWork    func(context.Context, *sql.Tx, Binding, *model.StructuredContent) error
	FinishIssueTickets func(context.Context, *sql.Tx, string, string, *model.StructuredContent, []delivery.Reference) error
	QueueSessionTitle  func(context.Context, string)
	CreateBinding      func(context.Context, *sql.Tx, string, string, string) (string, error)
	Trace              TraceHooks
}

type Service struct {
	persistence        storage.Handle
	lock               *sync.Mutex
	checkBinding       func(context.Context, *sql.Tx, Binding) error
	cancelIssueWork    func(context.Context, *sql.Tx, Binding, *model.StructuredContent) error
	finishIssueTickets func(context.Context, *sql.Tx, string, string, *model.StructuredContent, []delivery.Reference) error
	queueSessionTitle  func(context.Context, string)
	createBinding      func(context.Context, *sql.Tx, string, string, string) (string, error)
	trace              TraceHooks
}

func New(options Options) *Service {
	lock := options.Lock
	if lock == nil {
		lock = &sync.Mutex{}
	}
	return &Service{
		persistence: options.Persistence, lock: lock,
		checkBinding: options.CheckBinding, cancelIssueWork: options.CancelIssueWork,
		finishIssueTickets: options.FinishIssueTickets, queueSessionTitle: options.QueueSessionTitle,
		createBinding: options.CreateBinding, trace: options.Trace,
	}
}

func (s *Service) beginTx(ctx context.Context) (*sql.Tx, error) {
	return s.persistence.BeginTx(ctx, nil)
}

func (s *Service) commit(ctx context.Context, b Binding, operation, operationID string, apply func(context.Context, *sql.Tx, Binding) (any, error), afterCommit func()) (_ json.RawMessage, retErr error) {
	if strings.TrimSpace(operationID) == "" {
		return nil, model.Problem("invalid_argument", "operationId is required")
	}
	if s.trace.StartOperation != nil {
		var finish func(string)
		ctx, finish = s.trace.StartOperation(ctx, operation, b.Role)
		defer func() {
			outcome := "committed"
			if s.trace.OperationOutcome != nil {
				outcome = s.trace.OperationOutcome(retErr, outcome)
			} else if retErr != nil {
				outcome = "error"
			}
			finish(outcome)
		}()
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	tx, err := s.beginTx(ctx)
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if s.checkBinding != nil {
		if err := s.checkBinding(ctx, tx, b); err != nil {
			return nil, err
		}
	}
	result, err := apply(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, storageError()
	}
	if afterCommit != nil {
		afterCommit()
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, storageError()
	}
	return raw, nil
}

// Create creates an Issue record and asks the composition root to reserve its
// initial Issue Session binding in the same transaction.
func (s *Service) Create(ctx context.Context, tx *sql.Tx, key, digest string, request CreateRequest, at string) (string, error) {
	if err := checkWorkspace(request.Workspace); err != nil {
		return "", err
	}
	if strings.TrimSpace(request.Title) == "" {
		return "", model.Problem("invalid_argument", "title is required")
	}
	value := Issue{Title: request.Title, Workspace: request.Workspace, Status: "active", Revision: 1, CreatedAt: at, UpdatedAt: at}
	issues := storage.EntClientForTx(tx).Issue
	row, err := issues.Create().SetCreatedAt(at).SetBody([]byte("{}")).SetCreationKey(key).SetCreationDigest(digest).Save(ctx)
	if err != nil {
		return "", storageError()
	}
	stored, err := issues.Query().Where(issue.IDEQ(row.ID)).Select(issue.FieldBusinessID).Only(ctx)
	if err != nil || stored.BusinessID == "" {
		return "", storageError()
	}
	value.ID = stored.BusinessID
	if s.createBinding == nil {
		return "", model.Problem("unavailable", "Issue Session binding is not configured")
	}
	bindingID, err := s.createBinding(ctx, tx, value.ID, value.Workspace, at)
	if err != nil {
		return "", err
	}
	value.SessionBindingID = bindingID
	if err := Save(ctx, tx, &value); err != nil {
		return "", err
	}
	return value.ID, nil
}

func checkWorkspace(path string) error {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return model.Problem("invalid_argument", "workspace must be an existing directory")
	}
	return nil
}

func bindingIdentity(b Binding) delivery.Identity {
	if b.Role == "ticket" {
		return delivery.Identity{Kind: "ticket", TicketID: b.OwnerID}
	}
	if b.Role == "issue" {
		return delivery.Identity{Kind: "issue", IssueID: b.OwnerID}
	}
	return delivery.Identity{Kind: b.Role}
}

func participant(kind, id string) delivery.Identity {
	if kind == "issue" {
		return delivery.Identity{Kind: kind, IssueID: id}
	}
	if kind == "ticket" {
		return delivery.Identity{Kind: kind, TicketID: id}
	}
	return delivery.Identity{Kind: kind}
}

func isTerminal(status string) bool { return status == "completed" || status == "canceled" }

func checkRevision(id string, expected, current int) error {
	if expected < 1 {
		return model.Problem("invalid_argument", "expectedRevision is required")
	}
	if expected != current {
		return &model.Error{Code: "conflict", Message: "revision changed; read current state", Resource: id, CurrentRevision: current}
	}
	return nil
}

func decodeStrict(data []byte, v any) error {
	var raw json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return model.Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return model.Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	if err := decoder.Decode(&raw); err != io.EOF {
		return model.Problem("invalid_argument", "exactly one JSON value is required")
	}
	return nil
}
