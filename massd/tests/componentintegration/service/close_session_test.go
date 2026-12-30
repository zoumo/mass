package componentintegration_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type closeDriver struct {
	pipe *runtimefixture.Outputs

	mu          sync.Mutex
	source      events.Source
	status      agent.SessionStatus
	statusRead  func(agent.SessionStatus) agent.SessionStatus
	closeErrors []error
	closeEvent  *events.SessionEvent

	promptEntered chan context.Context
	promptRelease chan struct{}
	promptOnce    sync.Once
	promptErr     error
	resumeEntered chan struct{}
	resumeRelease chan struct{}
	resumeOnce    sync.Once
	closeEntered  chan struct{}
	closeRelease  chan struct{}
	closeOnce     sync.Once
	emitOpenIdle  bool

	prompts   atomic.Int32
	answers   atomic.Int32
	closes    atomic.Int32
	cancels   atomic.Int32
	resumes   atomic.Int32
	loads     atomic.Int32
	loadExits atomic.Int32
	stops     atomic.Int32
}

func (d *closeDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *closeDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *closeDriver) OpenSession(ctx context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.source = events.NewSource()
	d.status = agent.SessionStatus{}
	source := d.source
	d.mu.Unlock()
	if d.emitOpenIdle {
		if err := d.emitIdle(ctx, address, "native-close", source); err != nil {
			return runtime.SessionInfo{}, err
		}
	}
	return runtime.SessionInfo{SessionID: "native-close", Source: source}, nil
}

func (d *closeDriver) ResumeSession(ctx context.Context, id string, address runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.resumes.Add(1)
	if d.resumeEntered != nil {
		select {
		case d.resumeEntered <- struct{}{}:
		case <-ctx.Done():
			return runtime.SessionInfo{}, ctx.Err()
		}
		select {
		case <-d.resumeRelease:
		case <-ctx.Done():
			return runtime.SessionInfo{}, ctx.Err()
		}
	}
	d.mu.Lock()
	d.source = events.NewSource()
	d.status = agent.SessionStatus{}
	source := d.source
	d.mu.Unlock()
	if d.emitOpenIdle {
		if err := d.emitIdle(ctx, address, id, source); err != nil {
			return runtime.SessionInfo{}, err
		}
	}
	return runtime.SessionInfo{SessionID: id, Source: source}, nil
}

func (d *closeDriver) SessionStatus(_ string, source events.Source) agent.SessionStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.source.SameRun(source) {
		return (agent.SessionStatus{}).Clone()
	}
	if d.statusRead != nil {
		d.status = d.statusRead(d.status)
	}
	return d.status.Clone()
}

func (d *closeDriver) setStatus(status agent.SessionStatus) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status = status.Clone()
}

func (d *closeDriver) emitIdle(ctx context.Context, address runtime.Address, id string, source events.Source) error {
	idle := events.Idle
	d.setStatus(agent.SessionStatus{State: idle})
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   address.Namespace,
		SessionName: address.SessionName,
		SessionID:   id,
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: idle}, source)
	if err != nil {
		return err
	}
	return d.pipe.Send(ctx, event)
}

func (d *closeDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	d.loads.Add(1)
	return nil
}

func (d *closeDriver) CancelHistoryLoad(context.Context, string, string) error {
	d.loadExits.Add(1)
	return nil
}

func (d *closeDriver) SendPrompt(ctx context.Context, _ string, _ runtime.Input) (runtime.InputReceipt, error) {
	d.prompts.Add(1)
	d.setStatus(agent.SessionStatus{State: agent.StateRunning})
	if d.promptEntered != nil {
		d.promptEntered <- ctx
		select {
		case <-d.promptRelease:
		case <-ctx.Done():
			return runtime.InputReceipt{}, ctx.Err()
		}
	}
	if d.promptErr != nil {
		return runtime.InputReceipt{}, d.promptErr
	}
	return runtime.InputReceipt{Submission: "close-test", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

func (d *closeDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	d.cancels.Add(1)
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *closeDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	d.answers.Add(1)
	return runtime.Acceptance{Sent: runtime.Bool(true)}, nil
}

func (d *closeDriver) CloseSession(ctx context.Context, _ string) error {
	d.closes.Add(1)
	if d.closeEntered != nil {
		select {
		case d.closeEntered <- struct{}{}:
		default:
		}
	}
	if d.closeRelease != nil {
		select {
		case <-d.closeRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d.mu.Lock()
	event := d.closeEvent
	var err error
	if len(d.closeErrors) > 0 {
		err = d.closeErrors[0]
		d.closeErrors = d.closeErrors[1:]
	}
	d.mu.Unlock()
	if event != nil {
		if sendErr := d.pipe.Send(ctx, *event); sendErr != nil {
			return errors.Join(err, sendErr)
		}
		if flushErr := d.pipe.Flush(ctx); flushErr != nil {
			return errors.Join(err, flushErr)
		}
	}
	return err
}

func (d *closeDriver) Stop(context.Context) error {
	d.stops.Add(1)
	d.pipe.End(nil)
	return nil
}

func (d *closeDriver) releasePrompt() {
	d.promptOnce.Do(func() { close(d.promptRelease) })
}

func (d *closeDriver) releaseResume() {
	d.resumeOnce.Do(func() { close(d.resumeRelease) })
}

func (d *closeDriver) releaseClose() {
	d.closeOnce.Do(func() { close(d.closeRelease) })
}

type closeFactory struct{ driver *closeDriver }

func (f closeFactory) Validate(runtime.Config) error { return nil }

func (closeFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f closeFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

type closeFixture struct {
	driver *closeDriver
	store  *massdtest.FileStores
	svc    *service.Service
	ref    resource.SessionRef
}

func newCloseFixture(t *testing.T) *closeFixture {
	return newCloseFixtureWithMeta(t, nil)
}

func newCloseFixtureWithMeta(t *testing.T, wrap func(metastore.MetaStore) metastore.MetaStore) *closeFixture {
	return newCloseFixtureWithShutdown(t, wrap, nil)
}

func newCloseFixtureWithShutdown(t *testing.T, wrap func(metastore.MetaStore) metastore.MetaStore, shutdownErr error) *closeFixture {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	d := &closeDriver{
		pipe:          runtimefixture.NewOutputs(64),
		promptEntered: make(chan context.Context, 4),
		promptRelease: make(chan struct{}),
		resumeEntered: make(chan struct{}, 4),
		resumeRelease: make(chan struct{}),
		closeEntered:  make(chan struct{}, 4),
		closeRelease:  make(chan struct{}),
		emitOpenIdle:  true,
	}
	var meta metastore.MetaStore = st.Meta
	if wrap != nil {
		meta = wrap(meta)
	}
	svc := service.NewWithOptions(
		meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": closeFactory{d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		d.releasePrompt()
		d.releaseResume()
		d.releaseClose()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.ErrorIs(t, svc.Shutdown(ctx), shutdownErr)
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	created, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(resource.SessionRef{SessionID: created.Status.SessionID})
		return err == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond, "close fixture did not observe its session idle")
	return &closeFixture{driver: d, store: st, svc: svc, ref: resource.SessionRef{SessionID: created.Status.SessionID}}
}

type gatedMeta struct {
	metastore.MetaStore
	idleProjected atomic.Bool
	calls         atomic.Int32
	blockAt       atomic.Int32
	entered       chan struct{}
	release       chan struct{}
}

func (m *gatedMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	saved, err := m.MetaStore.UpdateSession(r)
	if err == nil && saved.Status.State == events.Idle {
		m.idleProjected.Store(true)
	}
	return saved, err
}

func (m *gatedMeta) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if m.calls.Add(1) == m.blockAt.Load() {
		close(m.entered)
		<-m.release
	}
	return m.MetaStore.GetSession(ref)
}

type failHistoryCleanupMeta struct {
	metastore.MetaStore
	remaining atomic.Int32
}

func (m *failHistoryCleanupMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.HistoryLoad != nil && r.Status.HistoryLoad.CleanupCompleted && m.remaining.Add(-1) >= 0 {
		return resource.Session{}, errors.New("injected history cleanup status failure")
	}
	return m.MetaStore.UpdateSession(r)
}

func newCloseFixtureWithState(t *testing.T, state events.SessionState) *closeFixture {
	t.Helper()
	projection := new(gatedMeta)
	testFixture := newCloseFixtureWithMeta(t, func(meta metastore.MetaStore) metastore.MetaStore {
		projection.MetaStore = meta
		return projection
	})
	require.Eventually(t, projection.idleProjected.Load, time.Second, time.Millisecond, "opening Idle event was not projected")
	current, err := testFixture.store.Meta.GetSession(testFixture.ref)
	require.NoError(t, err)
	current.Status.State = state
	_, err = testFixture.store.Meta.UpdateSession(current)
	require.NoError(t, err)
	return testFixture
}

func mustSession(t *testing.T, svc *service.Service, ref resource.SessionRef) resource.Session {
	t.Helper()
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	return r
}

func requireRejectedAfterClose(t *testing.T, f *closeFixture) {
	t.Helper()
	_, err := f.svc.SendPrompt(context.Background(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("blocked")}})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = f.svc.AnswerInteraction(context.Background(), f.ref, "old", nil)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = f.svc.Cancel(context.Background(), f.ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = f.svc.ResumeSession(context.Background(), f.ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.Zero(t, f.driver.resumes.Load())
}

func TestCloseWaitsForAcceptedDispatchThenCallsSDKOnce(t *testing.T) {
	f := newCloseFixture(t)
	promptDone := make(chan error, 1)
	go func() {
		_, err := f.svc.SendPrompt(context.Background(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("accepted")}})
		promptDone <- err
	}()
	select {
	case <-f.driver.promptEntered:
	case err := <-promptDone:
		t.Fatalf("prompt was not admitted: %v", err)
	case <-time.After(time.Second):
		t.Fatal("prompt was not admitted")
	}

	closeDone := make(chan error, 1)
	go func() {
		_, err := f.svc.CloseSession(context.Background(), f.ref)
		closeDone <- err
	}()
	require.Eventually(t, func() bool {
		r, err := f.svc.GetSession(f.ref)
		return err == nil && r.Status.State == "closing"
	}, time.Second, time.Millisecond)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("SDK close overtook an accepted dispatch")
	case <-time.After(50 * time.Millisecond):
	}
	_, err := f.svc.SendPrompt(context.Background(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("must reject")}})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)

	f.driver.releasePrompt()
	require.NoError(t, <-promptDone)
	select {
	case <-f.driver.closeEntered:
	case <-time.After(time.Second):
		t.Fatal("SDK close was not called")
	}
	f.driver.releaseClose()
	require.NoError(t, <-closeDone)
	require.EqualValues(t, 1, f.driver.prompts.Load())
	require.EqualValues(t, 1, f.driver.closes.Load())
	require.Zero(t, f.driver.cancels.Load())
	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, current.Status.Reason)
}

func TestCloseAcceptanceRejectsWorkBeforeLaneIsMarked(t *testing.T) {
	gate := &gatedMeta{entered: make(chan struct{}), release: make(chan struct{})}
	f := newCloseFixtureWithMeta(t, func(meta metastore.MetaStore) metastore.MetaStore {
		gate.MetaStore = meta
		return gate
	})
	releaseMeta := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(releaseMeta)
	f.driver.releaseClose()
	f.driver.releasePrompt()
	// CreateSession can expose Idle before the opening event's projection reads
	// metadata. Wait for its write so only Close counts toward the second read.
	require.Eventually(t, gate.idleProjected.Load, time.Second, time.Millisecond, "opening Idle event was not projected")
	gate.calls.Store(0)
	gate.blockAt.Store(2)

	closed := make(chan error, 1)
	go func() {
		_, err := f.svc.CloseSession(context.Background(), f.ref)
		closed <- err
	}()
	select {
	case <-gate.entered:
	case <-time.After(time.Second):
		t.Fatal("close did not pass operation acceptance")
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := f.svc.SendPrompt(ctx, f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("blocked")}})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = f.svc.AnswerInteraction(ctx, f.ref, "old", nil)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = f.svc.Cancel(ctx, f.ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.Zero(t, f.driver.prompts.Load())
	require.Zero(t, f.driver.answers.Load())
	require.Zero(t, f.driver.cancels.Load())

	releaseMeta()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("accepted close did not finish")
	}
	require.Equal(t, events.SessionState("offline"), mustSession(t, f.svc, f.ref).Status.State)
}

func TestCloseFailureFencesThenExplicitRetrySucceeds(t *testing.T) {
	f := newCloseFixtureWithState(t, events.Running)
	f.driver.closeErrors = []error{errors.New("private provider failure")}
	f.driver.releaseClose()

	_, err := f.svc.CloseSession(context.Background(), f.ref)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "outcome_unknown", public.Code)
	require.Equal(t, "session_close_failed", public.Reason)
	require.NotContains(t, err.Error(), "private provider failure")
	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, "session_close_failed", current.Status.Reason)
	require.EqualValues(t, 1, f.driver.closes.Load())
	require.Zero(t, f.driver.cancels.Load())
	requireRejectedAfterClose(t, f)

	closed, err := f.svc.CloseSession(context.Background(), f.ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
	require.EqualValues(t, 2, f.driver.closes.Load())

	again, err := f.svc.CloseSession(context.Background(), f.ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), again.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, again.Status.Reason)
	require.EqualValues(t, 2, f.driver.closes.Load(), "offline close must not call the SDK again")
	runtimeResource, err := f.svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", runtimeResource.Status.State)
	require.Zero(t, f.driver.stops.Load())
}

func TestCloseUnknownWithoutHandleCompletesOfflineCleanup(t *testing.T) {
	f := newCloseFixture(t)
	detached, err := f.store.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "detached"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "detached", State: events.Unknown, AppliedGeneration: 1},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: detached.Status.SessionID}
	closed, err := f.svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Zero(t, f.driver.closes.Load())

	again, err := f.svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), again.Status.State)
	require.Zero(t, f.driver.closes.Load())
	require.Zero(t, f.driver.stops.Load())
}

func TestCloseSessionWithPreconditionRejectsTakenOverSession(t *testing.T) {
	f := newCloseFixture(t)
	f.driver.releaseClose()
	f.driver.releaseResume()
	beforeClose := mustSession(t, f.svc, f.ref)
	staleVersion := beforeClose.Metadata.ResourceVersion
	_, err := f.svc.CloseSession(context.Background(), f.ref)
	require.NoError(t, err)
	require.EqualValues(t, 1, f.driver.closes.Load())

	_, err = f.svc.ResumeSession(context.Background(), f.ref)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return mustSession(t, f.svc, f.ref).Status.State == events.Idle
	}, time.Second, time.Millisecond)

	_, err = f.svc.CloseSessionWithPrecondition(context.Background(), f.ref, &resource.SessionClosePrecondition{ResourceVersion: staleVersion})
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "conflict", public.Code)
	require.Equal(t, "session_resource_version_conflict", public.Reason)
	require.EqualValues(t, 1, f.driver.closes.Load(), "stale close must not reach the reattached Session")
	require.NotEqual(t, events.SessionState("closing"), mustSession(t, f.svc, f.ref).Status.State)

	reattached := mustSession(t, f.svc, f.ref)
	closed, err := f.svc.CloseSessionWithPrecondition(context.Background(), f.ref, &resource.SessionClosePrecondition{ResourceVersion: reattached.Metadata.ResourceVersion})
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
	require.EqualValues(t, 2, f.driver.closes.Load())
}

func TestCloseSessionWithPreconditionLeavesChangedUnknownUntouched(t *testing.T) {
	f := newCloseFixtureWithState(t, events.Unknown)
	f.driver.releaseClose()
	stale := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.Unknown, stale.Status.State)
	staleCopy := stale
	staleCopy.Metadata.Annotations = map[string]string{"test": "changed"}
	changed, err := f.store.Meta.UpdateSession(staleCopy)
	require.NoError(t, err)
	require.NotEqual(t, stale.Metadata.ResourceVersion, changed.Metadata.ResourceVersion)

	_, err = f.svc.CloseSessionWithPrecondition(context.Background(), f.ref, &resource.SessionClosePrecondition{
		ResourceVersion: stale.Metadata.ResourceVersion,
	})
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "conflict", public.Code)
	require.Equal(t, "session_resource_version_conflict", public.Reason)
	require.Zero(t, f.driver.closes.Load())
	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.Unknown, current.Status.State)
	require.Equal(t, changed.Metadata.ResourceVersion, current.Metadata.ResourceVersion)
}

func TestCloseUnknownWithHandleCallsSDK(t *testing.T) {
	f := newCloseFixtureWithState(t, events.Unknown)
	f.driver.closeErrors = []error{errors.New("close failed")}
	f.driver.releaseClose()

	_, err := f.svc.CloseSession(context.Background(), f.ref)
	require.Error(t, err)
	require.EqualValues(t, 1, f.driver.closes.Load())
	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, "session_close_failed", current.Status.Reason)
}

func TestCloseAfterSDKSuccessSettlesAcceptedFactsBeforeOffline(t *testing.T) {
	f := newCloseFixture(t)
	event, err := events.NewEvent(events.EventBase{
		EventID:   "10000000-0000-4000-8000-000000000102",
		Namespace: "one", SessionName: "demo", SessionID: "native-close",
		ItemID: "final-close-fact", Time: time.Now(),
	}, events.AgentMessage{MessageID: "final-close-fact", Content: []events.ContentBlock{events.Text("settled")}}, f.driver.source)
	require.NoError(t, err)
	f.driver.closeEvent = &event
	f.driver.releaseClose()

	closed, err := f.svc.CloseSession(context.Background(), f.ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	page := fixture.AwaitHistory(t, event.EventID, func(page *store.HistoryPage) error {
		result, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	require.Len(t, page.Events, 1)
	require.Equal(t, event.EventID, page.Events[0].EventID)
	require.Equal(t, events.SessionState("offline"), mustSession(t, f.svc, f.ref).Status.State)
}

func TestCloseWaitsForAcceptedPublicationBeforeOffline(t *testing.T) {
	f := newCloseFixture(t)
	event, err := events.NewEvent(events.EventBase{
		EventID:   "10000000-0000-4000-8000-000000000103",
		Namespace: "one", SessionName: "demo", SessionID: "native-close",
		ItemID: "blocked-publication", Time: time.Now(),
	}, events.AgentMessage{MessageID: "blocked-publication", Content: []events.ContentBlock{events.Text("blocked")}}, f.driver.source)
	require.NoError(t, err)
	f.driver.closeEvent = &event
	f.driver.releaseClose()

	broadcast, err := f.svc.EventBroadcast(f.ref)
	require.NoError(t, err)
	entered := make(chan struct{})
	markEntered := sync.OnceFunc(func() { close(entered) })
	releasePublication := make(chan struct{})
	allowPublication := sync.OnceFunc(func() { close(releasePublication) })
	t.Cleanup(func() {
		markEntered()
		allowPublication()
	})
	require.NoError(t, broadcast.AddHandler(&observingHandler{required: true, handle: func(got events.SessionEvent) error {
		if got.EventID != event.EventID {
			return nil
		}
		markEntered()
		<-releasePublication
		return nil
	}}))

	closed := make(chan error, 1)
	go func() {
		_, err := f.svc.CloseSession(context.Background(), f.ref)
		closed <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("accepted publication did not enter")
	}
	select {
	case err := <-closed:
		t.Fatalf("close completed before publication settled: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	require.Equal(t, events.SessionState("closing"), mustSession(t, f.svc, f.ref).Status.State)

	allowPublication()
	require.NoError(t, <-closed)
	require.Equal(t, events.SessionState("offline"), mustSession(t, f.svc, f.ref).Status.State)
}

func TestCloseRequiredPublicationFailureRemainsClosing(t *testing.T) {
	publicationErr := errors.New("required publication failed")
	f := newCloseFixtureWithShutdown(t, nil, publicationErr)
	event, err := events.NewEvent(events.EventBase{
		EventID:   "10000000-0000-4000-8000-000000000104",
		Namespace: "one", SessionName: "demo", SessionID: "native-close",
		ItemID: "failed-publication", Time: time.Now(),
	}, events.AgentMessage{MessageID: "failed-publication", Content: []events.ContentBlock{events.Text("stored")}}, f.driver.source)
	require.NoError(t, err)
	f.driver.closeEvent = &event
	f.driver.releaseClose()

	broadcast, err := f.svc.EventBroadcast(f.ref)
	require.NoError(t, err)
	require.NoError(t, broadcast.AddHandler(&observingHandler{required: true, handle: func(got events.SessionEvent) error {
		if got.EventID == event.EventID {
			return publicationErr
		}
		return nil
	}}))

	_, err = f.svc.CloseSession(context.Background(), f.ref)
	require.Error(t, err)
	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, "session_close_failed", current.Status.Reason)
	require.EqualValues(t, 1, f.driver.closes.Load())
	page := fixture.AwaitHistory(t, event.EventID, func(page *store.HistoryPage) error {
		result, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	require.Len(t, page.Events, 1, "the accepted fact remains committed")

	_, err = f.svc.CloseSession(context.Background(), f.ref)
	require.Error(t, err, "an incomplete required delivery is not silently settled")
	require.EqualValues(t, 1, f.driver.closes.Load(), "retry must not repeat a confirmed SDK close")
}

func TestCloseWaitsForResumeHandleThenClosesIt(t *testing.T) {
	f := newCloseFixture(t)
	f.driver.releaseClose()
	_, err := f.svc.CloseSession(context.Background(), f.ref)
	require.NoError(t, err)
	require.EqualValues(t, 1, f.driver.closes.Load())

	resumed := make(chan error, 1)
	go func() {
		_, err := f.svc.ResumeSession(context.Background(), f.ref)
		resumed <- err
	}()
	select {
	case <-f.driver.resumeEntered:
	case <-time.After(time.Second):
		t.Fatal("resume was not admitted")
	}
	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.SessionState("opening"), current.Status.State)

	closed := make(chan error, 1)
	go func() {
		_, err := f.svc.CloseSession(context.Background(), f.ref)
		closed <- err
	}()
	select {
	case err = <-closed:
		t.Fatalf("close returned before resume produced a handle: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	f.driver.releaseResume()
	require.NoError(t, <-resumed)
	require.NoError(t, <-closed)
	current = mustSession(t, f.svc, f.ref)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, current.Status.Reason)
	require.EqualValues(t, 2, f.driver.closes.Load())
}

func TestCloseDuringHistoryLoadReleasesLoadWithoutSecondNativeTarget(t *testing.T) {
	f := newCloseFixture(t)
	accepted, err := f.svc.LoadSession(context.Background(), resource.SessionLoad{
		Metadata:   resource.Metadata{Namespace: "one", Name: "loaded"},
		RuntimeRef: "agent",
		Cwd:        "/remote",
		SessionID:  "loaded",
	})
	require.NoError(t, err)
	require.Equal(t, events.SessionState("opening"), accepted.Session.Status.State)
	require.Eventually(t, func() bool {
		return f.driver.loads.Load() == 1
	}, time.Second, time.Millisecond)

	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	closed, err := f.svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.EqualValues(t, 1, f.driver.loadExits.Load())
	require.Zero(t, f.driver.closes.Load())

	again, err := f.svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), again.Status.State)
	require.EqualValues(t, 1, f.driver.loadExits.Load())
}

func TestCloseRetriesHistoryCleanupStatusWithoutSDKTarget(t *testing.T) {
	statusFailures := &failHistoryCleanupMeta{}
	statusFailures.remaining.Store(2)
	f := newCloseFixtureWithMeta(t, func(meta metastore.MetaStore) metastore.MetaStore {
		statusFailures.MetaStore = meta
		return statusFailures
	})
	accepted, err := f.svc.LoadSession(context.Background(), resource.SessionLoad{
		Metadata:   resource.Metadata{Namespace: "one", Name: "loaded"},
		RuntimeRef: "agent",
		Cwd:        "/remote",
		SessionID:  "loaded",
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}

	_, err = f.svc.CloseSession(context.Background(), ref)
	require.Error(t, err)
	require.Equal(t, events.SessionState("closing"), mustSession(t, f.svc, ref).Status.State)
	require.EqualValues(t, 1, f.driver.loadExits.Load())
	require.Zero(t, f.driver.closes.Load())

	closed, err := f.svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.NotNil(t, closed.Status.HistoryLoad)
	require.True(t, closed.Status.HistoryLoad.CleanupCompleted)
	require.EqualValues(t, 1, f.driver.loadExits.Load())
	require.Zero(t, f.driver.closes.Load())
}

func (d *closeDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}

func TestArchiveRejectsWorkAndFencesForceUntilClose(t *testing.T) {
	f := newCloseFixture(t)
	for _, status := range []agent.SessionStatus{
		{State: agent.StateRunning},
		{State: agent.StateRequiresAction},
		{State: agent.StateIdle, Background: []agent.BackgroundWork{{}}},
	} {
		f.driver.setStatus(status)
		_, err := f.svc.ArchiveSession(f.ref)
		require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
		require.Zero(t, f.driver.closes.Load())
	}
	f.driver.closeErrors = []error{errors.New("close failed")}
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.ArchiveSessionWithForce(t.Context(), f.ref, true)
		done <- err
	}()
	select {
	case <-f.driver.closeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("force did not close")
	}
	require.False(t, mustSession(t, f.svc, f.ref).Spec.Archived)
	_, err := f.svc.SendPrompt(t.Context(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("blocked")}})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	f.driver.releaseClose()
	require.Error(t, <-done)
	require.False(t, mustSession(t, f.svc, f.ref).Spec.Archived)
	archived, err := f.svc.ArchiveSession(f.ref)
	require.NoError(t, err)
	require.True(t, archived.Spec.Archived)
	require.EqualValues(t, "offline", archived.Status.State)
}
