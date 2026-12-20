package ticket

import (
	"context"
	"database/sql"
	"encoding/json"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type TraceHooks struct {
	StartOperation   func(context.Context, string, string, ...trace.SpanStartOption) (context.Context, func(string))
	OperationOutcome func(error, string) string
}

type Options struct {
	Persistence      storage.Handle
	Lock             *sync.Mutex
	CheckBinding     func(context.Context, *sql.Tx, sessionpkg.SessionBinding) error
	CurrentIssue     func(context.Context, *sql.Tx, sessionpkg.SessionBinding) (issue.Issue, error)
	LoadBinding      func(context.Context, *sql.Tx, string) (sessionpkg.SessionBinding, error)
	SaveBindingBody  func(context.Context, *sql.Tx, sessionpkg.SessionBinding) error
	CreateBinding    func(context.Context, *sql.Tx, Ticket, string, string) (sessionpkg.SessionBinding, error)
	RetireBinding    func(context.Context, *sql.Tx, Ticket, string, bool) (sessionpkg.SessionBinding, error)
	CancelArchive    func(context.Context, *sql.Tx, string) error
	TicketProfile    func(string) (sessionpkg.ExecutionProfile, error)
	RecordCreation   func(context.Context, *sql.Tx, string, int) error
	MarkTicketTarget func(context.Context, string)
	Trace            TraceHooks
}

type Service struct {
	persistence      storage.Handle
	lock             *sync.Mutex
	checkBinding     func(context.Context, *sql.Tx, sessionpkg.SessionBinding) error
	currentIssue     func(context.Context, *sql.Tx, sessionpkg.SessionBinding) (issue.Issue, error)
	loadBinding      func(context.Context, *sql.Tx, string) (sessionpkg.SessionBinding, error)
	saveBindingBody  func(context.Context, *sql.Tx, sessionpkg.SessionBinding) error
	createBinding    func(context.Context, *sql.Tx, Ticket, string, string) (sessionpkg.SessionBinding, error)
	retireBinding    func(context.Context, *sql.Tx, Ticket, string, bool) (sessionpkg.SessionBinding, error)
	cancelArchive    func(context.Context, *sql.Tx, string) error
	ticketProfile    func(string) (sessionpkg.ExecutionProfile, error)
	recordCreation   func(context.Context, *sql.Tx, string, int) error
	markTicketTarget func(context.Context, string)
	trace            TraceHooks
}

func New(options Options) *Service {
	lock := options.Lock
	if lock == nil {
		lock = &sync.Mutex{}
	}
	return &Service{
		persistence:      options.Persistence,
		lock:             lock,
		checkBinding:     options.CheckBinding,
		currentIssue:     options.CurrentIssue,
		loadBinding:      options.LoadBinding,
		saveBindingBody:  options.SaveBindingBody,
		createBinding:    options.CreateBinding,
		retireBinding:    options.RetireBinding,
		cancelArchive:    options.CancelArchive,
		ticketProfile:    options.TicketProfile,
		recordCreation:   options.RecordCreation,
		markTicketTarget: options.MarkTicketTarget,
		trace:            options.Trace,
	}
}

func (s *Service) beginTx(ctx context.Context) (*sql.Tx, error) {
	return s.persistence.BeginTx(ctx, nil)
}

func (s *Service) commit(ctx context.Context, b sessionpkg.SessionBinding, operation, operationID string, apply func(context.Context, *sql.Tx, sessionpkg.SessionBinding) (any, error)) (_ json.RawMessage, retErr error) {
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
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, storageError()
	}
	return raw, nil
}

func (s *Service) currentIssueRecord(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (issue.Issue, error) {
	if s.currentIssue == nil {
		return issue.Issue{}, model.Problem("unavailable", "Issue service is not configured")
	}
	value, err := s.currentIssue(ctx, tx, b)
	if err != nil {
		return value, err
	}
	if value.Status != "active" && value.Status != "blocked" {
		return value, model.Problem("failed_precondition", "Issue must be active or blocked")
	}
	return value, nil
}

func (s *Service) markTarget(ctx context.Context, id string) {
	if s.markTicketTarget != nil {
		s.markTicketTarget(ctx, id)
	}
}

// CurrentBound returns the current Ticket and its Ticket-facing binding facts.
func (s *Service) CurrentBound(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (Ticket, sessionpkg.SessionBinding, error) {
	if s.loadBinding == nil {
		return Ticket{}, sessionpkg.SessionBinding{}, model.Problem("unavailable", "Ticket Session binding is not configured")
	}
	stored, err := s.loadBinding(ctx, tx, b.ID)
	if err != nil {
		return Ticket{}, stored, err
	}
	if !sameBinding(stored, b) || stored.StartEventID != b.StartEventID {
		return Ticket{}, stored, model.Problem("stale_binding", "Ticket Session scope changed")
	}
	t, err := ticketForBinding(ctx, tx, stored)
	return t, stored, err
}

func (s *Service) TicketForBinding(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (Ticket, error) {
	return ticketForBinding(ctx, tx, b)
}

// Command applies one Issue-owned Ticket mutation.
func (s *Service) Command(ctx context.Context, b sessionpkg.SessionBinding, tool string, raw []byte) (json.RawMessage, error) {
	return s.ticketCommand(ctx, b, tool, raw)
}

// Reply publishes one Ticket reply to its owning Issue.
func (s *Service) Reply(ctx context.Context, b sessionpkg.SessionBinding, raw []byte) (json.RawMessage, error) {
	return s.replyIssue(ctx, b, raw)
}

func sameBinding(a, b sessionpkg.SessionBinding) bool {
	return a.ID == b.ID && a.Role == b.Role && a.OwnerID == b.OwnerID && a.SessionUID == b.SessionUID &&
		a.SessionID == b.SessionID && a.IssueID == b.IssueID && a.TicketID == b.TicketID
}

func ticketForBinding(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (Ticket, error) {
	if b.Role != "ticket" || b.OwnerID != b.TicketID {
		return Ticket{}, model.Problem("forbidden", "SessionBinding does not own a Ticket")
	}
	ticket, err := storageReadBound(ctx, tx, b)
	if err != nil {
		return ticket, err
	}
	if b.State == "revoked" || ticket.CurrentSessionBindingID != b.ID || Terminal(ticket.Status) {
		return ticket, model.Problem("stale_binding", "Ticket Session no longer owns the current Ticket")
	}
	return ticket, nil
}

func storageReadBound(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (Ticket, error) {
	return ReadInIssue(ctx, tx, b.IssueID, b.OwnerID)
}

func bindingIdentity(b sessionpkg.SessionBinding) delivery.Identity {
	return delivery.Identity{Kind: b.Role, IssueID: b.IssueID, TicketID: b.TicketID}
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
