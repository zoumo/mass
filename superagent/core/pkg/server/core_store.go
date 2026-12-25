package server

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

type Store struct {
	config               Config
	persistence          *storage.Store
	mu                   sync.Mutex
	pendingSessionTitles sync.Map
	sessionInputs        sync.Map
	telemetry            *coreTelemetry
	delivery             *delivery.Service
	issue                *issuepkg.Service
	ticket               *ticketpkg.Service
	routingService       *routing.Service
	queueRegistration    metric.Registration
	bindingRedaction     bindingRedactionCache
	boardCounts          boardCountCache
}

const (
	ticketStatus     = `json_extract(body,'$.status')`
	unfinishedTicket = ticketStatus + ` NOT IN ('completed','canceled')`
)

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

// OpenStore composes Core services around the storage-owned SQLite lifecycle.
func OpenStore(ctx context.Context, c Config, options TelemetryOptions) (_ *Store, retErr error) {
	s := &Store{
		config:           c,
		telemetry:        newCoreTelemetry(options),
		bindingRedaction: bindingRedactionCache{readGate: make(chan struct{}, 1)},
	}
	persistence, err := storage.Open(ctx, storage.Config{
		DataDir:           c.DataDir,
		StorageMaxPages:   c.StorageMaxPages,
		RouterWorkspace:   c.Sessions.Router.Workspace,
		CredentialsDir:    credentialsDir,
		EmbeddedMassdDir:  embeddedMassdDir,
		MCPCredentialsDir: mcpCredentialsDir,
	}, storage.OpenOptions{
		TraceAssociations: s.telemetry.tracesEnabled,
		Initialize: func(ctx context.Context, tx *sql.Tx) error {
			return s.initializeRouter(ctx, tx)
		},
		AfterWorkspace: func(ctx context.Context, tx *sql.Tx) error {
			if err := delivery.RecoverInternalEvents(ctx, tx); err != nil {
				return err
			}
			if err := scheduledtask.Recover(ctx, tx, time.Now().UTC()); err != nil {
				return err
			}
			if err := recoverStops(ctx, tx); err != nil {
				return err
			}
			return recoverRetiredArchives(ctx, tx)
		},
	})
	if err != nil {
		return nil, err
	}
	s.persistence = persistence
	s.delivery = delivery.New(persistence, delivery.Hooks{
		SaveTrace: func(ctx context.Context, tx *sql.Tx, collection, phase, id string, revision int) error {
			return (tracePhase{collection: collection, phase: phase}).save(ctx, tx, id, revision)
		},
		MarkTicketTarget: markMCPTicketTarget,
		StartOperation: func(ctx context.Context, operation, role string) (context.Context, func(string)) {
			return s.telemetry.startOperation(ctx, operation, role)
		},
		OperationOutcome: operationOutcome,
		AddTraceLinks:    addTraceLinks,
		OutboxTraceLinks: func(ctx context.Context, tx *sql.Tx, links []trace.Link, id string, revision int) []trace.Link {
			return outboxEnqueue.links(ctx, tx, links, id, revision)
		},
	})
	s.issue = s.newIssueService()
	s.ticket = s.newTicketService()
	s.routingService = routing.New(routing.Options{
		Persistence: persistence,
		Lock:        &s.mu,
		CreateIssue: func(ctx context.Context, tx *sql.Tx, key, digest string, n routing.NewIssue, at string) (string, error) {
			return s.issue.Create(ctx, tx, key, digest, issuepkg.CreateRequest{Title: n.Title, Workspace: n.Workspace}, at)
		},
		Trace: routing.TraceHooks{
			StartOperation:   s.telemetry.startOperation,
			OperationOutcome: operationOutcome,
			TracesEnabled:    s.telemetry.tracesEnabled,
			SetMessageID: func(ctx context.Context, id string) {
				trace.SpanFromContext(ctx).SetAttributes(messageIDAttribute(id))
			},
			AddLinks: addTraceLinks,
			MessageLinks: func(ctx context.Context, tx *sql.Tx, links []trace.Link, id string, revision int) []trace.Link {
				return messageAdmission.links(ctx, tx, links, id, revision)
			},
			EventLinks: func(ctx context.Context, tx *sql.Tx, links []trace.Link, id string, revision int) []trace.Link {
				return internalEnqueue.links(ctx, tx, links, id, revision)
			},
			SaveAdmission: messageAdmission.save,
			SaveEvent:     internalEnqueue.save,
		},
	})
	s.queueRegistration = s.telemetry.registerQueueDepth(options.Metrics, s)
	return s, nil
}

func (s *Store) newTicketService() *ticketpkg.Service {
	return ticketpkg.New(ticketpkg.Options{
		Persistence: s.persistence,
		Lock:        &s.mu,
		CheckBinding: func(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
			return checkBinding(ctx, tx, coreBindingFromTicket(b))
		},
		CurrentIssue: func(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) (issuepkg.Issue, error) {
			return currentIssue(ctx, tx, coreBindingFromTicket(b))
		},
		LoadBinding: func(ctx context.Context, tx *sql.Tx, id string) (sessionpkg.SessionBinding, error) {
			binding, err := readBindingByID(ctx, tx, id)
			return ticketBindingFromCore(binding), err
		},
		SaveBindingBody: func(ctx context.Context, tx *sql.Tx, b sessionpkg.SessionBinding) error {
			return saveBindingBody(ctx, tx, coreBindingFromTicket(b))
		},
		CreateBinding: func(ctx context.Context, tx *sql.Tx, t ticketpkg.Ticket, at, eventID string) (sessionpkg.SessionBinding, error) {
			binding, err := s.createTicketBinding(ctx, tx, t, at, eventID)
			return ticketBindingFromCore(binding), err
		},
		RetireBinding: func(ctx context.Context, tx *sql.Tx, t ticketpkg.Ticket, at string, cancel bool) (sessionpkg.SessionBinding, error) {
			binding, err := retireTicketBinding(ctx, tx, t, at, cancel)
			return ticketBindingFromCore(binding), err
		},
		CancelArchive: issuepkg.CancelArchive,
		TicketProfile: func(name string) (sessionpkg.ExecutionProfile, error) {
			profile, err := s.config.Sessions.Ticket.ticketProfile(name)
			return ticketProfileFromCore(profile), err
		},
		RecordCreation:   ticketCreation.save,
		MarkTicketTarget: markMCPTicketTarget,
		Trace:            ticketpkg.TraceHooks{StartOperation: s.telemetry.startOperation, OperationOutcome: operationOutcome, SaveEvent: internalEnqueue.save},
	})
}

func (s *Store) newIssueService() *issuepkg.Service {
	return issuepkg.New(issuepkg.Options{
		Persistence: s.persistence,
		Lock:        &s.mu,
		CheckBinding: func(ctx context.Context, tx *sql.Tx, b issuepkg.Binding) error {
			return checkBinding(ctx, tx, sessionpkg.SessionBinding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID, IssueID: b.IssueID, TicketID: b.TicketID, State: b.State, SessionID: b.SessionID, SessionUID: b.SessionUID, StartEventID: b.StartEventID})
		},
		CancelIssueWork: func(ctx context.Context, tx *sql.Tx, b issuepkg.Binding, content *model.StructuredContent) error {
			current, err := readBindingByID(ctx, tx, b.ID)
			if err != nil {
				return model.Problem("stale_binding", "binding is no longer available")
			}
			return s.cancelIssueWork(ctx, tx, current, content)
		},
		FinishIssueTickets: func(ctx context.Context, tx *sql.Tx, id, status string, content *model.StructuredContent, refs []delivery.Reference) error {
			converted := make([]ticketpkg.EventReference, 0, len(refs))
			for _, ref := range refs {
				converted = append(converted, ticketpkg.EventReference{Kind: ref.Kind, ID: ref.ID, Inline: ref.Inline})
			}
			return s.finishIssueTickets(ctx, tx, id, status, content, converted)
		},
		QueueSessionTitle: s.queueEditedSessionTitle,
		CreateBinding: func(ctx context.Context, tx *sql.Tx, id, workspace, at string) (string, error) {
			binding, err := s.createBinding(ctx, tx, "issue", id, workspace, at, 1)
			if err != nil {
				return "", err
			}
			return binding.ID, nil
		},
		Trace: issuepkg.TraceHooks{StartOperation: s.telemetry.startOperation, OperationOutcome: operationOutcome},
	})
}

func (s *Store) database() *sql.DB { return s.persistence.DB() }
func (s *Store) beginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	return s.persistence.BeginTx(ctx, options)
}
func (s *Store) entClient() *coreent.Client     { return s.persistence.Entities() }
func (s *Store) ping(ctx context.Context) error { return s.persistence.Ping(ctx) }
func (s *Store) queueDepth(ctx context.Context) (int64, int64, error) {
	return s.persistence.QueueDepth(ctx)
}

func (s *Store) Close() error {
	s.bindingRedaction.closed.Store(true)
	if s.queueRegistration != nil {
		_ = s.queueRegistration.Unregister()
	}
	if s.persistence == nil {
		return nil
	}
	return s.persistence.Close()
}

func (s *Store) hasTraceAssociations() bool {
	return s.persistence != nil && s.persistence.HasTraceAssociations()
}

func deliveryBinding(b sessionpkg.SessionBinding) delivery.Binding {
	return delivery.Binding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID, Generation: b.Generation, RuntimeType: b.RuntimeType, PreviousSessionBindingID: b.PreviousSessionBindingID, State: b.State, SessionID: b.SessionID, SessionUID: b.SessionUID, IssueID: b.IssueID, TicketID: b.TicketID, StartEventID: b.StartEventID, PreviousOwnerUnknown: b.PreviousOwnerUnknown, HandoffPending: b.HandoffPending}
}

func issueBinding(b sessionpkg.SessionBinding) issuepkg.Binding {
	return issuepkg.Binding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID, IssueID: b.IssueID, TicketID: b.TicketID, State: b.State, SessionID: b.SessionID, SessionUID: b.SessionUID, StartEventID: b.StartEventID}
}
