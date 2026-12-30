package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type sharedProcessDriver struct {
	*pendingCloseDriver
	exit, release chan struct{}
}

func awaitOnlyProjectedFact(t *testing.T, svc *Service, ref resource.SessionRef, eventID string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
		if assert.NoError(c, err) && assert.Len(c, page.Events, 1) {
			assert.Equal(c, eventID, page.Events[0].EventID)
		}
	}, time.Second, time.Millisecond)
}

func (d *sharedProcessDriver) LocalProcess() (agent.LocalProcess, bool) { return d, true }

func (d *sharedProcessDriver) WaitExit(ctx context.Context) (agent.ProcessExit, error) {
	select {
	case <-d.exit:
		return agent.ProcessExit{}, nil
	default:
	}
	select {
	case <-d.exit:
		return agent.ProcessExit{}, nil
	case <-ctx.Done():
		return agent.ProcessExit{}, ctx.Err()
	}
}

func (d *sharedProcessDriver) WaitRelease(ctx context.Context) error {
	select {
	case <-d.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*sharedProcessDriver) OpenSession(_ context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{SessionID: address.SessionName, Source: events.NewSource()}, nil
}

type sharedProcessFactory struct {
	pendingCloseFactory
	first *sharedProcessDriver
}

func (f *sharedProcessFactory) New(string, runtime.Config) (runtime.Core, error) {
	if f.first != nil {
		driver := f.first
		f.first = nil
		return runtimefixture.New(driver), nil
	}
	return runtimefixture.New(&pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}), nil
}

type partialExitStore struct {
	metastore.MetaStore
	offlineWrites atomic.Int32
}

func (m *partialExitStore) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == "offline" && m.offlineWrites.Add(1) == 2 {
		return resource.Session{}, errors.New("injected second offline write failure")
	}
	return m.MetaStore.UpdateSession(r)
}

func TestExitedRuntimeRetainsPartialSettlementAcrossStopAndStart(t *testing.T) {
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stores.Close()) })
	driver := &sharedProcessDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		exit:               make(chan struct{}), release: make(chan struct{}),
	}
	meta := &partialExitStore{MetaStore: stores.Meta}
	svc := NewWithOptions(meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"shared": &sharedProcessFactory{first: driver},
	}), Options{})
	ctx := t.Context()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(cleanup))
	})
	exit := sync.OnceFunc(func() { close(driver.exit) })
	release := sync.OnceFunc(func() { close(driver.release) })
	t.Cleanup(exit)
	t.Cleanup(release)
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "shared", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	for _, name := range []string{"first", "second"} {
		_, err = svc.CreateSession(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		})
		require.NoError(t, err)
	}
	offline, err := stores.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "unbound"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"}, Status: resource.SessionStatus{SessionID: serviceTestSessionID("unbound"), NativeID: "unbound", State: "offline"},
	})
	require.NoError(t, err)
	svc.mu.Lock()
	run := svc.runs["agent"]
	svc.mu.Unlock()
	exit()
	require.Eventually(t, func() bool {
		current, err := svc.GetRuntime("agent")
		return err == nil && current.Status.State == "stopping"
	}, time.Second, time.Millisecond)
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	_, err = svc.StopRuntime(wait, "agent")
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "runtime_stop_wait_abandoned", public.Reason)
	svc.mu.Lock()
	attempt := run.stop
	svc.mu.Unlock()
	release()
	select {
	case <-attempt.done:
	case <-time.After(time.Second * 3):
		t.Fatal("release did not reach the injected failure")
	}
	require.ErrorContains(t, attempt.err, "second offline write")
	_, err = svc.StartRuntime(ctx, "agent")
	require.ErrorIs(t, err, runtime.ErrResumeUnavailable)
	svc.releaseExitedRuntime(ctx, run, agent.ProcessExit{})
	page, err := svc.ListSessions(resource.SessionQuery{RuntimeRef: "agent", State: "offline"})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	stopped, err := svc.StopRuntime(ctx, "agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.Status.State)
	require.EqualValues(t, 3, meta.offlineWrites.Load())
	for _, settled := range append(page.Items, offline) {
		current, err := svc.GetSession(resource.SessionRef{SessionID: settled.Status.SessionID})
		require.NoError(t, err)
		require.Equal(t, settled.Metadata.ResourceVersion, current.Metadata.ResourceVersion)
	}
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	svc.releaseExitedRuntime(ctx, run, agent.ProcessExit{})
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", current.Status.State)
	require.EqualValues(t, 2, driver.closes.Load())
}

func TestExitedSessionRetainsHistoryFailureUntilExplicitClose(t *testing.T) {
	driver := &exitFixtureDriver{}
	svc, run, lane, native := exitFixture(t, driver)
	ref := resource.SessionRef{SessionID: native.SessionID}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	history := svc.history
	var fault atomic.Bool
	fault.Store(true)
	svc.history = retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
		if fault.Load() {
			return nil, errors.New("injected history write failure")
		}
		return history.Append(id, batch)
	}}
	fact, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), SessionID: lane.session.Status.NativeID, Namespace: "one", SessionName: "original",
		ItemID: uuid.NewString(), Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: "accepted", Content: []events.ContentBlock{events.Text("already accepted")}}, native.Source)
	require.NoError(t, err)
	lane.queue.push(svc.admitDeliveryLocked(lane, events.StreamItem{Event: fact}))
	t.Cleanup(func() {
		fault.Store(false)
		svc.mu.Lock()
		blocked := lane.commitErr != nil
		svc.mu.Unlock()
		if blocked {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, svc.ReconcileHistory(cleanup, ref))
		}
	})
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return lane.commitErr != nil
	}, time.Second, time.Millisecond)
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, sessionCloseFailed, current.Status.Reason)
	_, err = svc.ResumeSession(ctx, ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("must not send")}})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)

	fault.Store(false)
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	current, err = svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	offline, err := svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), offline.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)
	require.EqualValues(t, 1, driver.closes.Load())
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
}

type blockingExitCloseDriver struct {
	called chan struct{}
	finish chan struct{}
	closes atomic.Int32
}

func (d *blockingExitCloseDriver) CloseSession(ctx context.Context, _ string) error {
	if d.closes.Add(1) == 1 {
		close(d.called)
	}
	select {
	case <-d.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestExitedSessionSharesManualCloseAndIgnoresLateNotification(t *testing.T) {
	driver := &blockingExitCloseDriver{called: make(chan struct{}), finish: make(chan struct{})}
	svc, run, lane, native := exitFixture(t, driver)
	ref := resource.SessionRef{SessionID: native.SessionID}
	var unblock sync.Once
	finish := func() { unblock.Do(func() { close(driver.finish) }) }
	defer finish()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	explicit := make(chan error, 1)
	go func() {
		_, err := svc.CloseSession(ctx, ref)
		explicit <- err
	}()
	select {
	case <-driver.called:
	case <-ctx.Done():
		t.Fatal("manual close did not reach the Driver")
	}
	automatic := make(chan struct{})
	go func() {
		svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
		close(automatic)
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return lane.processExited
	}, time.Second, time.Millisecond)
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	finish()
	require.NoError(t, <-explicit)
	<-automatic
	offline, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)

	replacement := events.NewSource()
	svc.mu.Lock()
	lane.source = replacement
	lane.closing = false
	lane.releasing = false
	lane.processExited = false
	run.lanes[native.SessionID] = lane
	svc.mu.Unlock()
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	svc.mu.Lock()
	fenced := lane.releasing || lane.processExited
	svc.mu.Unlock()
	require.False(t, fenced)
	require.EqualValues(t, 1, driver.closes.Load())
}

type closeReadBarrier struct {
	metastore.MetaStore
	reads           atomic.Int32
	entered, resume chan struct{}
}

func (m *closeReadBarrier) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if m.reads.Add(1) == 2 {
		close(m.entered)
		<-m.resume
	}
	return m.MetaStore.GetSession(ref)
}

func TestStaleCloseLeavesQueuedProcessExitResponsible(t *testing.T) {
	driver := &exitFixtureDriver{}
	svc, run, lane, native := exitFixture(t, driver)
	meta := &closeReadBarrier{MetaStore: svc.meta, entered: make(chan struct{}), resume: make(chan struct{})}
	svc.meta = meta
	unblock := sync.OnceFunc(func() { close(meta.resume) })
	defer unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	ref := resource.SessionRef{SessionID: native.SessionID}
	manual := make(chan error, 1)
	go func() {
		_, err := svc.CloseSessionWithPrecondition(ctx, ref, &resource.SessionClosePrecondition{ResourceVersion: "stale"})
		manual <- err
	}()
	select {
	case <-meta.entered:
	case <-ctx.Done():
		t.Fatal("close did not reach the resource version check")
	}
	exited := make(chan struct{})
	go func() {
		svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
		close(exited)
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.sessionOps[native.SessionID].users == 2
	}, time.Second, time.Millisecond)
	unblock()
	var conflict *runtime.OperationError
	require.ErrorAs(t, <-manual, &conflict)
	require.Equal(t, "session_resource_version_conflict", conflict.Reason)
	<-exited
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, current.Status.Reason)
	require.EqualValues(t, 1, driver.closes.Load())
}

type stopBeforeExitDriver struct {
	*sharedProcessDriver
	entered, resume chan struct{}
	stops           atomic.Int32
}

func (d *stopBeforeExitDriver) Stop(ctx context.Context) error {
	if d.stops.Add(1) == 1 {
		close(d.entered)
		<-d.resume
	}
	return d.pendingCloseDriver.Stop(ctx)
}

func (*stopBeforeExitDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

type failedExitPublication struct{ err error }

func (h failedExitPublication) Handle(events.SessionEvent) error { return h.err }
func (failedExitPublication) Required() bool                     { return true }
func (failedExitPublication) Close() error                       { return nil }

type processTestFactory struct {
	pendingCloseFactory
	driver runtimefixture.Scenario
}

func (f processTestFactory) ValidateInitialInput(input runtime.Input) error {
	return runtimefixture.ValidateInitialInput(f.driver, input)
}

func (f processTestFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func newProcessService(t *testing.T, driver runtimefixture.Scenario, wrapHistory func(EventStore) EventStore) (*Service, context.Context) {
	t.Helper()
	return newProcessServiceWithMeta(t, driver, wrapHistory, nil)
}

func newProcessServiceWithMeta(t *testing.T, driver runtimefixture.Scenario, wrapHistory func(EventStore) EventStore, wrapMeta func(metastore.MetaStore) metastore.MetaStore) (*Service, context.Context) {
	t.Helper()
	return newProcessServiceIn(t, t.TempDir(), driver, wrapHistory, wrapMeta)
}

func newProcessServiceIn(t *testing.T, dir string, driver runtimefixture.Scenario, wrapHistory func(EventStore) EventStore, wrapMeta func(metastore.MetaStore) metastore.MetaStore) (*Service, context.Context) {
	t.Helper()
	return newProcessServiceWithFactory(t, dir, processTestFactory{driver: driver}, wrapHistory, wrapMeta)
}

func newProcessServiceWithFactory(t *testing.T, dir string, factory runtime.CoreFactory, wrapHistory func(EventStore) EventStore, wrapMeta func(metastore.MetaStore) metastore.MetaStore) (*Service, context.Context) {
	t.Helper()
	stores, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stores.Close()) })
	var history EventStore = stores.Events
	if wrapHistory != nil {
		history = wrapHistory(history)
	}
	var meta metastore.MetaStore = stores.Meta
	if wrapMeta != nil {
		meta = wrapMeta(meta)
	}
	svc := NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"test-provider": factory,
	}), Options{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(cleanup))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "test-provider", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	return svc, ctx
}

func acceptedExitFact(t *testing.T, id, name string, source events.Source) events.SessionEvent {
	t.Helper()
	e, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), SessionID: id, Namespace: "one", SessionName: name,
		ItemID: uuid.NewString(), Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: "accepted", Content: []events.ContentBlock{events.Text("already accepted")}}, source)
	require.NoError(t, err)
	return e
}

func TestLateRuntimeExitPreservesRequiredPublicationFailure(t *testing.T) {
	driver := &stopBeforeExitDriver{
		sharedProcessDriver: &sharedProcessDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
			exit:               make(chan struct{}), release: make(chan struct{}),
		},
		entered: make(chan struct{}), resume: make(chan struct{}),
	}
	svc, ctx := newProcessService(t, driver, nil)
	unblock := sync.OnceFunc(func() { close(driver.resume) })
	defer unblock()
	exit := sync.OnceFunc(func() { close(driver.exit) })
	t.Cleanup(exit)
	close(driver.release)
	created, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	publicationErr := errors.New("required handler failed")
	require.NoError(t, broadcast.AddHandler(&failedExitPublication{err: publicationErr}))
	svc.mu.Lock()
	l := svc.runs["agent"].lanes[ref.SessionID]
	source := l.source
	svc.mu.Unlock()
	t.Cleanup(func() {
		// A failed required publication is deliberately permanent. Clear the
		// injected fault evidence only after assertions to release the fixture.
		svc.mu.Lock()
		l.publicationErr = nil
		svc.mu.Unlock()
	})
	fact := acceptedExitFact(t, created.Status.NativeID, "original", source)
	require.NoError(t, driver.pipe.Send(ctx, fact))
	stopped := make(chan error, 1)
	go func() {
		_, err := svc.StopRuntime(ctx, "agent")
		stopped <- err
	}()
	select {
	case <-driver.entered:
	case <-ctx.Done():
		t.Fatal("manual stop did not reach Driver release")
	}
	exit()
	require.Error(t, driver.pipe.Send(ctx, fact))
	unblock()
	require.ErrorIs(t, <-stopped, publicationErr)
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopping", current.Status.State)
	session, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), session.Status.State)
	_, err = svc.StopRuntime(ctx, "agent")
	require.ErrorIs(t, err, publicationErr)
	require.EqualValues(t, 1, driver.stops.Load(), "confirmed Driver release survives a failed delivery check")
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
}

func TestExitedRuntimeRetriesHistoryThroughPublicStop(t *testing.T) {
	driver := &sharedProcessDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		exit:               make(chan struct{}), release: make(chan struct{}),
	}
	var fault atomic.Bool
	fault.Store(true)
	svc, ctx := newProcessService(t, driver, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			if fault.Load() {
				return nil, errors.New("injected runtime history write failure")
			}
			return history.Append(id, batch)
		}}
	})
	exit := sync.OnceFunc(func() { close(driver.exit) })
	t.Cleanup(exit)
	close(driver.release)
	created, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	svc.mu.Lock()
	run := svc.runs["agent"]
	l := run.lanes[ref.SessionID]
	source := l.source
	svc.mu.Unlock()
	t.Cleanup(func() {
		fault.Store(false)
		svc.mu.Lock()
		blocked := l.commitErr != nil
		svc.mu.Unlock()
		if blocked {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, svc.ReconcileHistory(cleanup, ref))
		}
	})
	fact := acceptedExitFact(t, created.Status.NativeID, "original", source)
	require.NoError(t, driver.pipe.Send(ctx, fact))
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return l.commitErr != nil
	}, time.Second, time.Millisecond)
	exit()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return run.stop != nil && !run.stopInProgressLocked()
	}, time.Second, time.Millisecond)
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopping", current.Status.State)
	session, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), session.Status.State)
	fault.Store(false)
	stopped, err := svc.StopRuntime(ctx, "agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.Status.State)
	session, err = svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), session.Status.State)
	require.EqualValues(t, 1, driver.closes.Load())
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
}

type failedResumeDriver struct {
	*pendingCloseDriver
	native             runtime.SessionInfo
	fact               events.SessionEvent
	exit               chan struct{}
	watcherEntered     chan struct{}
	watcherReady       chan struct{}
	releaseErr         error
	duringClose        func()
	restores, releases atomic.Int32
	released           atomic.Bool
	suppressProbe      atomic.Bool
}

func (d *failedResumeDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return d.native, nil
}

func (*failedResumeDriver) ValidateInitialInput(runtime.Input) error { return nil }

func (d *failedResumeDriver) openRestore(ctx context.Context, _ string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.restores.Add(1)
	if d.fact.EventID != "" {
		if err := d.pipe.Send(ctx, d.fact); err != nil {
			return d.native, err
		}
		if err := d.pipe.Flush(ctx); err != nil {
			return d.native, err
		}
	}
	return d.native, &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed", Message: "restore result unknown"}
}

func (d *failedResumeDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	if !d.released.Load() {
		return runtime.SessionInfo{}, errors.New("old process owner remains")
	}
	return runtime.SessionInfo{SessionID: id, Source: events.NewSource()}, nil
}

func (d *failedResumeDriver) SessionProcess(source events.Source) agent.LocalProcess {
	if !d.native.Source.SameRun(source) {
		return nil
	}
	return d
}

func (d *failedResumeDriver) WaitExit(ctx context.Context) (agent.ProcessExit, error) {
	select {
	case <-d.exit:
		return agent.ProcessExit{}, nil
	default:
	}
	select {
	case <-d.exit:
		return agent.ProcessExit{}, nil
	case <-ctx.Done():
		return agent.ProcessExit{}, ctx.Err()
	}
}

func (d *failedResumeDriver) WaitRelease(ctx context.Context) error {
	if d.released.Load() {
		return nil
	}
	return errors.New("process not released")
}

func (d *failedResumeDriver) Await(ctx context.Context, id string, source events.Source) (bool, error) {
	if id != d.native.SessionID || !source.SameRun(d.native.Source) {
		return false, nil
	}
	if ctx.Err() != nil && d.suppressProbe.Load() {
		return false, nil
	}
	if d.watcherReady != nil && ctx.Err() == nil {
		close(d.watcherEntered)
		select {
		case <-d.watcherReady:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	select {
	case <-d.exit:
		return true, nil
	default:
	}
	select {
	case <-d.exit:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (d *failedResumeDriver) Release(ctx context.Context, id string, source events.Source) (bool, error) {
	if d.released.Load() || id != d.native.SessionID || !source.SameRun(d.native.Source) {
		return false, nil
	}
	select {
	case <-d.exit:
		if d.releases.Add(1) == 1 && d.releaseErr != nil {
			return true, d.releaseErr
		}
		d.released.Store(true)
		return true, d.pipe.Flush(ctx)
	default:
		return false, nil
	}
}

func TestStopRuntimeSettlesExitedFailedResume(t *testing.T) {
	t.Run("stop probes while watcher is paused", func(t *testing.T) {
		testStopRuntimeSettlesExitedFailedResume(t, false)
	})
	t.Run("watcher records exit after failed stop", func(t *testing.T) {
		testStopRuntimeSettlesExitedFailedResume(t, true)
	})
}

func testStopRuntimeSettlesExitedFailedResume(t *testing.T, watcherOnly bool) {
	t.Helper()
	const id = "thread-original"
	driver := &failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		exit:               make(chan struct{}),
		watcherEntered:     make(chan struct{}),
		watcherReady:       make(chan struct{}),
	}
	driver.fact = acceptedExitFact(t, id, "original", driver.native.Source)
	svc, ctx := newProcessService(t, driver, nil)
	exit := sync.OnceFunc(func() { close(driver.exit) })
	allowWatcher := sync.OnceFunc(func() { close(driver.watcherReady) })
	defer allowWatcher()
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	t.Cleanup(func() {
		exit()
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = svc.CloseSession(cleanup, ref)
	})
	original, err := svc.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"},
		Recovery: serviceTestRecovery(t, svc),
	})
	require.NoError(t, err)
	subscription, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, subscription.Close()) })
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	select {
	case <-driver.watcherEntered:
	case <-ctx.Done():
		t.Fatal("watcher did not start")
	}
	_, err = svc.StopRuntime(ctx, "agent")
	require.ErrorContains(t, err, "runtime_stop_unsettled")
	require.Zero(t, driver.releases.Load())

	exit()
	if watcherOnly {
		driver.suppressProbe.Store(true)
		allowWatcher()
		require.Eventually(t, func() bool {
			svc.mu.Lock()
			defer svc.mu.Unlock()
			op := svc.runs["agent"].pending[addressKey(runtime.Address{Namespace: "one", SessionName: "original"})]
			return op != nil && op.processExited
		}, time.Second, time.Millisecond)
	}
	for range 2 {
		stopped, err := svc.StopRuntime(ctx, "agent")
		require.NoError(t, err)
		require.Equal(t, "stopped", stopped.Status.State)
	}
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, original.Metadata.UID, current.Metadata.UID)
	require.Equal(t, ref.SessionID, current.Status.SessionID)
	require.Equal(t, id, current.Status.NativeID)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, current.Status.Reason)
	require.EqualValues(t, 1, driver.releases.Load())
	require.EqualValues(t, 1, driver.restores.Load())
	awaitOnlyProjectedFact(t, svc, ref, driver.fact.EventID)
	require.Len(t, subscription.Events(), 1)
	require.Equal(t, driver.fact.EventID, (<-subscription.Events()).EventID)
}

func TestStopRuntimeRetainsConfirmedSessionExitPublicationFailure(t *testing.T) {
	t.Run("before cancel", func(t *testing.T) {
		testStopRuntimeRetainsConfirmedSessionExitPublicationFailure(t, false)
	})
	t.Run("during fallback close", func(t *testing.T) {
		testStopRuntimeRetainsConfirmedSessionExitPublicationFailure(t, true)
	})
}

func testStopRuntimeRetainsConfirmedSessionExitPublicationFailure(t *testing.T, exitDuringClose bool) {
	t.Helper()
	releaseErr := errors.New("native release incomplete")
	driver := &failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: "thread-original", Source: events.NewSource()},
		exit:               make(chan struct{}),
		watcherEntered:     make(chan struct{}),
		watcherReady:       make(chan struct{}),
		releaseErr:         releaseErr,
	}
	exit := sync.OnceFunc(func() { close(driver.exit) })
	if exitDuringClose {
		driver.duringClose = exit
	}
	svc, ctx := newProcessService(t, driver, nil)
	allowWatcher := sync.OnceFunc(func() { close(driver.watcherReady) })
	defer allowWatcher()
	defer exit()
	created, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	select {
	case <-driver.watcherEntered:
	case <-ctx.Done():
		t.Fatal("watcher did not start")
	}
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	publicationErr := errors.New("required handler failed")
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	require.NoError(t, broadcast.AddHandler(&failedExitPublication{err: publicationErr}))
	svc.mu.Lock()
	l := svc.runs["agent"].lanes[ref.SessionID]
	svc.mu.Unlock()
	t.Cleanup(func() {
		svc.mu.Lock()
		l.publicationErr = nil
		svc.mu.Unlock()
	})
	fact := acceptedExitFact(t, created.Status.NativeID, "original", driver.native.Source)
	require.NoError(t, driver.pipe.Send(ctx, fact))
	if !exitDuringClose {
		exit()
	}

	_, err = svc.StopRuntime(ctx, "agent")
	require.ErrorIs(t, err, releaseErr)
	svc.mu.Lock()
	exitRecorded := l.processExited
	svc.mu.Unlock()
	require.True(t, exitRecorded, "failed native release must retain the exit evidence")
	for range 2 {
		_, err = svc.StopRuntime(ctx, "agent")
		require.ErrorIs(t, err, publicationErr)
	}
	require.EqualValues(t, 2, driver.releases.Load(), "stop only retries unconfirmed release")
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopping", current.Status.State)
	session, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), session.Status.State)
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
}

func (d *failedResumeDriver) CloseSession(context.Context, string) error {
	if !d.released.Load() {
		if d.duringClose != nil {
			d.duringClose()
		}
		return errors.New("normal native close unavailable")
	}
	return nil
}

func (*failedResumeDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func TestStopRuntimeIgnoresExitFromFailedResumeAfterRebind(t *testing.T) {
	const id = "thread-original"
	driver := &failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		exit:               make(chan struct{}),
		watcherEntered:     make(chan struct{}),
		watcherReady:       make(chan struct{}),
	}
	svc, ctx := newProcessService(t, driver, nil)
	exit := sync.OnceFunc(func() { close(driver.exit) })
	defer exit()
	defer close(driver.watcherReady)
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = svc.CloseSession(cleanup, ref)
	})
	_, err := svc.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"},
		Recovery: serviceTestRecovery(t, svc),
	})
	require.NoError(t, err)
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	svc.mu.Lock()
	run := svc.runs["agent"]
	op := run.pending[addressKey(runtime.Address{Namespace: "one", SessionName: "original"})]
	svc.mu.Unlock()
	require.NotNil(t, op)

	exit()
	_, err = svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	_, err = svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	svc.releaseFailedResumeProcess(ctx, run, op, driver.native)

	svc.mu.Lock()
	successor := run.lanes[ref.SessionID]
	source := successor.source
	fenced := successor.processExited || successor.closing || successor.releasing
	svc.mu.Unlock()
	require.False(t, source.SameRun(driver.native.Source))
	require.False(t, fenced)
	require.EqualValues(t, 1, driver.releases.Load())

	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	publicationErr := errors.New("successor handler failed")
	require.NoError(t, broadcast.AddHandler(&failedExitPublication{err: publicationErr}))
	t.Cleanup(func() {
		svc.mu.Lock()
		successor.publicationErr = nil
		svc.mu.Unlock()
	})
	fact := acceptedExitFact(t, id, "original", source)
	require.NoError(t, driver.pipe.Send(ctx, fact))
	_, err = svc.StopRuntime(ctx, "agent")
	require.ErrorIs(t, err, publicationErr)
	svc.mu.Lock()
	require.False(t, successor.processExited)
	successor.publicationErr = nil
	svc.mu.Unlock()
	stopped, err := svc.StopRuntime(ctx, "agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.Status.State)
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
}

func TestFailedResumeSettlesWhenOriginalProcessExitIsProven(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "exit already known with accepted fact"
		if late {
			name = "late proof without accepted facts"
		}
		t.Run(name, func(t *testing.T) {
			const id = "thread-original"
			driver := &failedResumeDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
				native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
				exit:               make(chan struct{}),
			}
			if !late {
				driver.fact = acceptedExitFact(t, id, "original", driver.native.Source)
			}
			svc, ctx := newProcessService(t, driver, nil)
			_, err := svc.meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "original"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				Status:   resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"},
				Recovery: serviceTestRecovery(t, svc),
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
			exit := sync.OnceFunc(func() { close(driver.exit) })
			t.Cleanup(func() {
				exit()
				cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_, _ = svc.CloseSession(cleanup, ref)
			})
			if !late {
				exit()
			}
			resumed, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("one new input")}}})
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, "outcome_unknown", public.Code)
			require.Nil(t, resumed.InitialInputReceipt)
			if late {
				_, err = svc.ResumeSession(ctx, ref)
				require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
				exit()
			}
			require.Eventually(t, func() bool {
				current, err := svc.GetSession(ref)
				return err == nil && current.Status.State == "offline" && current.Status.Reason == resource.SessionReasonOwnerReleased
			}, time.Second, time.Millisecond)
			if !late {
				awaitOnlyProjectedFact(t, svc, ref, driver.fact.EventID)
			} else {
				page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.NoError(t, err)
				require.Empty(t, page.Events)
			}
			restored, err := svc.ResumeSession(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, ref.SessionID, restored.Status.SessionID)
			require.Equal(t, id, restored.Status.NativeID)
			require.EqualValues(t, 1, driver.restores.Load())
			require.EqualValues(t, 1, driver.releases.Load())
		})
	}
}

func (d *sharedProcessDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.pendingCloseDriver.Open(ctx, address, request)
}

func (d *failedResumeDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	if request.InitialInput != nil {
		return runtime.SessionInfo{}, errors.New("unexpected input before resume commit")
	}
	if !d.released.Load() {
		return d.openRestore(ctx, request.ResumeID, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
