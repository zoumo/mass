// Package service owns persistent resource orchestration and commit-before-publish.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

const (
	queueCapacity             = 128
	laneRetentionCapacity     = 2 * queueCapacity
	sessionDeliveryOverloaded = "session_delivery_overloaded"
	overloadCloseTimeout      = 5 * time.Second
	historyRetryDelay         = 20 * time.Millisecond
	historyRetryAttempts      = 6
	// Assembly budget for an in-flight observational write. Expiry reports
	// incomplete cleanup and retains the Handler for an explicit retry.
	stateHandlerCloseTimeout = time.Second
)

var errDeliveryCapacity = errors.New("session event queue exhausted; stream responsibility retained")

// EventStore is the persistence interface used by Service to commit and read Session history.
type EventStore interface {
	Append(string, []events.SessionEvent) (*string, error)
	ListHistory(string, store.HistoryQuery) (store.HistoryPage, error)
	CommittedBounds(id, after string) (start, end uint64, err error)
	CommittedPosition(id, eventID string) (uint64, error)
	ReadCommitted(id string, position uint64) (events.SessionEvent, error)
}

// RuntimeService and SessionService share an owner, without transport objects.
type RuntimeService interface {
	CreateRuntime(resource.Runtime) (resource.Runtime, error)
	GetRuntime(string) (resource.Runtime, error)
	ListRuntimes(resource.RuntimeQuery) ([]resource.Runtime, error)
	UpdateRuntime(string, resource.RuntimeSpec) (resource.Runtime, error)
	DeleteRuntime(string) error
	StopRuntime(context.Context, string) (resource.Runtime, error)
	StartRuntime(context.Context, string) (resource.Runtime, error)
}
type SessionService interface {
	Inject(context.Context, resource.SessionRef, runtime.Input) (runtime.InjectReceipt, error)
	SetSessionConfig(context.Context, resource.SessionRef, runtime.ConfigChange) (resource.ConfigUpdated, error)
	ResolveSession(namespace, nameOrID string) (resource.SessionRef, error)
	CreateSession(context.Context, resource.Session) (resource.Session, error)
	CreateSessionWithInput(context.Context, resource.SessionCreateInput) (resource.SessionCreated, error)
	GetSession(resource.SessionRef) (resource.Session, error)
	ListSessions(resource.SessionQuery) (resource.SessionPage, error)
	ArchiveSession(resource.SessionRef) (resource.Session, error)
	UnarchiveSession(resource.SessionRef) (resource.Session, error)
	CloseSession(context.Context, resource.SessionRef) (resource.Session, error)
	CloseSessionWithPrecondition(context.Context, resource.SessionRef, *resource.SessionClosePrecondition) (resource.Session, error)
	ResumeSession(context.Context, resource.SessionRef) (resource.Session, error)
	ResumeSessionWithInput(context.Context, resource.SessionRef, runtime.Input) (resource.SessionResumed, error)
	LoadSession(context.Context, resource.SessionLoad) (resource.SessionLoadAccepted, error)
	CancelHistoryLoad(context.Context, resource.SessionRef, string) (resource.HistoryLoadStatus, error)
	SendPrompt(context.Context, resource.SessionRef, runtime.Input) (runtime.InputReceipt, error)
	Cancel(context.Context, resource.SessionRef) (runtime.CancelReceipt, error)
	AnswerInteraction(context.Context, resource.SessionRef, string, any) (runtime.InteractionReceipt, error)
	ListHistoryEvents(resource.SessionRef, store.HistoryQuery) (store.HistoryPage, error)
	SubscribeEvents(resource.SessionRef) (*Subscription, error)
	SubscribeChatEvents(resource.SessionRef) (*ChatSubscription, error)
}
type runBinding struct {
	id            string
	runtimeName   string
	provider      string
	driver        runtime.Driver
	stream        events.Stream
	generation    uint64
	done          chan struct{}
	readerDone    chan struct{}
	err           error
	pending       map[string]*opening
	lanes         map[string]*lane
	retired       map[events.Source]*lane
	op            sync.Mutex
	admission     sync.RWMutex
	started       bool
	stopping      bool
	processExited bool
	stop          *runtimeStop
	driverStopped bool
	streamErr     error
	drained       bool
	blocked       *retainedDelivery

	historyChanged chan struct{}
}

type retainedDelivery struct {
	entry   delivery
	owner   *lane
	opening *opening
	waiters int
	routed  chan struct{}
}

func (retained *retainedDelivery) ownedBy(run *runBinding, l *lane) bool {
	return l != nil && retained.owner == l &&
		(l.closingRestore || l.source.SameRun(retained.entry.item.Route().Source)) && retained.destination(run) == l
}

func (run *runBinding) admissionError() error {
	if run.err == nil && run.blocked != nil && (run.blocked.owner != nil || run.blocked.opening != nil) {
		return errDeliveryCapacity
	}
	return run.err
}

type opening struct {
	cancel        context.CancelFunc // Stop requests cleanup; the opening owner still proves release.
	cancelClose   context.CancelFunc // The shared reader paused during opportunistic Resume cleanup.
	restoring     bool
	buffering     bool
	address       runtime.Address
	events        []events.StreamItem
	err           error
	operationErr  error
	done          chan struct{}
	doneOnce      sync.Once
	abandoned     bool
	native        runtime.DriverSession
	requested     resource.Session
	released      bool
	processExited bool
}

func (o *opening) finish() {
	o.doneOnce.Do(func() { close(o.done) })
}

type delivery struct {
	item              events.StreamItem
	barrier           chan struct{}
	idleChangeVersion uint64
}

type historyCommitRetry struct {
	request   chan chan error
	recovered chan struct{}
}

// A reconciled history write still fences work on the original binding.
type historyCommitFailure struct{ cause error }

func (failure *historyCommitFailure) Error() string {
	return "history commit failed: " + failure.cause.Error()
}

func (failure *historyCommitFailure) Unwrap() error { return failure.cause }

type lane struct {
	inputInFlight      bool          // protected by Service.mu
	unknownInputSource events.Source // protected by Service.mu; fences this native run
	configMu           sync.Mutex
	load               *historyLoad
	admission          sync.RWMutex
	releasing          bool
	processExited      bool
	nativeClosed       bool
	nativeCloseErr     error // Explicit Close result when native release is proven.
	observedState      events.SessionState
	stateObserved      bool
	session            resource.Session
	source             events.Source
	queue              chan delivery
	historyLookahead   int // dequeued lookahead still charged to the queue, under Service.mu
	done               chan struct{}
	err                error
	closing            bool
	overloaded         bool
	settlingDelivery   bool
	closingRestore     bool // Failed restore adopted this Session's retired delivery queue.
	closeAttempt       *laneClose
	historyRetry       *historyCommitRetry
	commitErr          error
	deliveryFailed     chan struct{}
	publicationErr     error
	deliveryClosed     events.Source
	idleTimer          Timer
	idleVersion        uint64
	idleAfterAdmission bool // a pending rearm waits for the final admission reader
	activeTools        map[string]struct{}
	interactions       map[string]struct{}

	idleObservationVersion uint64 // when the current native state was admitted for delivery
	idleSettledWork        string // last work with explicit terminal evidence
	idleSettledVersion     uint64
	idlePrompt             promptIdleFence
	idleChangeReceived     uint64 // newest queued state or pending-work change
	idleChangeApplied      uint64 // newest such change reflected in this lane
	contextBindingOrder    uint64 // protected by Service.mu
	contextSequence        uint64 // protected by Service.mu
}
type InteractionPolicy func(events.InteractionRequested) (map[string]any, bool)

type sessionBroadcast struct {
	projection  *stateHandler
	exposed     bool // A caller holds the public broadcast and may add a handler later.
	publishers  int
	broadcast   *events.EventBroadcast
	runtimeName string
}

type Service struct {
	policy             InteractionPolicy
	meta               metastore.MetaStore
	history            EventStore
	registry           *runtime.Registry
	startup            sync.Mutex
	mu                 sync.Mutex
	runs               map[string]*runBinding
	broadcasts         map[string]*sessionBroadcast
	observerSlots      chan struct{}
	nextBroadcastSweep int
	sessionOps         map[string]*sessionOperation
	closing            bool
	resumeSlots        chan struct{}
	idleTimeout        time.Duration
	clock              Clock
	telemetry          serviceTelemetry

	contextMu                 sync.Mutex
	contextCommitMu           sync.Mutex
	contextBindings           map[string]contextBinding
	nextContextBindingOrder   uint64
	contextProjections        chan contextObservation
	contextProjectionStop     chan struct{}
	contextProjectionDone     chan struct{}
	contextProjectionStopOnce sync.Once

	stopHistoryRetry chan struct{}
}

// NewWithOptions assembles explicit application policy and time dependencies.
func NewWithOptions(meta metastore.MetaStore, history EventStore, registry *runtime.Registry, options Options) *Service {
	clock := options.Clock
	if clock == nil {
		clock = systemClock{}
	}
	observerLimit := options.ObserverCapacity
	if observerLimit <= 0 {
		observerLimit = queueCapacity * queueCapacity
	}
	s := &Service{
		policy:        options.InteractionPolicy,
		meta:          meta,
		history:       history,
		registry:      registry,
		runs:          map[string]*runBinding{},
		broadcasts:    map[string]*sessionBroadcast{},
		observerSlots: make(chan struct{}, observerLimit),
		sessionOps:    map[string]*sessionOperation{},
		resumeSlots:   make(chan struct{}, queueCapacity),
		idleTimeout:   options.SessionIdleTimeout,
		clock:         clock,

		contextBindings:       map[string]contextBinding{},
		contextProjections:    make(chan contextObservation, queueCapacity),
		contextProjectionStop: make(chan struct{}),
		contextProjectionDone: make(chan struct{}),
		stopHistoryRetry:      make(chan struct{}),
	}
	s.configureTelemetry(options)
	go s.runContextProjection()
	return s
}

func (s *Service) AnswerInteraction(ctx context.Context, ref resource.SessionRef, interaction string, answer any) (runtime.InteractionReceipt, error) {
	if err := ctx.Err(); err != nil {
		return runtime.InteractionReceipt{}, err
	}
	r, resolveErr := s.GetSession(ref)
	if resolveErr != nil {
		return runtime.InteractionReceipt{}, resolveErr
	}
	ref = resource.SessionRef{SessionID: r.Status.SessionID}
	if interaction == "" || !utf8.ValidString(interaction) {
		return runtime.InteractionReceipt{}, runtime.InvalidArgument("invalid interaction reference")
	}
	if err := events.CheckDynamicJSON(answer); err != nil {
		return runtime.InteractionReceipt{}, runtime.InvalidArgument("invalid JSON answer")
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		return runtime.InteractionReceipt{}, runtime.InvalidArgument("invalid JSON answer")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err = decoder.Decode(&answer); err != nil {
		return runtime.InteractionReceipt{}, runtime.InvalidArgument("invalid JSON answer")
	}
	return sessionWork(ctx, s, ref, sessionWorkOptions{operation: "mass.session.answer"}, func(owner context.Context, run *runBinding, id string) (runtime.InteractionReceipt, error) {
		evidence, err := run.driver.AnswerInteraction(owner, id, interaction, answer)
		return runtime.InteractionReceipt{Interaction: interaction, Evidence: evidence}, err
	})
}

var label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func validName(name string) bool {
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	for p := range strings.SplitSeq(name, ".") {
		if !label.MatchString(p) {
			return false
		}
	}
	return true
}

func validNamespace(namespace string) bool {
	return len(namespace) <= 63 && label.MatchString(namespace)
}

func validateMetadata(m resource.Metadata, session bool) error {
	if !validName(m.Name) {
		return runtime.InvalidArgument("invalid DNS resource name")
	}
	if session {
		if !validNamespace(m.Namespace) {
			return runtime.InvalidArgument("invalid DNS namespace")
		}
	} else if m.Namespace != "" {
		return runtime.InvalidArgument("runtime namespace must be empty")
	}
	if err := resource.ValidateLabels(m.Labels); err != nil {
		return err
	}
	return nil
}
func addressKey(a runtime.Address) string { return a.Namespace + "/" + a.SessionName }
func (s *Service) StartRuntime(ctx context.Context, name string) (_ resource.Runtime, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.runtime.start")
	outcome := ""
	defer func() { finishOperation(span, resultErr, outcome) }()
	r, err := s.GetRuntime(name)
	if err != nil {
		return r, err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return r, errors.Join(runtime.ErrResumeUnavailable, errors.New("service closing"))
	}
	current, err := s.meta.GetRuntime(name)
	if err != nil {
		s.mu.Unlock()
		return current, err
	}
	if current.Metadata.UID != r.Metadata.UID {
		s.mu.Unlock()
		return resource.Runtime{}, store.ErrNotFound
	}
	r = current
	span.SetAttributes(providerAttribute(r.Spec.Type))
	if existing := s.runs[name]; existing != nil {
		if existing.stopping {
			s.mu.Unlock()
			return r, errors.Join(runtime.ErrResumeUnavailable, runtime.FailedPrecondition("runtime stopping"))
		}
		s.mu.Unlock()
		if err := lockOperation(ctx, &existing.op); err != nil {
			return r, err
		}
		defer existing.op.Unlock()
		s.mu.Lock()
		err := existing.err
		started := existing.started && !existing.stopping
		s.mu.Unlock()
		if err != nil {
			return r, err
		}
		if !started {
			return r, errors.Join(runtime.ErrResumeUnavailable, errors.New("runtime start not confirmed"))
		}
		current, err := s.meta.GetRuntime(name)
		if err == nil {
			outcome = "reused"
		}
		return current, err
	}
	// A nil run binding means this process has no owner for the persisted
	// Runtime. Explicit start/resume may replace a cold unknown from a restart;
	// same-process unsettled owners retain their binding above.
	if r.Status.State != "stopped" && r.Status.State != "unknown" {
		s.mu.Unlock()
		return r, errors.New("previous runtime release not confirmed; explicit reconciliation required")
	}
	if len(s.runs) >= queueCapacity {
		s.mu.Unlock()
		return r, errors.Join(runtime.ErrResumeCapacity, errors.New("runtime capacity exhausted"))
	}
	// Reserve the original owner before constructing or starting any Driver.
	run := &runBinding{id: uuid.NewString(), runtimeName: name, provider: r.Spec.Type, done: make(chan struct{}), pending: map[string]*opening{}, lanes: map[string]*lane{}}
	run.op.Lock()
	s.runs[name] = run
	s.mu.Unlock()
	defer run.op.Unlock()
	d, err := s.registry.Create(r.Spec.Type, name, r.Spec.Config)
	if err != nil {
		s.mu.Lock()
		run.err = err
		if errors.Is(err, runtime.ErrResourcesReleased) && !run.stopping && s.runs[name] == run {
			delete(s.runs, name)
		}
		s.mu.Unlock()
		close(run.done)
		return r, err
	}
	run.driver = d
	stream, err := d.Events()
	if err != nil {
		s.mu.Lock()
		run.err = err
		s.mu.Unlock()
		close(run.done)
		return r, err
	}
	run.stream = stream
	run.readerDone = make(chan struct{})
	go s.consume(context.WithoutCancel(ctx), run, stream, run.readerDone)
	if _, err = s.runtimeStatus(name, func(status *resource.RuntimeStatus) {
		if status.State != "stopping" {
			*status = resource.RuntimeStatus{State: "starting"}
		}
	}); err != nil {
		s.mu.Lock()
		run.err = err
		s.mu.Unlock()
		return r, err
	}
	capabilities, err := d.Start(ctx)
	if err != nil {
		s.mu.Lock()
		run.err = err
		state := "unknown"
		if run.stopping {
			state = "stopping"
		}
		s.mu.Unlock()
		_, statusErr := s.runtimeStatus(name, func(status *resource.RuntimeStatus) {
			if status.State != "stopping" {
				*status = resource.RuntimeStatus{State: state}
			}
		})
		return r, errors.Join(err, statusErr)
	}
	applied := r.Metadata.Generation
	s.watchRuntimeProcess(context.WithoutCancel(ctx), run)
	s.mu.Lock()
	state := "running"
	if run.stopping || s.closing {
		state = "stopping"
	}
	s.mu.Unlock()
	r, err = s.runtimeStatus(name, func(status *resource.RuntimeStatus) {
		if status.State == "stopping" {
			state = "stopping"
		}
		*status = resource.RuntimeStatus{State: state, AppliedGeneration: applied, Capabilities: new(capabilities.Clone())}
	})
	s.mu.Lock()
	if err != nil {
		run.err = err
	} else {
		run.generation = r.Status.AppliedGeneration
		run.started = true
	}
	s.mu.Unlock()
	return r, err
}

var uuidSessionName = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func (s *Service) CreateSession(ctx context.Context, r resource.Session) (resource.Session, error) {
	result, err := s.createSession(ctx, r, nil)
	return result.Session, err
}

// CreateSessionWithInput accepts transient caller input exactly once during open.
func (s *Service) CreateSessionWithInput(ctx context.Context, input resource.SessionCreateInput) (resource.SessionCreated, error) {
	return s.createSession(ctx, resource.Session{Metadata: input.Metadata, Spec: input.Spec}, input.InitialInput)
}

func (s *Service) createSession(ctx context.Context, r resource.Session, initial *runtime.Input) (_ resource.SessionCreated, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.session.create")
	owned := false
	defer func() {
		if !owned {
			finishOperation(span, resultErr, "")
		}
	}()
	if err := ctx.Err(); err != nil {
		return resource.SessionCreated{}, err
	}
	if uuidSessionName.MatchString(r.Metadata.Name) {
		return resource.SessionCreated{}, &runtime.OperationError{Code: "invalid_argument", Reason: "session_name_is_uuid", Message: "Session creation name must not be a UUID"}
	}
	if err := validateMetadata(r.Metadata, true); err != nil {
		return resource.SessionCreated{Session: r}, err
	}
	if title, present := r.Metadata.Annotations[resource.SessionTitleAnnotation]; present {
		if err := resource.ValidateSessionTitle(title); err != nil {
			return resource.SessionCreated{}, err
		}
	}
	r.Metadata.Annotations = maps.Clone(r.Metadata.Annotations)
	r.Metadata.Labels = maps.Clone(r.Metadata.Labels)
	if r.Archived {
		return resource.SessionCreated{}, runtime.InvalidArgument("session archived flag is read-only on creation")
	}
	if r.Status.SessionID != "" || r.Status.State != "" || r.Status.AppliedGeneration != 0 || r.Status.RuntimeGeneration != 0 || r.Status.Capabilities != nil || r.Status.EffectiveTools != nil {
		return resource.SessionCreated{}, runtime.InvalidArgument("system status is read-only")
	}
	if !validName(r.Spec.RuntimeRef) {
		return resource.SessionCreated{}, runtime.InvalidArgument("invalid runtime reference")
	}
	if !filepath.IsAbs(r.Spec.Cwd) {
		return resource.SessionCreated{Session: r}, runtime.InvalidArgument("absolute cwd required")
	}
	if err := validateSessionConfig(r.Spec.SessionSpec); err != nil {
		return resource.SessionCreated{Session: r}, err
	}
	if r.Metadata.UID != "" || r.Metadata.Generation != 0 || r.Metadata.ResourceVersion != "" || !r.Metadata.CreatedAt.IsZero() {
		return resource.SessionCreated{Session: r}, runtime.InvalidArgument("system metadata is read-only")
	}
	if _, err := s.meta.GetSession(resource.SessionRef{Namespace: r.Metadata.Namespace, Name: r.Metadata.Name}); !errors.Is(err, store.ErrNotFound) {
		if err == nil {
			err = store.ErrConflict
		}
		return resource.SessionCreated{Session: r}, err
	}
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	startRuntime := run == nil || !run.started || run.stopping || run.admissionError() != nil
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return resource.SessionCreated{Session: r}, errors.New("service closing")
	}
	if startRuntime {
		if _, err := s.StartRuntime(ctx, r.Spec.RuntimeRef); err != nil {
			return resource.SessionCreated{Session: r}, err
		}
	}
	s.mu.Lock()
	run = s.runs[r.Spec.RuntimeRef]
	closing = s.closing
	s.mu.Unlock()
	if run == nil || closing {
		return resource.SessionCreated{Session: r}, errors.New("runtime unavailable")
	}
	span.SetAttributes(providerAttribute(run.provider))
	resolvedSpec, err := s.resolveSessionSpec(run, r.Spec.SessionSpec, true)
	if err != nil {
		return resource.SessionCreated{Session: r}, err
	}
	r.Spec.Config = resolvedSpec.Config
	var creator runtime.CreationDriver
	if initial != nil {
		copyInput, err := runtime.CopyInput(*initial)
		if err != nil {
			return resource.SessionCreated{}, err
		}
		initial = &copyInput
		var ok bool
		creator, ok = run.driver.(runtime.CreationDriver)
		if !ok {
			return resource.SessionCreated{}, runtime.Unsupported()
		}
		if err := creator.ValidateInitialInput(*initial); err != nil {
			return resource.SessionCreated{}, err
		}
	}
	s.mu.Lock()
	if s.closing || run.admissionError() != nil || !run.started || run.stopping {
		s.mu.Unlock()
		return resource.SessionCreated{Session: r}, errors.New("runtime unavailable")
	}
	a := runtime.Address{Namespace: r.Metadata.Namespace, SessionName: r.Metadata.Name}
	k := addressKey(a)
	if run.pending[k] != nil || len(run.pending)+len(run.lanes) >= queueCapacity {
		s.mu.Unlock()
		return resource.SessionCreated{Session: r}, store.ErrConflict
	}
	owner, cancel := context.WithCancel(context.WithoutCancel(ctx))
	op := &opening{address: a, done: make(chan struct{}), cancel: cancel}
	run.pending[k] = op
	s.mu.Unlock()
	removePending := func() { s.mu.Lock(); delete(run.pending, k); s.mu.Unlock() }
	if _, err := s.meta.GetSession(resource.SessionRef{Namespace: a.Namespace, Name: a.SessionName}); !errors.Is(err, store.ErrNotFound) {
		removePending()
		cancel()
		op.finish()
		if err == nil {
			err = store.ErrConflict
		}
		return resource.SessionCreated{Session: r}, err
	}
	type result struct {
		session resource.SessionCreated
		err     error
	}
	resultCh := make(chan result, 1)
	var settled *resource.SessionCreated
	owned = true
	go func() {
		defer op.finish()
		defer cancel()
		var receipt *runtime.InputReceipt
		value, err := func() (resource.Session, error) {
			var native runtime.DriverSession
			var err error
			if initial == nil {
				native, err = run.driver.OpenSession(owner, a, resolvedSpec)
			} else {
				native, err = creator.OpenSessionWithInput(owner, a, resolvedSpec, *initial)
			}
			receipt = native.InitialInputReceipt
			if err != nil && native.SessionID != "" {
				// Native thread exists even when its first dispatch receipt is uncertain.
				// Keep its original address and buffered facts until explicit settlement.
				cleanup := run.driver.CloseSession(context.WithoutCancel(owner), native.SessionID)
				s.mu.Lock()
				op.native = native
				op.released = cleanup == nil
				op.operationErr = err
				s.mu.Unlock()
				return resource.Session{}, errors.Join(err, cleanup)
			}
			if err != nil {
				if errors.Is(err, runtime.ErrResourcesReleased) {
					removePending()
					return r, err
				}
				// Unknown opens retain the original reservation.
				s.mu.Lock()
				op.operationErr = err
				s.mu.Unlock()
				return r, err
			}
			s.mu.Lock()
			op.native = native
			abandoned := op.abandoned || run.stopping && !run.processExited
			s.mu.Unlock()
			if invalid := resource.ValidateSessionID(native.SessionID); invalid != nil {
				cleanup := run.driver.CloseSession(context.WithoutCancel(owner), native.SessionID)
				s.mu.Lock()
				op.released = cleanup == nil
				if cleanup == nil {
					delete(run.pending, k)
				}
				s.mu.Unlock()
				if cleanup != nil {
					return resource.Session{}, errors.Join(&runtime.OperationError{Code: "outcome_unknown", Reason: "invalid_session_cleanup_unknown", Message: "Invalid native identity cleanup remains unsettled"}, cleanup)
				}
				return resource.Session{}, invalid
			}
			if abandoned {
				cleanup := run.driver.CloseSession(context.WithoutCancel(owner), native.SessionID)
				if cleanup == nil {
					removePending()
				}
				return resource.Session{}, errors.Join(unknownOutcome("create_outcome_unconfirmed", "Session creation outcome remains unconfirmed; inspect state before further action"), cleanup)
			}
			r.Status = resource.SessionStatus{SessionID: native.SessionID, State: events.Unknown, AppliedGeneration: 1, RuntimeGeneration: run.generation, Capabilities: new(native.Capabilities.Clone()), EffectiveTools: new(native.EffectiveTools)}
			unlock, err := s.sessionOperation(native.SessionID)
			if err != nil {
				cleanup := run.driver.CloseSession(context.WithoutCancel(owner), native.SessionID)
				s.mu.Lock()
				op.released = cleanup == nil
				op.operationErr = err
				s.mu.Unlock()
				return resource.Session{}, errors.Join(err, cleanup)
			}
			defer unlock()
			s.mu.Lock()
			op.requested = r
			s.mu.Unlock()
			r, err = s.meta.CreateSession(r)
			if err != nil {
				cleanup := run.driver.CloseSession(context.WithoutCancel(owner), native.SessionID)
				s.mu.Lock()
				op.released = cleanup == nil
				s.mu.Unlock()
				// Metadata may already be committed: retain reservation until explicit readback.
				return resource.Session{}, errors.Join(err, cleanup)
			}
			l := &lane{session: r, source: native.Source, queue: make(chan delivery, laneRetentionCapacity), done: make(chan struct{})}
			s.mu.Lock()
			l.err = op.err
			run.lanes[native.SessionID] = l
			if !abandoned {
				s.bindContextLocked(run, l)
			}
			for _, e := range op.events {
				if !native.Source.SameRun(e.Route().Source) {
					l.err = errors.New("creation event source mismatch")
					break
				}
				l.queue <- s.admitDeliveryLocked(l, e)
			}
			abandoned = op.abandoned || run.stopping && !run.processExited
			if !abandoned {
				delete(run.pending, k)
			}
			creationErr := l.err
			title := r.Metadata.Annotations[resource.SessionTitleAnnotation]
			if !abandoned && creationErr == nil && title != "" {
				settled = &resource.SessionCreated{Session: r, InitialInputReceipt: receipt}
			}
			s.mu.Unlock()
			go s.process(context.WithoutCancel(ctx), run, l)
			s.watchObservation(context.WithoutCancel(ctx), run, l, native)
			s.watchSessionProcess(context.WithoutCancel(ctx), run, l, native.SessionID, native.Source)
			if abandoned {
				cleanup := s.settleAbandoned(context.WithoutCancel(owner), run, l)
				if cleanup == nil {
					removePending()
				}
				return resource.Session{}, errors.Join(unknownOutcome("create_outcome_unconfirmed", "Session creation outcome remains unconfirmed; inspect state before further action"), cleanup)
			}
			if creationErr != nil {
				return resource.Session{}, creationErr
			}
			if title != "" {
				titleCtx, cancelTitle := context.WithTimeout(owner, sessionTitleTimeout)
				defer cancelTitle()
				if err := s.trySetSessionTitle(titleCtx, r, title, run); err != nil {
					slog.Warn("Session created but native title write failed", "session_id", native.SessionID, "error", err)
				}
			}
			op.finish()
			return r, nil
		}()
		if err != nil {
			receipt = nil
		}
		finishOperation(span, err, "")
		resultCh <- result{resource.SessionCreated{Session: value, InitialInputReceipt: receipt}, err}
	}()
	select {
	case value := <-resultCh:
		return value.session, value.err
	case <-ctx.Done():
		s.mu.Lock()
		if settled != nil {
			value := *settled
			s.mu.Unlock()
			return value, nil
		}
		op.abandoned = true
		s.mu.Unlock()
		return resource.SessionCreated{}, errors.Join(unknownOutcome("create_outcome_unconfirmed", "Session creation outcome remains unconfirmed; inspect state before further action"), ctx.Err())
	}
}

func (s *Service) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.SessionID != "" {
		if ref.Name != "" || ref.Namespace != "" {
			return resource.Session{}, runtime.InvalidArgument("session reference forms are mutually exclusive")
		}
		if err := resource.ValidateSessionID(ref.SessionID); err != nil {
			return resource.Session{}, err
		}
	} else if !validNamespace(ref.Namespace) || !validName(ref.Name) {
		return resource.Session{}, runtime.InvalidArgument("invalid session reference")
	}
	r, err := s.meta.GetSession(ref)
	if err == nil {
		err = resource.ValidateSessionID(r.Status.SessionID)
	}
	if err == nil {
		r = s.contextUsageForRead(r)
	}
	return r, err
}

func (s *Service) SendPrompt(ctx context.Context, ref resource.SessionRef, input runtime.Input) (runtime.InputReceipt, error) {
	if err := ctx.Err(); err != nil {
		return runtime.InputReceipt{}, err
	}
	r, resolveErr := s.GetSession(ref)
	if resolveErr != nil {
		return runtime.InputReceipt{}, resolveErr
	}
	input, err := runtime.CopyInput(input)
	if err != nil {
		return runtime.InputReceipt{}, err
	}
	return sessionWork(ctx, s, resource.SessionRef{SessionID: r.Status.SessionID}, sessionWorkOptions{operation: "mass.session.prompt", input: true, prompt: true}, func(owner context.Context, run *runBinding, id string) (runtime.InputReceipt, error) {
		// Admission holds the original lane through dispatch. A state event
		// already queued at this point cannot settle the new prompt.
		s.mu.Lock()
		l := run.lanes[id]
		previousIdlePrompt := l.idlePrompt
		previousSettledWork, previousSettledVersion := l.idleSettledWork, l.idleSettledVersion
		l.idlePrompt = promptIdleFence{dispatchFloor: l.idleVersion + 1}
		s.mu.Unlock()

		receipt, err := run.driver.SendPrompt(owner, id, input)
		s.mu.Lock()
		if promptNotApplied(receipt, err) {
			l.idlePrompt = previousIdlePrompt
			if l.idleSettledWork != previousIdlePrompt.work {
				l.idleSettledWork, l.idleSettledVersion = previousSettledWork, previousSettledVersion
			}
			l.idleAfterAdmission = true
		} else if receipt.Work != "" {
			l.idlePrompt.work = receipt.Work
		}
		s.mu.Unlock()
		return receipt, err
	})
}

func (s *Service) ListHistoryEvents(ref resource.SessionRef, q store.HistoryQuery) (store.HistoryPage, error) {
	r, err := s.GetSession(ref)
	if err != nil {
		return store.HistoryPage{}, err
	}
	return s.history.ListHistory(r.Status.SessionID, q)
}

// EventBroadcast resolves both Session references to the same realtime object.
// Resolving an offline Session never starts its Runtime.
func (s *Service) EventBroadcast(ref resource.SessionRef) (*events.EventBroadcast, error) {
	r, err := s.GetSession(ref)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, runtime.Unavailable("service_closing")
	}
	owned, err := s.sessionBroadcastLocked(r)
	if err != nil {
		return nil, err
	}
	owned.exposed = true
	return owned.broadcast, nil
}

func (s *Service) SubscribeEvents(ref resource.SessionRef) (*Subscription, error) {
	_, sub, err := s.subscribeEvents(ref, false)
	return sub, err
}

func (s *Service) subscribeEvents(ref resource.SessionRef, chat bool) (resource.Session, *Subscription, error) {
	r, err := s.GetSession(ref)
	if err != nil {
		return r, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return r, nil, runtime.Unavailable("service_closing")
	}
	owned, err := s.sessionBroadcastLocked(r)
	if err != nil {
		return r, nil, err
	}
	if chat {
		sub, err := owned.broadcast.SubscribeWithSource()
		return r, sub, err
	}
	sub, err := owned.broadcast.Subscribe()
	return r, sub, err
}

func (s *Service) consume(ctx context.Context, run *runBinding, stream events.Stream, readerDone chan struct{}) {
	defer close(readerDone)
	for {
		e, err := stream.Next(ctx)
		if err != nil {
			s.mu.Lock()
			stopping := run.stopping
			s.mu.Unlock()
			if !errors.Is(err, io.EOF) || !stopping {
				s.telemetry.recordEventFailure(ctx, "driver_stream")
				s.mu.Lock()
				if errors.Is(err, io.EOF) {
					err = unknownOutcome("runtime_stream_unexpected_eof", "Runtime event stream ended unexpectedly; inspect state before further action")
				}
				run.err = err
				run.streamErr = err
				unresolved := make([]*lane, 0, len(run.lanes))
				for _, l := range run.lanes {
					if l.load != nil && !l.load.complete.Load() {
						unresolved = append(unresolved, l)
					}
				}
				s.mu.Unlock()
				for _, l := range unresolved {
					s.failLoad(ctx, run, l, "failed", err)
				}
			}
			s.clearRunContextBindings(run)
			close(run.done)
			return
		}
		route := e.Route()
		s.mu.Lock()
		pending := run.pending[addressKey(runtime.Address{Namespace: route.Namespace, SessionName: route.SessionName})]
		if pending != nil && pending.buffering {
			if len(pending.events) >= queueCapacity {
				run.pauseReaderLocked(&retainedDelivery{entry: delivery{item: e}, opening: pending})
				s.mu.Unlock()
				return
			}
			pending.events = append(pending.events, e)
			s.mu.Unlock()
			continue
		}
		l := run.lanes[route.SessionID]
		if original := run.retired[route.Source.WithWork("")]; original != nil {
			l = original
		}
		if l == nil {
			op := run.pending[addressKey(runtime.Address{Namespace: route.Namespace, SessionName: route.SessionName})]
			if op != nil {
				if len(op.events) == queueCapacity {
					op.err = errors.New("creation event buffer exhausted; stream responsibility retained")
					run.err = op.err
					run.pauseReaderLocked(&retainedDelivery{entry: delivery{item: e}})
					s.mu.Unlock()
					return
				} else {
					op.events = append(op.events, e)
				}
			} else {
				run.err = errors.New("unbound session event; original delivery retained")
				run.pauseReaderLocked(&retainedDelivery{entry: delivery{item: e}})
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}
		oldSource := run.retired[route.Source.WithWork("")] == l
		var started *events.LoadControl
		if l.load != nil && l.source == (events.Source{}) && l.load.source == (events.Source{}) {
			p := e.Control
			if p != nil && route.Source.SameRun(route.Source) && p.LoadID == l.load.id && (p.Phase == "started" || p.Phase == "failed" || p.Phase == "canceled") && route.Namespace == l.session.Metadata.Namespace && route.SessionName == l.session.Metadata.Name {
				l.source = route.Source.WithWork("")
				l.load.source = l.source
				s.bindContextLocked(run, l)
				if p.Phase == "started" && p.Validate() == nil {
					started = p
				}
			}
		}
		if !oldSource && !l.source.SameRun(route.Source) || !sessionRouteMatches(route, l.session) {
			// Old run facts cannot mutate or poison the current lane.
			s.mu.Unlock()
			continue
		}
		entry := s.admitDeliveryLocked(l, e)
		// Normal delivery has 128 queued slots. The same channel reserves a
		// further 128 for the original closing source, never a forwarding queue.
		// Retired/already-closing owners retain the pre-existing fallback policy.
		if l.queuedDelivery() >= queueCapacity && !l.overloaded && !l.closing && !oldSource {
			l.overloaded = true
			l.closing = true
			s.clearContextBindingLocked(l)
			diagnostic, diagnosticErr := events.NewEvent(events.EventBase{
				EventID: uuid.NewString(), Namespace: route.Namespace, SessionName: route.SessionName,
				SessionID: route.SessionID, Time: time.Now(),
			}, events.SessionError{Reason: sessionDeliveryOverloaded, Message: "Session delivery exceeded 128 queued events; owned close started; cleanup remains unsettled until confirmed"}, route.Source)
			if diagnosticErr == nil {
				l.queue <- delivery{item: events.StreamItem{Event: diagnostic}}
			}
			if l.load != nil && !l.load.complete.Load() {
				go s.failLoad(ctx, run, l, "failed", runtime.Exhausted(sessionDeliveryOverloaded))
			} else {
				go s.closeOverloaded(ctx, run, l.session.Status.SessionID, l.source)
			}
		}
		if !l.offer(entry) {
			run.pauseReaderLocked(&retainedDelivery{entry: entry, owner: l})
			settling := (!oldSource || l.closingRestore) && run.lanes[route.SessionID] == l &&
				(l.settlingDelivery || run.stop != nil && run.stop.settlingDelivery)
			s.mu.Unlock()
			if !settling {
				slog.WarnContext(ctx, "Runtime delivery paused with a retained event",
					"session_id", route.SessionID, "provider", providerAttribute(run.provider).Value.AsString(), "reason", "queue_capacity")
			}
			return
		}
		s.mu.Unlock()
		if started != nil {
			s.watchSessionProcess(ctx, run, l, started.SessionID, started.Source)
		}
		if marker := e.Control; marker != nil && marker.Phase == "native_completed" && l.load != nil && marker.LoadID == l.load.id && marker.Validate() == nil {
			// The reader may run ahead of a blocked append or required handler.
			// Record native exhaustion without granting local delivery authority.
			h := l.load
			h.mu.Lock()
			if !h.nativeTerminal && !h.complete.Load() {
				h.status.NativeCompleted = true
				if h.status.Error == nil {
					h.status.Phase = "native_completed"
				}
				_ = s.writeLoad(l)
			}
			h.mu.Unlock()
		}
	}
}

// One bounded cleanup attempt per overloaded owner, outside the Runtime reader.
// A timeout/unknown close leaves closing plus original delivery responsibility;
// CloseSession/StopRuntime can explicitly settle it without replacing a Driver.
func (s *Service) closeOverloaded(ctx context.Context, run *runBinding, id string, source events.Source) {
	ctx, cancel := context.WithTimeout(ctx, overloadCloseTimeout)
	defer cancel()
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	ctx, span := s.telemetry.start(ctx, "mass.session.close")
	span.SetAttributes(attribute.String("trigger", "overload"))
	ctx = closetrace.Bind(ctx, id, providerAttribute(run.provider).Value.AsString())
	_, err := s.closeOverloadedSession(ctx, resource.SessionRef{SessionID: id}, run, source)
	if err != nil {
		closetrace.Warn(ctx, "overloaded Session cleanup unsettled", "outcome", operationOutcome(err))
	}
	finishOperation(span, err, "")
}

func (s *Service) fail(l *lane, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l.err = err
}

func (s *Service) commitHistory(event events.SessionEvent) error {
	return s.commitHistoryBatch([]events.SessionEvent{event})
}

func (s *Service) commitHistoryBatch(batch []events.SessionEvent) error {
	id := batch[0].SessionID
	return s.retryHistoryCommit(func() error {
		_, err := s.history.Append(id, batch)
		return err
	})
}

func (s *Service) retryHistoryCommit(commit func() error) error {
	err := commit()
	// Only unresolved WAL outcomes use this sentinel. SQLite projection
	// failures do not pass through the append path.
	for attempt, delay := 0, historyRetryDelay; attempt < historyRetryAttempts && errors.Is(err, store.ErrReplicaNotReady); attempt, delay = attempt+1, delay*2 {
		timer := time.NewTimer(delay)
		select {
		case <-s.stopHistoryRetry:
			timer.Stop()
			return err
		case <-timer.C:
		}
		select {
		case <-s.stopHistoryRetry:
			return err
		default:
		}
		err = commit()
	}
	return err
}

func (s *Service) process(ctx context.Context, run *runBinding, l *lane) {
	defer close(l.done)
	publicationFailed := false
	var ready []delivery
	var publishFacts map[string]struct{}
	var deferred *delivery
	for {
		var entry delivery
		committed := len(ready) > 0
		switch {
		case committed:
			entry, ready = ready[0], ready[1:]
			s.releaseHistoryLookahead(l)
		case deferred != nil:
			entry, deferred = *deferred, nil
			s.releaseHistoryLookahead(l)
		default:
			var ok bool
			entry, ok = <-l.queue
			if !ok {
				return
			}
		}
		s.resumeDeliveryOnDequeue(ctx, run, l)
		if entry.barrier != nil {
			close(entry.barrier)
			continue
		}
		if control := entry.item.Control; control != nil {
			s.loadMarker(ctx, run, l, *control)
			s.mu.Lock()
			s.scheduleIdleLocked(ctx, run, l)
			s.mu.Unlock()
			continue
		}
		e := entry.item.Event
		if err := e.Validate(); err != nil {
			s.fail(l, err)
			s.failLoad(ctx, run, l, "failed", err)
			continue
		}
		if err := s.validateLoadEvent(l, e); err != nil {
			s.failLoad(ctx, run, l, "failed", err)
			continue
		}
		if e.Persistent() && !committed {
			var batch []events.SessionEvent
			batch, ready, deferred = s.collectHistory(l, entry)
			live, _ := s.history.(liveHistoryStore)
			// Keep the same pre-append boundary across retries. A prefix
			// retained by an unacknowledged write is still new to this lane.
			var before uint64
			captured := false
			appendBatch := func() error {
				// History load progress uses a durable ID for every replay
				// event. Ordinary runtime output can publish on write.
				if live != nil && e.Replay == nil {
					var err error
					publishFacts, err = live.AppendLive(e.SessionID, batch)
					return err
				}
				if !captured {
					_, tail, err := s.history.CommittedBounds(e.SessionID, "")
					if err != nil {
						return err
					}
					before, captured = tail, true
				}
				if _, err := s.history.Append(e.SessionID, batch); err != nil {
					return err
				}
				publishFacts = make(map[string]struct{}, len(batch))
				for _, fact := range batch {
					position, err := s.history.CommittedPosition(e.SessionID, fact.EventID)
					if err != nil {
						return err
					}
					if position == 0 {
						return errors.New("committed history event missing a WAL position")
					}
					if position > before {
						publishFacts[fact.EventID] = struct{}{}
					}
				}
				return nil
			}
			if err := s.retryHistoryCommit(appendBatch); err != nil {
				s.telemetry.recordEventFailure(ctx, "history_commit")
				retry := &historyCommitRetry{request: make(chan chan error), recovered: make(chan struct{})}
				s.mu.Lock()
				if l.err == nil {
					l.err = &historyCommitFailure{cause: err}
				}
				l.commitErr = err
				l.historyRetry = retry
				run.signalHistoryChangedLocked()
				if l.deliveryFailed != nil {
					close(l.deliveryFailed)
				}
				s.mu.Unlock()
				s.failLoad(ctx, run, l, "failed", err)
				for {
					response := <-retry.request
					err = appendBatch()
					if err == nil {
						s.mu.Lock()
						l.commitErr = nil
						l.historyRetry = nil
						l.deliveryFailed = nil
						close(retry.recovered)
						s.mu.Unlock()
						response <- nil
						break
					}
					response <- err
				}
			}
		}
		duplicate := false
		if e.Persistent() {
			_, publish := publishFacts[e.EventID]
			duplicate = !publish
			delete(publishFacts, e.EventID)
		}
		if duplicate {
			// A duplicate consumed its queue slot but must not replay state
			// transitions or Handler effects. Retire only its queue fence.
			s.mu.Lock()
			if entry.idleChangeVersion != 0 && !l.closing && l.source.SameRun(e.Source()) {
				l.idleChangeApplied = max(l.idleChangeApplied, entry.idleChangeVersion)
				s.scheduleIdleLocked(ctx, run, l)
			}
			s.mu.Unlock()
			continue
		}
		s.mu.Lock()
		if entry.idleChangeVersion != 0 && !l.closing && l.source.SameRun(e.Source()) {
			l.idleChangeApplied = max(l.idleChangeApplied, entry.idleChangeVersion)
			switch payload := e.Payload().(type) {
			case events.StateUpdate:
				l.stateObserved = true
				l.observedState = events.Unknown
				l.idleObservationVersion = entry.idleChangeVersion
				if payload.State != nil {
					l.observedState = *payload.State
				}
				source := e.Source()
				if work := source.Work(); source.WorkTerminal() && (l.idlePrompt.work == "" || l.idlePrompt.work == work) {
					l.idleSettledWork = work
					l.idleSettledVersion = entry.idleChangeVersion
				}
			case events.ToolChunk:
				if l.activeTools == nil {
					l.activeTools = map[string]struct{}{}
				}
				l.activeTools[payload.ToolCallID] = struct{}{}
			case events.ToolCall:
				switch payload.Status {
				case "completed", "failed", "declined":
					delete(l.activeTools, payload.ToolCallID)
				default:
					if l.activeTools == nil {
						l.activeTools = map[string]struct{}{}
					}
					l.activeTools[payload.ToolCallID] = struct{}{}
				}
			case events.ToolResult:
				delete(l.activeTools, payload.ToolCallID)
			case events.InteractionRequested:
				// Admission stamps only blocking interaction requests.
				if l.interactions == nil {
					l.interactions = map[string]struct{}{}
				}
				l.interactions[string(payload.Interaction)] = struct{}{}
			case events.InteractionClosed:
				delete(l.interactions, string(payload.Interaction))
			}
		}
		s.scheduleIdleLocked(ctx, run, l)
		s.mu.Unlock()
		if !publicationFailed {
			err := s.publish(l.session, e)
			// A required handler may have partially delivered this UUID. Never
			// retry it or let later load facts overtake its failed publication.
			if err != nil {
				s.telemetry.recordEventFailure(ctx, "realtime_publish")
				slog.Warn("realtime publication failed", "error", err, "session_id", e.SessionID)
				s.mu.Lock()
				l.publicationErr = errors.Join(l.publicationErr, err)
				s.mu.Unlock()
				if l.load != nil && !l.load.complete.Load() {
					publicationFailed = true
				}
				s.failLoad(ctx, run, l, "failed", err)
			}
		}
		if l.load != nil && e.Persistent() && e.Replay != nil {
			l.load.mu.Lock()
			l.load.status.LastCommittedEventID = e.EventID
			statusErr := s.writeLoad(l)
			l.load.mu.Unlock()
			if statusErr != nil {
				s.failLoad(ctx, run, l, "failed", statusErr)
			}
		}

		if request, ok := e.Payload().(events.InteractionRequested); ok && s.policy != nil {
			run.admission.RLock()
			s.mu.Lock()
			allowed := !s.closing && !run.stopping && !l.closing && !l.releasing && !s.sessionCloseAcceptedLocked(e.SessionID) && l.err == nil && (l.load == nil || l.load.complete.Load()) && l.source.SameRun(e.Source())
			if allowed {
				l.admission.RLock()
			}
			s.mu.Unlock()
			if allowed {
				if answer, handled := s.policy(request); handled {
					if _, err := run.driver.AnswerInteraction(ctx, e.SessionID, string(request.Interaction), answer); err != nil {
						s.fail(l, err)
					}
				}
				s.mu.Lock()
				s.releaseLaneAdmissionLocked(ctx, run, l, false)
				s.mu.Unlock()
			}
			run.admission.RUnlock()
		}
	}
}

// Shutdown seals application admission and uses the same normal stop coordinator.
func (s *Service) Shutdown(ctx context.Context) error {
	// Accepted facts can still settle while shutdown is draining, up to the
	// caller's cancellation. Any failed fact remains owned by its lane.
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-s.stopHistoryRetry:
		default:
			close(s.stopHistoryRetry)
		}
	})
	defer func() {
		if ctx.Err() == nil {
			stop()
		}
	}()
	s.mu.Lock()
	s.closing = true
	names := make([]string, 0, len(s.runs))
	for name, run := range s.runs {
		for _, l := range run.lanes {
			stopIdleTimerLocked(l)
		}
		names = append(names, name)
	}
	s.mu.Unlock()
	// Independent runtimes drain concurrently within the bounded runtime limit.
	results := make(chan error, len(names))
	for _, name := range names {
		go func(name string) { _, err := s.StopRuntime(ctx, name); results <- err }(name)
	}
	var result error
	for range names {
		result = errors.Join(result, <-results)
	}
	s.mu.Lock()
	broadcasts := make([]*events.EventBroadcast, 0, len(s.broadcasts))
	for _, owned := range s.broadcasts {
		// Failed Runtime stops retain their live delivery owners. Independently
		// settled upstreams can still release their own realtime resources.
		if s.runs[owned.runtimeName] == nil {
			broadcasts = append(broadcasts, owned.broadcast)
		}
	}
	s.mu.Unlock()
	for _, b := range broadcasts {
		result = errors.Join(result, b.Close())
	}
	return errors.Join(result, s.stopContextProjection())
}

// Cancel targets the original lane and remains available during drain. A receipt
// records only dispatch/acknowledgment; native termination must still be observed.
func (s *Service) Cancel(ctx context.Context, ref resource.SessionRef) (runtime.CancelReceipt, error) {
	return sessionWork(ctx, s, ref, sessionWorkOptions{operation: "mass.session.cancel", canceling: true, rearmIdle: true}, func(owner context.Context, run *runBinding, id string) (runtime.CancelReceipt, error) {
		return run.driver.Cancel(owner, id)
	})
}

// ReconcileHistory is an explicit experiment-only settlement operation. It does
// not reopen input admission. No original UUID or event content is regenerated.
func (s *Service) ReconcileHistory(ctx context.Context, ref resource.SessionRef) error {
	r, err := s.GetSession(ref)
	if err != nil {
		return err
	}
	s.mu.Lock()
	run := s.runs[r.Spec.RuntimeRef]
	if run == nil {
		s.mu.Unlock()
		return errors.New("original owner unavailable")
	}
	l := run.lanes[r.Status.SessionID]
	if l == nil || l.historyRetry == nil {
		s.mu.Unlock()
		return errors.New("no pending history commit")
	}
	retry := l.historyRetry
	s.mu.Unlock()
	if err := retry.reconcile(ctx); err != nil {
		return err
	}
	if l.load != nil {
		// Explicit local reconciliation does not repeat native cleanup.
		// Re-evaluate its delivery proof after the original queue drains.
		settleCtx := context.WithoutCancel(ctx)
		go func() {
			<-l.load.cleanupDone
			if s.drainLane(settleCtx, l) != nil {
				return
			}
			l.load.mu.Lock()
			defer l.load.mu.Unlock()
			if l.load.cleanupErr == nil {
				l.load.status.CleanupCompleted = true
				_ = s.writeLoad(l)
			}
		}()
	}
	return nil
}

func (s *Service) retryLaneHistory(ctx context.Context, l *lane) error {
	s.mu.Lock()
	retry := l.historyRetry
	s.mu.Unlock()
	if retry == nil {
		return nil
	}
	return retry.reconcile(ctx)
}

func (retry *historyCommitRetry) reconcile(ctx context.Context) error {
	response := make(chan error, 1)
	select {
	case retry.request <- response:
	case <-retry.recovered:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-response:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReconcileDelivery resumes the original sole consumer after explicit overload
// settlement.
func (s *Service) ReconcileDelivery(ctx context.Context, name string) error {
	s.mu.Lock()
	run := s.runs[name]
	s.mu.Unlock()
	if run == nil {
		return errors.New("original owner unavailable")
	}
	if err := lockOperation(ctx, &run.op); err != nil {
		return err
	}
	defer run.op.Unlock()
	s.mu.Lock()
	retained := run.blocked
	s.mu.Unlock()
	if retained == nil {
		return errors.New("no retained delivery")
	}
	return s.handoffDelivery(ctx, run, retained)
}

func (s *Service) handoffDelivery(ctx context.Context, run *runBinding, retained *retainedDelivery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if run.blocked != retained {
		s.mu.Unlock()
		return nil
	}
	l := retained.destination(run)
	if l == nil {
		s.mu.Unlock()
		return errors.New("original lane not settled")
	}
	if s.tryHandoffLocked(ctx, run, retained, l) {
		s.mu.Unlock()
		return nil
	}
	if retained.routed == nil {
		retained.routed = make(chan struct{})
	}
	routed := retained.routed
	retained.waiters++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		retained.waiters--
		if retained.waiters == 0 {
			retained.routed = nil
		}
		s.mu.Unlock()
	}()
	select {
	case <-routed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (retained *retainedDelivery) destination(run *runBinding) *lane {
	if retained.opening != nil {
		return nil // The verified buffered prefix must enter its lane first.
	}
	route := retained.entry.item.Route()
	l := run.lanes[route.SessionID]
	if original := run.retired[route.Source.WithWork("")]; original != nil {
		l = original
	} else if l != nil && !l.source.SameRun(route.Source) {
		l = nil
	}
	if l == nil || retained.owner != nil && l != retained.owner || !sessionRouteMatches(route, l.session) {
		return nil
	}
	return l
}

// queuedDelivery is called under Service.mu. The current event is not queued.
func (l *lane) queuedDelivery() int {
	return len(l.queue) + l.historyLookahead
}

func (l *lane) offer(entry delivery) bool {
	queued := l.queuedDelivery()
	if queued >= cap(l.queue) || !l.overloaded && queued >= queueCapacity {
		return false
	}
	select {
	case l.queue <- entry:
		return true
	default:
		return false
	}
}

func (s *Service) resumeDeliveryOnDequeue(ctx context.Context, run *runBinding, l *lane) {
	s.mu.Lock()
	defer s.mu.Unlock()
	retained := run.blocked
	if retained == nil {
		return
	}
	settling := l.settlingDelivery || run.stop != nil && run.stop.settlingDelivery
	if retained.waiters > 0 && retained.destination(run) == l || settling && retained.ownedBy(run, l) && run.lanes[l.session.Status.SessionID] == l {
		s.tryHandoffLocked(ctx, run, retained, l)
	}
}

func (s *Service) tryHandoffLocked(ctx context.Context, run *runBinding, retained *retainedDelivery, l *lane) bool {
	if !l.offer(retained.entry) {
		return false
	}
	s.restartReaderLocked(ctx, run, retained)
	return true
}

func (run *runBinding) pauseReaderLocked(retained *retainedDelivery) {
	run.blocked = retained
	for _, op := range run.pending {
		if op.cancelClose != nil {
			op.cancelClose()
		}
	}
}

func (s *Service) restartReaderLocked(ctx context.Context, run *runBinding, retained *retainedDelivery) {
	run.blocked = nil
	if retained.routed != nil {
		close(retained.routed)
	}
	previous := run.readerDone
	next := make(chan struct{})
	run.readerDone = next
	go func() {
		<-previous
		s.consume(context.WithoutCancel(ctx), run, run.stream, next)
	}()
}

// Called only by the original opening owner. Stop waits op.done before touching
// this lane, so late cleanup must not wait on Stop's runtime operation mutex.
func (s *Service) settleAbandoned(ctx context.Context, run *runBinding, l *lane) error {
	s.mu.Lock()
	l.closing = true
	s.clearContextBindingLocked(l)
	s.mu.Unlock()
	ref := resource.SessionRef{SessionID: l.session.Status.SessionID}
	if _, err := s.sessionStatus(ref, func(r *resource.Session) { r.Status.State = "closing" }); err != nil {
		return err
	}
	if err := run.driver.CloseSession(ctx, ref.SessionID); err != nil {
		return err
	}
	if err := s.drainLane(ctx, l); err != nil {
		return err
	}
	if _, err := s.sessionStatus(ref, func(r *resource.Session) { offlineStatus(r) }); err != nil {
		return err
	}
	s.mu.Lock()
	s.retireLane(run, l)
	s.mu.Unlock()
	return nil
}

func (s *Service) publish(r resource.Session, e events.SessionEvent) error {
	s.mu.Lock()
	owned, err := s.sessionBroadcastLocked(r)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	ref := owned.projection.ref
	if e.Namespace != ref.Namespace || e.SessionName != ref.Name || e.SessionID != ref.SessionID {
		s.mu.Unlock()
		return errors.New("broadcast session mismatch")
	}
	owned.publishers++
	s.mu.Unlock()
	if err := owned.projection.Handle(e); err != nil {
		slog.Warn("state observation rejected", "error", err, "session_id", e.SessionID)
	}
	err = owned.broadcast.Publish(e)
	s.mu.Lock()
	owned.publishers--
	s.mu.Unlock()
	return err
}

// sessionBroadcastLocked requires s.mu; public admission and ongoing publication
// share construction without sealing final events during shutdown.
func (s *Service) sessionBroadcastLocked(r resource.Session) (*sessionBroadcast, error) {
	if owned := s.broadcasts[r.Status.SessionID]; owned != nil {
		return owned, nil
	}
	if len(s.broadcasts) >= s.nextBroadcastSweep {
		s.sweepBroadcastsLocked()
	}
	h := s.newStateHandler(r, queueCapacity, stateHandlerCloseTimeout)
	b, err := events.NewBroadcastWithObservers(r.Metadata.Namespace, r.Metadata.Name, r.Status.SessionID, queueCapacity, h, s.observerSlots)
	if err != nil {
		return nil, errors.Join(err, h.Close())
	}
	owned := &sessionBroadcast{broadcast: b, projection: h, runtimeName: r.Spec.RuntimeRef}
	s.broadcasts[r.Status.SessionID] = owned
	return owned, nil
}

// Unexposed broadcasts are an internal cache. Only discard idle entries that
// no caller can publish to, subscribe to, or register a handler on directly.
func (s *Service) sweepBroadcastsLocked() {
	for id, owned := range s.broadcasts {
		run := s.runs[owned.runtimeName]
		if owned.exposed || owned.publishers != 0 || (run != nil && run.lanes[id] != nil) || owned.broadcast.HasObservers() {
			continue
		}
		if owned.projection.idle() {
			// The only handler is the idle projection. No user callback runs.
			if err := owned.broadcast.Close(); err == nil {
				delete(s.broadcasts, id)
			}
		}
	}
	s.nextBroadcastSweep = max(min(queueCapacity, cap(s.observerSlots)), 2*len(s.broadcasts))
}
