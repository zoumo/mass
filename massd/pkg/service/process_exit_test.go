package service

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

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type sharedProcessDriver struct {
	*pendingCloseDriver
	exit, release chan struct{}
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

func (*sharedProcessDriver) OpenSession(_ context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	return runtime.DriverSession{SessionID: address.SessionName, Source: events.NewSource()}, nil
}

type sharedProcessFactory struct {
	pendingCloseFactory
	first *sharedProcessDriver
}

func (f *sharedProcessFactory) New(string, runtime.Config) (runtime.Driver, error) {
	if f.first != nil {
		driver := f.first
		f.first = nil
		return driver, nil
	}
	return &pendingCloseDriver{pipe: events.NewEventPipe(8)}, nil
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
		pendingCloseDriver: &pendingCloseDriver{pipe: events.NewEventPipe(8)},
		exit:               make(chan struct{}), release: make(chan struct{}),
	}
	meta := &partialExitStore{MetaStore: stores.Meta}
	svc := NewWithOptions(meta, stores.Events, runtime.NewRegistry(map[string]runtime.Factory{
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
		Spec:     resource.SessionSpec{RuntimeRef: "agent"}, Status: resource.SessionStatus{SessionID: "unbound", State: "offline"},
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
	driver := &turnReconciliationDriver{}
	svc, run, lane, native := turnReconciliationFixture(t, driver)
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
		EventID: uuid.NewString(), SessionID: native.SessionID, Namespace: "one", SessionName: "original",
		ItemID: "accepted", Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: "accepted", Content: []events.ContentBlock{events.Text("already accepted")}}, native.Source)
	require.NoError(t, err)
	lane.queue <- delivery{item: events.StreamItem{Event: fact}}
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
	require.NoError(t, svc.ReconcileHistory(ctx, ref))
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	current, err = svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	offline, err := svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), offline.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)
	require.EqualValues(t, 1, driver.closes.Load())
	got, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, got.Events, 1)
	require.Equal(t, fact.EventID, got.Events[0].EventID)
}

type blockingExitCloseDriver struct {
	runtime.Driver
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
	svc, run, lane, native := turnReconciliationFixture(t, driver)
	ref := resource.SessionRef{SessionID: native.SessionID}
	var unblock sync.Once
	finish := func() { unblock.Do(func() { close(driver.finish) }) }
	defer finish()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	explicit := make(chan error, 1)
	go func() {
		_, err := svc.closeSession(ctx, ref, nil)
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
