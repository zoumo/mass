package core

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	"github.com/zoumo/mass/superagent/core/pkg/scheduledtask"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type Store struct {
	config               Config
	persistence          storage.Handle
	mu                   sync.Mutex
	pendingSessionTitles sync.Map
	sessionInputs        sync.Map
	telemetry            *coreTelemetry
	delivery             *delivery.Service
	routingService       *routing.Service
	queueRegistration    metric.Registration
	bindingRedaction     bindingRedactionCache
}

const (
	ticketStatus     = `json_extract(body,'$.status')`
	unfinishedTicket = ticketStatus + ` NOT IN ('completed','canceled')`
)

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

// OpenStore composes Core services around the storage-owned SQLite lifecycle.
func OpenStore(ctx context.Context, c Config, options coreserver.TelemetryOptions) (_ *Store, retErr error) {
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
			return recoverStops(ctx, tx)
		},
	})
	if err != nil {
		return nil, err
	}
	s.persistence = persistence
	s.delivery = delivery.New(persistence)
	s.routingService = routing.New(routing.Options{
		Persistence: persistence,
		Lock:        &s.mu,
		CreateIssue: func(ctx context.Context, tx *sql.Tx, key, digest string, n routing.NewIssue, at string) (string, error) {
			return s.newIssue(ctx, tx, key, digest, n, at)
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
		},
	})
	s.queueRegistration = s.telemetry.registerQueueDepth(options.Metrics, s)
	return s, nil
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

func deliveryBinding(b SessionBinding) delivery.Binding {
	return delivery.Binding{ID: b.ID, Role: b.Role, OwnerID: b.OwnerID, Generation: b.Generation, RuntimeType: b.RuntimeType, PreviousSessionBindingID: b.PreviousSessionBindingID, State: b.State, SessionID: b.SessionID, SessionUID: b.SessionUID, IssueID: b.IssueID, TicketID: b.TicketID, StartEventID: b.StartEventID, PreviousOwnerUnknown: b.PreviousOwnerUnknown, HandoffPending: b.HandoffPending}
}
