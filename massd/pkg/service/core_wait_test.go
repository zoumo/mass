package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type waitCore struct {
	runtime.Core
	sessions chan *waitSession
	done     chan struct{}
	finish   func()
	stops    atomic.Int32
}

func (core *waitCore) Validate(runtime.Config) error                    { return nil }
func (core *waitCore) New(string, runtime.Config) (runtime.Core, error) { return core, nil }
func (core *waitCore) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}
func (core *waitCore) Stop(context.Context) error { core.stops.Add(1); core.finish(); return nil }
func (core *waitCore) Wait(ctx context.Context) error {
	select {
	case <-core.done:
		return errors.New("connection terminated")
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (core *waitCore) NewSession(runtime.Address) runtime.Session { return <-core.sessions }

type waitSession struct {
	runtime.Session
	pipe        *events.EventPipe
	first, tail events.SessionEvent
	done        chan struct{}
	finish      func()
	fail        atomic.Bool
	closes      atomic.Int32
	cancels     atomic.Int32
}

func (session *waitSession) Cancel(context.Context) (runtime.CancelReceipt, error) {
	session.cancels.Add(1)
	return runtime.CancelReceipt{}, nil
}

func (*waitSession) Status() agent.SessionStatus {
	return agent.SessionStatus{State: agent.StateUnknown}
}

func (session *waitSession) Events() events.Stream { return session.pipe }
func (session *waitSession) Open(ctx context.Context, _ runtime.OpenRequest) (runtime.SessionInfo, error) {
	if err := session.pipe.Send(ctx, session.first); err != nil {
		return runtime.SessionInfo{}, err
	}
	return runtime.SessionInfo{SessionID: session.first.SessionID, Source: session.first.Source()}, session.pipe.Flush(ctx)
}

func (session *waitSession) Wait(ctx context.Context) error {
	select {
	case <-session.done:
		return errors.New("session ended")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (session *waitSession) Close(ctx context.Context) error {
	session.closes.Add(1)
	if session.fail.Load() {
		return errors.New("release not confirmed")
	}
	session.finish()
	if err := session.pipe.Send(ctx, session.tail); err != nil {
		return err
	}
	session.pipe.End(nil)
	return nil
}

func newWaitService(t *testing.T) (*Service, *waitCore) {
	t.Helper()
	return newWaitServiceWithMeta(t, nil)
}

func newWaitServiceWithMeta(t *testing.T, wrapMeta func(metastore.MetaStore) metastore.MetaStore) (*Service, *waitCore) {
	t.Helper()
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stores.Close()) })
	core := &waitCore{done: make(chan struct{}), sessions: make(chan *waitSession, 1)}
	core.finish = sync.OnceFunc(func() { close(core.done) })
	var meta metastore.MetaStore = stores.Meta
	if wrapMeta != nil {
		meta = wrapMeta(meta)
	}
	svc := NewWithOptions(meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": core}), Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	return svc, core
}

func queueWaitSession(t *testing.T, core *waitCore, name string) *waitSession {
	t.Helper()
	source := events.NewSource()
	session := &waitSession{done: make(chan struct{}), pipe: events.NewEventPipe(4), first: acceptedExitFact(t, name, name, source), tail: acceptedExitFact(t, name, name, source)}
	session.finish = sync.OnceFunc(func() { close(session.done) })
	core.sessions <- session
	return session
}

func openWaitSession(t *testing.T, svc *Service, core *waitCore, name string) *waitSession {
	t.Helper()
	session := queueWaitSession(t, core, name)
	_, err := svc.CreateSession(t.Context(), stopCloseSession(t, name))
	require.NoError(t, err)
	return session
}

func TestCoreWaitWithoutSessions(t *testing.T) {
	svc, core := newWaitService(t)
	probe, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, core.Wait(probe), context.Canceled)
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", current.Status.State)
	core.finish()
	require.Eventually(t, func() bool {
		current, err := svc.GetRuntime("agent")
		return err == nil && current.Status.State == "stopped"
	}, 2*time.Second, time.Millisecond)
	require.EqualValues(t, 1, core.stops.Load())
}

func TestSessionWaitRetainsUnreleasedOwnerAndDrainsTail(t *testing.T) {
	svc, core := newWaitService(t)
	first := openWaitSession(t, svc, core, "first")
	peer := openWaitSession(t, svc, core, "peer")
	first.fail.Store(true)
	first.finish()
	ref := resource.SessionRef{SessionID: "first"}
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(ref)
		return err == nil && current.Status.State == "closing" && current.Status.Reason == sessionCloseFailed
	}, 2*time.Second, time.Millisecond)
	require.Zero(t, peer.closes.Load())
	require.Zero(t, core.stops.Load())
	first.fail.Store(false)
	closed, err := svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
	awaitServiceHistory(t, svc, ref, first.first, first.tail)
	core.finish()
	require.Eventually(t, func() bool {
		current, err := svc.GetRuntime("agent")
		return err == nil && current.Status.State == "stopped"
	}, 2*time.Second, time.Millisecond)
	require.EqualValues(t, 2, first.closes.Load())
	require.EqualValues(t, 1, peer.closes.Load())
	awaitServiceHistory(t, svc, resource.SessionRef{SessionID: "peer"}, peer.first, peer.tail)
}

type blockedFlushStore struct {
	EventStore
	liveHistoryStore
	fail atomic.Bool
}

func (history *blockedFlushStore) FlushHistory(id string) error {
	if history.fail.Load() {
		return errors.New("WAL sync failed")
	}
	return history.liveHistoryStore.FlushHistory(id)
}

func TestSessionCloseRetriesTailFlushWithoutNativeClose(t *testing.T) {
	svc, core := newWaitService(t)
	history := &blockedFlushStore{EventStore: svc.history, liveHistoryStore: svc.history.(liveHistoryStore)}
	svc.history = history
	session := openWaitSession(t, svc, core, "tail")
	ref := resource.SessionRef{SessionID: "tail"}
	history.fail.Store(true)
	_, err := svc.CloseSession(t.Context(), ref)
	require.Error(t, err)
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "closing", string(current.Status.State))
	history.fail.Store(false)
	closed, err := svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, "offline", string(closed.Status.State))
	require.EqualValues(t, 1, session.closes.Load())
	awaitServiceHistory(t, svc, ref, session.first, session.tail)
}

func TestSessionLateWaitCannotReleaseReplacement(t *testing.T) {
	svc, core := newWaitService(t)
	original := openWaitSession(t, svc, core, "stable")
	ref := resource.SessionRef{SessionID: "stable"}
	svc.mu.Lock()
	run := svc.runs["agent"]
	previous := run.lanes[ref.SessionID]
	svc.mu.Unlock()
	_, err := svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	replacement := queueWaitSession(t, core, "stable")
	_, err = svc.ResumeSession(t.Context(), ref)
	require.NoError(t, err)
	svc.releaseExitedSession(t.Context(), run, previous, ref.SessionID, original.first.Source())
	_, err = svc.Cancel(t.Context(), ref)
	require.NoError(t, err)
	require.Zero(t, original.cancels.Load())
	require.EqualValues(t, 1, replacement.cancels.Load())
	require.Zero(t, replacement.closes.Load())
}

type closeFailCommitStore struct {
	metastore.MetaStore
	once     sync.Once
	onCommit func()
}

func (m *closeFailCommitStore) UpdateSession(r resource.Session) (resource.Session, error) {
	updated, err := m.MetaStore.UpdateSession(r)
	if err == nil && r.Status.State == "closing" && r.Status.Reason == sessionCloseFailed {
		m.once.Do(m.onCommit)
	}
	return updated, err
}

func TestCloseRetryAfterCommittedCloseFailureDoesNotJoinDyingAttempt(t *testing.T) {
	store := &closeFailCommitStore{}
	svc, core := newWaitServiceWithMeta(t, func(meta metastore.MetaStore) metastore.MetaStore {
		store.MetaStore = meta
		return store
	})
	first := openWaitSession(t, svc, core, "first")
	ref := resource.SessionRef{SessionID: "first"}
	first.fail.Store(true)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	type closeResult struct {
		closed resource.Session
		err    error
	}
	attemptCleared := make(chan bool, 1)
	retryResult := make(chan closeResult, 1)
	store.onCommit = func() {
		svc.mu.Lock()
		run := svc.runs["agent"]
		var l *lane
		if run != nil {
			l = run.lanes["first"]
		}
		cleared := l != nil && l.closeAttempt == nil
		svc.mu.Unlock()
		attemptCleared <- cleared

		first.fail.Store(false)
		go func() {
			closed, err := svc.CloseSession(ctx, ref)
			retryResult <- closeResult{closed: closed, err: err}
		}()
	}

	first.finish()

	select {
	case cleared := <-attemptCleared:
		require.True(t, cleared, "closeAttempt must be cleared before session_close_failed is committed")
	case <-ctx.Done():
		t.Fatal("timed out waiting for session_close_failed commit")
	}

	select {
	case res := <-retryResult:
		require.NoError(t, res.err)
		require.Equal(t, "offline", string(res.closed.Status.State))
		require.Equal(t, resource.SessionReasonOwnerReleased, res.closed.Status.Reason)
	case <-ctx.Done():
		t.Fatal("timed out waiting for CloseSession retry")
	}

	require.EqualValues(t, 2, first.closes.Load())
	awaitServiceHistory(t, svc, ref, first.first, first.tail)
	core.finish()
	require.Eventually(t, func() bool {
		current, err := svc.GetRuntime("agent")
		return err == nil && current.Status.State == "stopped"
	}, 2*time.Second, time.Millisecond)
}
