// Package service owns persistent resource orchestration and commit-before-publish.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"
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
	ListRuntimePage(resource.RuntimeQuery, resource.PageRequest) (resource.RuntimePage, error)
	UpdateRuntime(string, resource.RuntimeSpec) (resource.Runtime, error)
	DeleteRuntime(string) error
	StopRuntime(context.Context, string) (resource.Runtime, error)
	StartRuntime(context.Context, string) (resource.Runtime, error)
	ListRuntimeModels(context.Context, string, bool) (resource.RuntimeModelCatalog, error)
}
type SessionService interface {
	HandoffSession(context.Context, resource.SessionRef, resource.SessionHandoff) (resource.SessionTransition, error)
	HandoffSessionV7(context.Context, resource.SessionRef, resource.SessionHandoffTarget) (resource.SessionTransition, error)
	Inject(context.Context, resource.SessionRef, runtime.Input) (runtime.InjectReceipt, error)
	SetSessionConfig(context.Context, resource.SessionRef, runtime.ConfigChange) (resource.ConfigUpdated, error)
	ResolveSession(namespace, nameOrID string) (resource.SessionRef, error)
	CreateSession(context.Context, resource.Session) (resource.Session, error)
	CreateSessionWithInput(context.Context, resource.SessionCreateInput) (resource.SessionCreated, error)
	GetSession(resource.SessionRef) (resource.Session, error)
	ListSessions(resource.SessionQuery) (resource.SessionPage, error)
	ArchiveSession(resource.SessionRef) (resource.Session, error)
	ArchiveSessionWithForce(context.Context, resource.SessionRef, bool) (resource.Session, error)
	UnarchiveSession(resource.SessionRef) (resource.Session, error)
	CloseSession(context.Context, resource.SessionRef) (resource.Session, error)
	CloseSessionWithPrecondition(context.Context, resource.SessionRef, *resource.SessionClosePrecondition) (resource.Session, error)
	ResumeSessionWithOptions(context.Context, resource.SessionRef, resource.SessionResume) (resource.SessionTransition, error)
	ResumeSessionV7(context.Context, resource.SessionRef, resource.SessionResumeV7) (resource.Session, error)
	LoadSession(context.Context, resource.SessionLoad) (resource.SessionLoadAccepted, error)
	ImportSession(context.Context, resource.Metadata, resource.SessionSpec, string) (resource.Session, error)
	CancelHistoryLoad(context.Context, resource.SessionRef, string) (resource.HistoryLoadStatus, error)
	SendPrompt(context.Context, resource.SessionRef, runtime.Input) (runtime.InputReceipt, error)
	SendPromptV7(context.Context, resource.SessionRef, runtime.Input, *resource.SessionPromptPrecondition) (runtime.InputReceipt, error)
	Cancel(context.Context, resource.SessionRef) (runtime.CancelReceipt, error)
	AnswerInteraction(context.Context, resource.SessionRef, string, any) (runtime.InteractionReceipt, error)
	ListHistoryEvents(resource.SessionRef, store.HistoryQuery) (store.HistoryPage, error)
	SubscribeEvents(resource.SessionRef) (*Subscription, error)
	SubscribeChatEvents(resource.SessionRef) (*ChatSubscription, error)
}
type runBinding struct {
	id            string
	runtimeName   string
	runtimeUID    string
	provider      string
	core          runtime.Core
	generation    uint64
	done          chan struct{}
	err           error
	pending       map[string]*opening
	lanes         map[string]*lane
	retired       map[*sessionBinding]*lane
	op            sync.Mutex
	admission     sync.RWMutex
	started       bool
	stopping      bool
	processExited bool
	stop          *runtimeStop
	coreStopped   bool
	process       agent.LocalProcess
	drained       bool

	historyChanged chan struct{}
}

type retainedDelivery struct {
	binding      *sessionBinding
	entry        delivery
	diagnostic   *events.SessionEvent
	terminal     bool
	owner        *lane
	opening      *opening
	waiters      int
	backpressure bool
	routed       chan struct{}
}

func (retained *retainedDelivery) ownedBy(run *runBinding, l *lane) bool {
	return l != nil && retained.owner == l &&
		l.source.SameRun(retained.entry.item.Route().Source) && retained.destination(run) == l
}

func (run *runBinding) admissionError() error {
	return run.err
}

type opening struct {
	handoff           bool
	discard           bool
	binding           *sessionBinding
	cancel            context.CancelFunc // Stop requests cleanup; the opening owner still proves release.
	cancelClose       context.CancelFunc
	restoring         bool
	buffering         bool
	address           runtime.Address
	events            []events.StreamItem
	err               error
	streamInterrupted bool
	operationErr      error
	done              chan struct{}
	doneOnce          sync.Once
	abandoned         bool
	native            runtime.SessionInfo
	requested         resource.Session
	released          bool
	processExited     bool
}

func (o *opening) finish() {
	o.doneOnce.Do(func() { close(o.done) })
}

type delivery struct {
	item      events.StreamItem
	barrier   chan struct{}
	submitted *events.InputJournal
	business  bool // charged by admitDeliveryLocked until processing begins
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
	ledger              *dialogueState
	parked              bool
	handoffCleaning     bool
	route               uint64
	resumeInput         sync.Mutex // serialize explicit inputs sharing this restored connection
	binding             *sessionBinding
	inputInFlight       bool // protected by Service.mu
	promptInFlight      string
	pendingRequests     map[agent.InteractionRef]struct{}
	configMu            sync.Mutex
	unconfirmedConfig   map[agent.ConfigID]struct{}
	load                *historyLoad
	admission           sync.RWMutex
	releasing           bool
	processExited       bool
	nativeClosed        bool
	nativeCloseErr      error // Explicit Close result when native release is proven.
	observedState       events.SessionState
	stateObserved       bool
	stateVersion        uint64
	lastWorkState       events.SessionState
	workStateCaptured   bool
	session             resource.Session
	source              events.Source
	queue               *deliveryQueue
	submissionReserved  bool
	orderSubmitted      bool
	historyLookahead    int // dequeued lookahead still charged to the queue, under Service.mu
	done                chan struct{}
	err                 error
	closing             bool
	overloaded          bool
	settlingDelivery    bool
	closeAttempt        *laneClose
	historyRetry        *historyCommitRetry
	commitErr           error
	deliveryFailed      chan struct{}
	publicationErr      error
	idleTimer           Timer
	idleVersion         uint64
	contextBindingOrder uint64 // protected by Service.mu
	tokens              tokenAccumulator
	latestUsage         contextObservation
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
	startup            sync.RWMutex
	imports            int
	mu                 sync.Mutex
	runs               map[string]*runBinding
	broadcasts         map[string]*sessionBroadcast
	observerSlots      chan struct{}
	nextBroadcastSweep int
	sessionOps         map[string]*sessionOperation
	closing            bool
	resumes            map[string]*resumeAttempt
	resumeSlots        chan struct{}
	idleTimeout        time.Duration
	clock              Clock
	telemetry          serviceTelemetry

	contextMu                 sync.Mutex
	contextCommitMu           sync.Mutex
	contextBindings           map[string]contextBinding
	nextContextBindingOrder   uint64
	contextProjections        chan struct{}
	pendingUsage              map[string]contextObservation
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
		resumes:       make(map[string]*resumeAttempt),
		resumeSlots:   make(chan struct{}, queueCapacity),
		idleTimeout:   options.SessionIdleTimeout,
		clock:         clock,

		contextBindings:       map[string]contextBinding{},
		contextProjections:    make(chan struct{}, 1),
		contextProjectionStop: make(chan struct{}),
		contextProjectionDone: make(chan struct{}),
		stopHistoryRetry:      make(chan struct{}),
	}
	s.configureTelemetry(options)
	go s.runContextProjection()
	return s
}

func (s *Service) AnswerInteraction(ctx context.Context, ref resource.SessionRef, interaction string, answer any) (runtime.InteractionReceipt, error) {
	notSent := runtime.InteractionReceipt{Interaction: interaction, Evidence: runtime.Acceptance{Sent: runtime.Bool(false)}}
	if err := ctx.Err(); err != nil {
		return notSent, err
	}
	r, resolveErr := s.readSession(ref)
	if resolveErr != nil {
		return notSent, resolveErr
	}
	ref = resource.SessionRef{SessionID: r.Status.SessionID}
	if interaction == "" || !utf8.ValidString(interaction) {
		return notSent, runtime.InvalidArgument("invalid interaction reference")
	}
	if err := events.CheckDynamicJSON(answer); err != nil {
		return notSent, runtime.InvalidArgument("invalid JSON answer")
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		return notSent, runtime.InvalidArgument("invalid JSON answer")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err = decoder.Decode(&answer); err != nil {
		return notSent, runtime.InvalidArgument("invalid JSON answer")
	}
	return sessionWork(ctx, s, ref, sessionWorkOptions{operation: "mass.session.answer", route: &r}, notSent, func(owner context.Context, run *runBinding, lane *lane) (runtime.InteractionReceipt, error) {
		evidence, err := lane.binding.AnswerInteraction(owner, interaction, answer)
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
func (s *Service) StartRuntime(ctx context.Context, name string) (resource.Runtime, error) {
	value, _, err := s.startRuntime(ctx, name)
	return value, err
}

func (s *Service) startRuntime(ctx context.Context, name string) (_ resource.Runtime, _ *runBinding, resultErr error) {
	ctx, span := s.telemetry.start(ctx, "mass.runtime.start")
	outcome := ""
	defer func() { finishOperation(span, resultErr, outcome) }()
	r, err := s.GetRuntime(name)
	if err != nil {
		return r, nil, err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return r, nil, errors.Join(runtime.ErrResumeUnavailable, errors.New("service closing"))
	}
	current, err := s.meta.GetRuntime(name)
	if err != nil {
		s.mu.Unlock()
		return current, nil, err
	}
	if current.Metadata.UID != r.Metadata.UID {
		s.mu.Unlock()
		return resource.Runtime{}, nil, store.ErrNotFound
	}
	r = current
	span.SetAttributes(providerAttribute(r.Spec.Type))
	if existing := s.runs[name]; existing != nil {
		if existing.stopping {
			s.mu.Unlock()
			return r, nil, errors.Join(runtime.ErrResumeUnavailable, runtime.FailedPrecondition("runtime stopping"))
		}
		s.mu.Unlock()
		if err := lockOperation(ctx, &existing.op); err != nil {
			return r, nil, err
		}
		defer existing.op.Unlock()
		s.mu.Lock()
		err := existing.err
		started := existing.started && !existing.stopping
		s.mu.Unlock()
		if err != nil {
			return r, nil, err
		}
		if !started {
			return r, nil, errors.Join(runtime.ErrResumeUnavailable, errors.New("runtime start not confirmed"))
		}
		current, err := s.meta.GetRuntime(name)
		if err == nil {
			outcome = "reused"
		}
		return current, existing, err
	}
	// A nil run binding means this process has no owner for the persisted
	// Runtime. Explicit start/resume may replace a cold unknown from a restart;
	// same-process unsettled owners retain their binding above.
	if r.Status.State != "stopped" && r.Status.State != "unknown" {
		s.mu.Unlock()
		return r, nil, errors.New("previous runtime release not confirmed; explicit reconciliation required")
	}
	if len(s.runs) >= queueCapacity {
		s.mu.Unlock()
		return r, nil, errors.Join(runtime.ErrResumeCapacity, errors.New("runtime capacity exhausted"))
	}
	// Reserve the original owner before constructing or starting any Core.
	run := &runBinding{id: uuid.NewString(), runtimeName: name, runtimeUID: r.Metadata.UID, provider: r.Spec.Type, done: make(chan struct{}), pending: map[string]*opening{}, lanes: map[string]*lane{}}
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
		return r, nil, err
	}
	run.core = d
	if _, err = s.runtimeStatus(name, func(status *resource.RuntimeStatus) {
		if status.State != "stopping" {
			*status = resource.RuntimeStatus{State: "starting"}
		}
	}); err != nil {
		s.mu.Lock()
		run.err = err
		s.mu.Unlock()
		return r, nil, err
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
		return r, nil, errors.Join(err, statusErr)
	}
	applied := r.Metadata.Generation
	s.watchCore(context.WithoutCancel(ctx), run)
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
	return r, run, err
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
	if r.Spec.Archived {
		return resource.SessionCreated{}, runtime.InvalidArgument("session archived flag is read-only on creation")
	}
	if r.Status.SessionID != "" || r.Status.NativeID != "" || r.Status.State != "" || r.Status.LastWorkState != "" || r.Status.AppliedGeneration != 0 || r.Status.RuntimeGeneration != 0 || r.Status.Capabilities != nil || r.Status.EffectiveTools != nil {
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
			if errors.Is(err, store.ErrNotFound) {
				err = errors.Join(&runtime.OperationError{
					Code: "not_found", Reason: runtime.CreateReasonRuntimeNotFound, Message: "Runtime not found; Session creation did not start",
				}, err)
			}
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

	if initial != nil {
		copyInput, err := runtime.CopyInput(*initial)
		if err != nil {
			return resource.SessionCreated{}, err
		}
		initial = &copyInput
		if err := run.core.ValidateInitialInput(*initial); err != nil {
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
	sessionID := uuid.NewString()
	r.Status.SessionID = sessionID
	op := &opening{address: a, requested: r, done: make(chan struct{}), cancel: cancel}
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
		var lane *lane
		value, err := func() (resource.Session, error) {
			binding := s.bindOpening(owner, run, op)
			native, err := binding.Open(owner, runtime.OpenRequest{Spec: resolvedSpec})
			if err != nil && native.SessionID != "" {
				// Native thread exists even when its first dispatch receipt is uncertain.
				// Keep its original address and buffered facts until explicit settlement.
				cleanup := s.releaseOpening(owner, op)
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
				cleanup := s.releaseOpening(owner, op)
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
				cleanup := s.releaseOpening(owner, op)
				if cleanup == nil {
					removePending()
				}
				return resource.Session{}, errors.Join(unknownOutcome("create_outcome_unconfirmed", "Session creation outcome remains unconfirmed; inspect state before further action"), cleanup)
			}
			r.Status = resource.SessionStatus{SessionID: sessionID, NativeID: native.SessionID, State: binding.openingState(native.Source), AppliedGeneration: 1, RuntimeGeneration: run.generation, Capabilities: new(native.Capabilities.Clone()), EffectiveTools: new(native.EffectiveTools)}
			r.Recovery.RuntimeUID = run.runtimeUID
			r.Recovery.RuntimeGeneration = run.generation
			r.Recovery.LocalCwd = native.LocalCwd
			unlock, err := s.sessionOperation(sessionID)
			if err != nil {
				cleanup := s.releaseOpening(owner, op)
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
				cleanup := s.releaseOpening(owner, op)
				s.mu.Lock()
				op.released = cleanup == nil
				if op.released && errors.Is(err, store.ErrConflict) && run.pending[k] == op {
					delete(run.pending, k)
				}
				s.mu.Unlock()
				return resource.Session{}, errors.Join(err, cleanup)
			}
			l := binding.openedLane(r, native.Source)
			lane = l
			s.mu.Lock()
			l.err = op.err
			run.lanes[sessionID] = l
			abandoned = op.abandoned || run.stopping && !run.processExited
			if !abandoned {
				s.bindContextLocked(run, l)
				zero := &resource.TokenUsage{CacheReadTokens: new(int64), CacheWriteTokens: new(int64)}
				l.tokens = tokenAccumulator{base: zero, current: zero}
			}
			if retained := binding.blocked; retained != nil && retained.opening == op {
				op.events = append(op.events, retained.entry.item)
				retained.resumeLocked()
			}
			for _, e := range op.events {
				if !sessionRouteMatches(e.Route(), r) || !native.Source.SameRun(e.Route().Source) {
					l.err = errors.New("creation event source mismatch")
					break
				}
				l.queue.push(s.admitDeliveryLocked(l, e))
			}
			if !abandoned {
				delete(run.pending, k)
				s.scheduleIdleLocked(owner, run, l)
			}
			creationErr := l.err
			title := r.Metadata.Annotations[resource.SessionTitleAnnotation]
			if !abandoned && creationErr == nil {
				settled = &resource.SessionCreated{Session: r}
				if initial != nil {
					settled.InitialInputError = unknownOutcome("create_input_unverified", "Initial input result unconfirmed")
				}
			}
			s.mu.Unlock()
			go s.process(context.WithoutCancel(ctx), run, l)
			s.watchSession(context.WithoutCancel(ctx), run, l, sessionID, native.Source)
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
		created := resource.SessionCreated{Session: value}
		if err == nil && initial != nil {
			input := s.submitResumeInput(owner, resource.SessionTransition{Session: value}, lane, *initial)
			created.Session = input.Session
			created.InitialInputReceipt, created.InitialInputError = input.PromptReceipt, input.PromptError
		}
		finishOperation(span, err, "")
		resultCh <- result{created, err}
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
	session, err := s.readSession(ref)
	if err != nil {
		return session, err
	}
	switch session.Status.State {
	case events.Idle, events.Running, events.RequiresAction:
		s.mu.Lock()
		l := s.reusableLaneLocked(session, nil)
		s.mu.Unlock()
		session.Status.State, session.Status.LastWorkState, _ = s.currentSessionState(session, l)
	}
	return session, nil
}

// The boolean reports whether the same lane is still reusable after Status.
func (s *Service) currentSessionState(session resource.Session, l *lane) (events.SessionState, events.SessionState, bool) {
	fallbackLastWork := func() events.SessionState {
		if run := s.runs[session.Spec.RuntimeRef]; run != nil {
			if existing := run.lanes[session.Status.SessionID]; existing != nil && sameSessionIdentity(existing.session.Metadata, session) {
				return existing.currentLastWorkStateLocked(session)
			}
		}
		return workStateFromPersisted(session.Status)
	}
	if l == nil {
		s.mu.Lock()
		lastWork := fallbackLastWork()
		s.mu.Unlock()
		return events.Unknown, lastWork, false
	}
	// A reconnect can keep the stream open without publishing a transition
	// on loss or recovery. Use the SDK snapshot only to veto stale state,
	// leaving the ordered observations intact for same-state recovery.
	current := l.binding.Status().State
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reusableLaneLocked(session, nil) != l {
		return events.Unknown, fallbackLastWork(), false
	}
	if !l.stateObserved || current == events.Unknown || l.observedState == events.Idle && current != events.Idle {
		return events.Unknown, l.currentLastWorkStateLocked(session), true
	}
	return l.observedState, "", true
}

func (s *Service) readSession(ref resource.SessionRef) (resource.Session, error) {
	r, err := s.lookupSession(ref)
	if err == nil {
		r = s.contextUsageForRead(r)
	}
	return r, err
}

func (s *Service) lookupSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.SessionID != "" || ref.NativeID != "" {
		if ref.Name != "" || ref.Namespace != "" || ref.SessionID != "" && ref.NativeID != "" {
			return resource.Session{}, runtime.InvalidArgument("session reference forms are mutually exclusive")
		}
		id := ref.SessionID
		if ref.NativeID != "" {
			id = ref.NativeID
		}
		if err := resource.ValidateSessionID(id); err != nil {
			return resource.Session{}, err
		}
	} else if !validNamespace(ref.Namespace) || !validName(ref.Name) {
		return resource.Session{}, runtime.InvalidArgument("invalid session reference")
	}
	r, err := s.meta.GetSession(ref)
	if err == nil {
		if r.Recovery.ImportPending {
			return resource.Session{}, store.ErrNotFound
		}
		err = resource.ValidateSessionID(r.Status.SessionID)
	}
	return r, err
}

func (s *Service) SendPrompt(ctx context.Context, ref resource.SessionRef, input runtime.Input) (runtime.InputReceipt, error) {
	notSent := runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	if err := ctx.Err(); err != nil {
		return notSent, err
	}
	r, resolveErr := s.readSession(ref)
	if resolveErr != nil {
		return notSent, resolveErr
	}
	input, err := runtime.CopyInput(input)
	if err != nil {
		return notSent, err
	}
	return s.sendPrompt(ctx, r, input, promptAttachment{})
}

type promptAttachment struct {
	lane                   *lane
	requireConfirmedConfig bool
	v7                     bool
}

func (s *Service) sendPrompt(ctx context.Context, session resource.Session, input runtime.Input, target promptAttachment) (runtime.InputReceipt, error) {
	input = input.WithID()
	if input.Purpose == "" {
		input.Purpose = agent.UserInputPurposeUser
	}
	notSent := runtime.InputReceipt{InputID: input.InputID, Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	id := session.Status.SessionID
	entry, found, err := s.findInput(session, input.InputID)
	if err != nil {
		if target.v7 {
			return runtime.InputReceipt{InputID: input.InputID}, unknownOutcome("input_journal_unavailable", "Original input evidence could not be checked")
		}
		return notSent, err
	}
	if found {
		return inputResult(entry, session, input)
	}
	opts := sessionWorkOptions{
		operation: "mass.session.prompt", input: true,
		expected: target.lane, allowObservedUnknown: target.lane != nil || session.Recovery.Route != 0, route: &session,
	}
	if target.v7 {
		opts.promptID = input.InputID
	}
	receipt, err := sessionWork(ctx, s, resource.SessionRef{SessionID: id}, opts, notSent, func(owner context.Context, run *runBinding, lane *lane) (runtime.InputReceipt, error) {
		if target.lane != nil {
			lane.configMu.Lock()
			defer lane.configMu.Unlock()
		}
		if target.requireConfirmedConfig && len(lane.unconfirmedConfig) != 0 {
			return notSent, &runtime.OperationError{Code: "conflict", Reason: "handoff_input_config_unconfirmed", Message: "Target configuration could not be confirmed; initial input was not sent"}
		}
		current, err := s.readSession(resource.SessionRef{SessionID: id})
		if err != nil {
			return notSent, err
		}
		if current.Metadata.Generation != session.Metadata.Generation || !sameSessionRoute(session, current) {
			return notSent, runtime.FailedPrecondition("input target changed before admission")
		}
		return s.submitDialogue(owner, lane, current, input)
	})
	if target.v7 && errors.Is(err, errSamePromptInFlight) {
		return runtime.InputReceipt{InputID: input.InputID}, unknownOutcome("input_unverified", "Original input is still in flight")
	}
	return receipt, err
}

func (s *Service) ListHistoryEvents(ref resource.SessionRef, q store.HistoryQuery) (store.HistoryPage, error) {
	r, err := s.readSession(ref)
	if err != nil {
		return store.HistoryPage{}, err
	}
	return s.history.ListHistory(r.Status.SessionID, q)
}

// EventBroadcast resolves both Session references to the same realtime object.
// Resolving an offline Session never starts its Runtime.
func (s *Service) EventBroadcast(ref resource.SessionRef) (*events.EventBroadcast, error) {
	r, err := s.readSession(ref)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.lookupSession(ref)
	if err != nil {
		return r, nil, err
	}
	if s.closing {
		return r, nil, runtime.Unavailable("service_closing")
	}
	owned, err := s.sessionBroadcastLocked(r)
	if err != nil {
		return r, nil, err
	}
	owned.runtimeName = r.Spec.RuntimeRef
	if chat {
		sub, err := owned.broadcast.SubscribeWithSource()
		return r, sub, err
	}
	sub, err := owned.broadcast.Subscribe()
	return r, sub, err
}

func (s *Service) consume(ctx context.Context, run *runBinding, binding *sessionBinding, stream events.Stream) {
	defer close(binding.readerDone)
	for {
		e, err := stream.Next(ctx)
		if err != nil {
			s.streamEnded(ctx, run, binding, err)
			return
		}
		if run.provider == "claude" && claudeNativeHandoffContext(e.Event) {
			if e.Event.Type() == string(agent.EventSessionNativeEvent) {
				continue
			}
			e.Event = e.Event.WithoutNative()
		}
		route := e.Route()
		s.mu.Lock()
		pending := run.pending[addressKey(runtime.Address{Namespace: route.Namespace, SessionName: route.SessionName})]
		l := run.laneForBinding(binding)
		if pending != nil && pending.binding == binding && (pending.buffering || l == nil) {
			if pending.discard {
				s.mu.Unlock()
				continue
			}
			if len(pending.events) >= queueCapacity {
				retained := binding.pauseLocked(delivery{item: e}, nil, pending)
				s.mu.Unlock()
				<-retained.routed
				continue
			}
			pending.events = append(pending.events, e)
			s.mu.Unlock()
			continue
		}
		if l == nil || l.binding != binding {
			s.mu.Unlock()
			continue
		}
		var started *events.LoadControl
		if l.load != nil && l.source == (events.Source{}) && l.load.source == (events.Source{}) {
			p := e.Control
			if p != nil && route.Source.SameRun(route.Source) && p.LoadID == l.load.id && (p.Phase == "started" || p.Phase == "failed" || p.Phase == "canceled") && route.Namespace == l.session.Metadata.Namespace && route.SessionName == l.session.Metadata.Name {
				l.source = route.Source
				l.load.source = l.source
				s.bindContextLocked(run, l)
				if p.Phase == "started" && p.Validate() == nil {
					started = p
				}
			}
		}
		if !l.source.SameRun(route.Source) || !sessionRouteMatches(route, l.session) {
			// Old run facts cannot mutate or poison the current lane.
			s.mu.Unlock()
			continue
		}
		entry := s.admitDeliveryLocked(l, e)
		if update, ok := e.Event.Payload().(events.StateUpdate); e.Control == nil && ok && e.Event.Replay == nil && e.Event.Validate() == nil {
			if sdkStatusIdle(update.SessionStatus) {
				s.scheduleIdleLocked(ctx, run, l)
			} else if l.idleTimer != nil {
				// The ordered snapshot records a break in idleness even
				// if the SDK has already returned to idle.
				stopIdleTimerLocked(l)
			}
		} else if _, ok := e.Event.Payload().(events.InteractionClosed); ok && e.Control == nil && e.Event.Replay == nil {
			s.scheduleIdleLocked(ctx, run, l)
		}
		// Normal delivery has 128 queued slots. The same channel reserves a
		// further 128 for the original closing source, never a forwarding queue.
		// Standalone observations occupy the ordered queue without consuming
		// its business overload budget. The incoming entry is already charged.
		businessOverload, pendingDiagnostic := s.checkDeliveryBudgetLocked(ctx, run, l, entry)
		if pendingDiagnostic != nil || l.orderSubmitted || !l.offer(entry) {
			retained := binding.pauseLocked(entry, l, nil)
			retained.diagnostic = pendingDiagnostic
			backpressure := !businessOverload && !l.overloaded
			retained.backpressure = backpressure
			settling := run.laneForBinding(binding) == l &&
				(l.settlingDelivery || run.stop != nil && run.stop.settlingDelivery)
			s.mu.Unlock()
			if !backpressure && !settling {
				slog.WarnContext(ctx, "Session delivery paused with a retained event",
					"session_id", route.SessionID, "provider", providerAttribute(run.provider).Value.AsString(), "reason", "queue_capacity")
			}
			<-retained.routed
		} else {
			s.mu.Unlock()
		}
		if started != nil {
			s.watchSession(ctx, run, l, binding.sessionID, started.Source)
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

func (s *Service) checkDeliveryBudgetLocked(ctx context.Context, run *runBinding, l *lane, entry delivery) (bool, *events.SessionEvent) {
	_, business := l.queue.depth()
	overBudget := entry.business && business > queueCapacity
	if !overBudget || l.occupiedDelivery() < queueCapacity || l.overloaded || l.closing {
		return overBudget, nil
	}
	l.captureWorkStateLocked(l.session)
	l.overloaded = true
	l.closing = true
	diagnostic, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: l.session.Metadata.Namespace, SessionName: l.session.Metadata.Name,
		SessionID: l.session.Status.SessionID, Time: time.Now(),
	}, events.SessionError{Reason: sessionDeliveryOverloaded, Message: "Session delivery exceeded 128 queued events; owned close started; cleanup remains unsettled until confirmed"}, l.source)
	if l.load != nil && !l.load.complete.Load() {
		go s.failLoad(ctx, run, l, "failed", runtime.Exhausted(sessionDeliveryOverloaded))
	} else {
		go s.closeOverloaded(ctx, run, l.session.Status.SessionID, l.source)
	}
	if err == nil && !l.offer(delivery{item: events.StreamItem{Event: diagnostic}}) {
		return overBudget, &diagnostic
	}
	return overBudget, nil
}

// One bounded cleanup attempt per overloaded owner, outside the Runtime reader.
// A timeout/unknown close leaves closing plus original delivery responsibility;
// CloseSession/StopRuntime can explicitly settle it without replacing a Core.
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
	batch := []events.SessionEvent{event.WithoutNative()}
	return s.retryHistoryCommit(func() error {
		_, err := s.history.Append(event.SessionID, batch)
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

func (s *Service) holdHistoryFailure(ctx context.Context, run *runBinding, l *lane, err error, retryOperation func() error) {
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
		err = retryOperation()
		if err != nil {
			response <- err
			continue
		}
		s.mu.Lock()
		l.commitErr = nil
		l.historyRetry = nil
		l.deliveryFailed = nil
		close(retry.recovered)
		s.mu.Unlock()
		response <- nil
		return
	}
}

func (s *Service) prepareDialogueDelivery(ctx context.Context, run *runBinding, l *lane, prepare func() (*events.SessionEvent, *dialogueHistory, error)) (*events.SessionEvent, *dialogueHistory, error) {
	projected, history, err := prepare()
	if _, failed := errors.AsType[*historyReadFailure](err); failed {
		s.holdHistoryFailure(ctx, run, l, err, func() error {
			projected, history, err = prepare()
			if _, failed := errors.AsType[*historyReadFailure](err); failed {
				return err
			}
			return nil
		})
	}
	return projected, history, err
}

func (s *Service) process(ctx context.Context, run *runBinding, l *lane) {
	defer close(l.done)
	publicationFailed := false
	var ready []delivery
	var publishFacts map[string]struct{}
	var deferred *delivery
	var claudeMessages map[string]events.AgentMessage
	var imported importOverlap
	if l.session.Recovery.ImportedThrough != 0 {
		read := func() error {
			var err error
			imported, err = s.readImportOverlap(l.session, run.provider)
			return err
		}
		if err := read(); err != nil {
			s.holdHistoryFailure(ctx, run, l, err, read)
		}
	}
	for {
		var entry delivery
		committed := len(ready) > 0
		fromLookahead := committed || deferred != nil
		switch {
		case committed:
			entry, ready = ready[0], ready[1:]
		case deferred != nil:
			entry, deferred = *deferred, nil
		default:
			var ok bool
			entry, ok = l.queue.take()
			if !ok {
				return
			}
		}
		s.resumeDeliveryOnDequeue(run, l, entry, fromLookahead)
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
		if imported.contains(e, run.provider) {
			continue
		}
		if run.provider == "codex" && s.codexHandoffRaw(l, e.Native) {
			if e.Type() == string(agent.EventSessionNativeEvent) {
				continue
			}
			e = e.WithoutNative()
			entry.item.Event = e
		}
		var projection *dialogueHistory
		if entry.submitted != nil {
			projected, history, err := s.prepareDialogueDelivery(ctx, run, l, func() (*events.SessionEvent, *dialogueHistory, error) {
				return s.prepareSubmitted(l, *entry.submitted)
			})
			if err != nil {
				s.fail(l, err)
				continue
			}
			if projected == nil {
				continue
			}
			e = *projected
			entry.item.Event, projection = e, history
		}
		if err := e.Validate(); err != nil {
			s.fail(l, err)
			s.failLoad(ctx, run, l, "failed", err)
			continue
		}
		if err := s.validateLoadEvent(l, e); err != nil {
			s.failLoad(ctx, run, l, "failed", err)
			continue
		}
		if e.Type() == string(agent.EventUserMessage) {
			projected, history, err := s.prepareDialogueDelivery(ctx, run, l, func() (*events.SessionEvent, *dialogueHistory, error) {
				return s.prepareUserObservation(l, e, run.provider)
			})
			if err != nil {
				s.fail(l, err)
				s.failLoad(ctx, run, l, "failed", err)
				continue
			}
			if projected == nil {
				continue
			}
			e = *projected
			entry.item.Event, projection = e, history
		}
		message, recovery := recoveredClaudeMessage(e)
		if recovery && run.provider == "claude" {
			if claudeMessages == nil {
				findMessages := func() error {
					var err error
					claudeMessages, err = s.committedAssistantMessages(e.SessionID)
					return err
				}
				if err := findMessages(); err != nil {
					s.holdHistoryFailure(ctx, run, l, err, findMessages)
				}
			}
			if old, exists := claudeMessages[e.ItemID]; exists && old.MessageID == message.MessageID &&
				old.Phase == message.Phase && sameContent(old.Content, message.Content) {
				continue
			}
		}
		if e.Persistent() && !committed {
			var batch []events.SessionEvent
			batch, ready, deferred = s.collectHistory(l, entry, imported, run.provider)
			live, _ := s.history.(liveHistoryStore)
			// Keep the same pre-append boundary across retries. A prefix
			// retained by an unacknowledged write is still new to this lane.
			var before uint64
			captured := false
			appendBatch := func() error {
				// History load progress uses a durable ID for every replay
				// event. Ordinary runtime output can publish on write.
				if live != nil && e.Replay == nil && e.Type() != events.HistoryCoverageType && projection == nil {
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
				s.holdHistoryFailure(ctx, run, l, err, appendBatch)
			}
		}
		if projection != nil {
			l.ledger.mu.Lock()
			row := e.Payload().(agent.DialogueUser)
			projection.rows[row.Key] = row
			l.ledger.mu.Unlock()
		}
		duplicate := false
		if e.Persistent() {
			_, publish := publishFacts[e.EventID]
			duplicate = !publish
			delete(publishFacts, e.EventID)
		}
		if duplicate {
			continue
		}
		if claudeMessages != nil {
			if message, ok := e.Payload().(events.AgentMessage); ok {
				claudeMessages[e.ItemID] = message
			}
		}
		s.mu.Lock()
		parked := l.parked
		s.mu.Unlock()
		if !publicationFailed && (!parked || e.Persistent() && e.Type() != string(agent.EventInteractionRequested)) {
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
			allowed := !l.parked && !s.closing && !run.stopping && !l.closing && !l.releasing && !s.sessionCloseAcceptedLocked(e.SessionID) && l.err == nil && (l.load == nil || l.load.complete.Load()) && l.source.SameRun(e.Source())
			if allowed {
				l.admission.RLock()
			}
			s.mu.Unlock()
			if allowed {
				if answer, handled := s.policy(request); handled {
					if _, err := l.binding.AnswerInteraction(ctx, string(request.Interaction), answer); err != nil {
						s.fail(l, err)
					}
				}
				s.mu.Lock()
				s.releaseLaneAdmissionLocked(ctx, run, l)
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
	notSent := runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}
	return sessionWork(ctx, s, ref, sessionWorkOptions{operation: "mass.session.cancel", canceling: true}, notSent, func(owner context.Context, run *runBinding, lane *lane) (runtime.CancelReceipt, error) {
		return lane.binding.Cancel(owner)
	})
}

// ReconcileHistory is an explicit experiment-only settlement operation. It does
// not reopen input admission. No original UUID or event content is regenerated.
func (s *Service) ReconcileHistory(ctx context.Context, ref resource.SessionRef) error {
	r, err := s.readSession(ref)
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
	retained := run.retained()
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
	if retained.binding.blocked != retained {
		s.mu.Unlock()
		return nil
	}
	l := retained.destination(run)
	if l == nil {
		s.mu.Unlock()
		return errors.New("original lane not settled")
	}
	if retained.tryHandoffLocked(l) {
		s.mu.Unlock()
		return nil
	}
	routed := retained.routed
	retained.waiters++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		retained.waiters--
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
	if old := run.retired[retained.binding]; old != nil {
		l = old
	}
	if l != nil && !l.source.SameRun(route.Source) {
		l = nil
	}
	if l == nil || retained.owner != nil && l != retained.owner || route.Namespace != l.session.Metadata.Namespace || route.SessionName != l.session.Metadata.Name {
		return nil
	}
	return l
}

func (l *lane) queuedDelivery() int {
	return len(l.queue.items) + l.historyLookahead
}

// occupiedDelivery is called under Service.mu. The current event is not queued.
func (l *lane) occupiedDelivery() int {
	occupied := l.queuedDelivery()
	if l.submissionReserved {
		occupied++
	}
	return occupied
}

func (l *lane) offer(entry delivery) bool {
	if !l.overloaded && l.occupiedDelivery() >= queueCapacity {
		return false
	}
	return l.offerClosing(entry)
}

func (l *lane) offerClosing(entry delivery) bool {
	if l.occupiedDelivery() >= cap(l.queue.items) {
		return false
	}
	select {
	case l.queue.items <- entry:
		l.queue.wake()
		return true
	default:
		return false
	}
}

func (s *Service) resumeDeliveryOnDequeue(run *runBinding, l *lane, entry delivery, fromLookahead bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fromLookahead {
		l.historyLookahead--
		if entry.business {
			l.queue.adjustBusiness(-1)
		}
	}
	if l.binding == nil {
		return
	}
	retained := l.binding.blocked
	if retained == nil {
		return
	}
	settling := l.settlingDelivery || run.stop != nil && run.stop.settlingDelivery
	if retained.waiters > 0 && retained.destination(run) == l ||
		(settling || retained.backpressure) && retained.ownedBy(run, l) {
		retained.tryHandoffLocked(l)
	}
}

func (retained *retainedDelivery) tryHandoffLocked(l *lane) bool {
	if l.submissionReserved {
		return false
	}
	if retained.diagnostic != nil {
		if !l.offer(delivery{item: events.StreamItem{Event: *retained.diagnostic}}) {
			return false
		}
		retained.diagnostic = nil
	}
	offer := l.offer
	if retained.terminal {
		offer = l.offerClosing
	}
	if !offer(retained.entry) {
		return false
	}
	retained.resumeLocked()
	return true
}

// Called only by the original opening owner. Stop waits op.done before touching
// this lane, so late cleanup must not wait on Stop's runtime operation mutex.
func (s *Service) settleAbandoned(ctx context.Context, run *runBinding, l *lane) error {
	var (
		sampled       bool
		sampleVersion uint64
		sdkState      events.SessionState
	)
	s.mu.Lock()
	if l.canSampleBindingStatusLocked(run) {
		sampled = true
		sampleVersion = l.stateVersion
		binding := l.binding
		s.mu.Unlock()
		sdkState = binding.Status().State
		s.mu.Lock()
	}
	var captured events.SessionState
	if sampled && !run.processExited && !l.processExited {
		captured = l.captureWorkStateWithSampleLocked(l.session, sdkState, sampleVersion)
	} else {
		captured = l.captureWorkStateLocked(l.session)
	}
	l.closing = true
	l.settlingDelivery = true
	if retained := l.binding.blocked; retained != nil && retained.owner == l {
		retained.tryHandoffLocked(l)
	}
	flushUsage := s.detachUsageLocked(l)
	s.mu.Unlock()
	flushUsage()
	ref := resource.SessionRef{SessionID: l.session.Status.SessionID}
	if _, err := s.sessionStatus(ref, func(r *resource.Session) {
		r.Status.State = "closing"
		r.Status.LastWorkState = captured
	}); err != nil {
		return err
	}
	if err := l.binding.release(ctx, false); err != nil {
		return err
	}
	_, err := s.settleReleasedLane(ctx, run, l, releasedLaneSettlement{
		reason:              resource.SessionReasonOwnerReleased,
		requirePublication:  true,
		retirePendingLocked: func() {},
	})
	return err
}

func (s *Service) publish(r resource.Session, e events.SessionEvent) error {
	_, stateUpdate := e.Payload().(events.StateUpdate)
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
	// Serialize replacement of the pending state with reattachment. The
	// worker releases its own lock before checking the source or doing I/O.
	if stateUpdate && e.Replay == nil &&
		owned.projection.uid == r.Metadata.UID && s.currentStateSourceLocked(r, e.Source()) {
		err = owned.projection.Handle(e)
	}
	s.mu.Unlock()
	if err != nil {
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
	h := s.newStateHandler(r, stateHandlerCloseTimeout)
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
