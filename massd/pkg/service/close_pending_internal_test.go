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

	"github.com/zoumo/mass/massd/internal/closetrace"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type pendingCloseDriver struct {
	pipe     *runtimefixture.Outputs
	closeErr error
	closes   atomic.Int32
}

func (d *pendingCloseDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*pendingCloseDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (*pendingCloseDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{}, errors.New("unexpected open")
}

func (*pendingCloseDriver) ResumeSession(context.Context, string, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{}, errors.New("unexpected resume")
}

func (*pendingCloseDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return errors.New("unexpected load")
}
func (*pendingCloseDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (*pendingCloseDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{}, errors.New("unexpected prompt")
}

func (*pendingCloseDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{}, errors.New("unexpected cancel")
}

func (*pendingCloseDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, errors.New("unexpected answer")
}

func (d *pendingCloseDriver) CloseSession(context.Context, string) error {
	d.closes.Add(1)
	return d.closeErr
}

func (d *pendingCloseDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type pendingCloseFactory struct{ driver *pendingCloseDriver }

func (f pendingCloseFactory) Validate(runtime.Config) error { return nil }

func (pendingCloseFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f pendingCloseFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func TestPublicCloseContinuesExpiredOverloadDrain(t *testing.T) {
	t.Run("concurrent callers", func(t *testing.T) { testPublicCloseContinuesExpiredOverloadDrain(t, false) })
	t.Run("caller abandons wait", func(t *testing.T) { testPublicCloseContinuesExpiredOverloadDrain(t, true) })
}

func testPublicCloseContinuesExpiredOverloadDrain(t *testing.T, abandon bool) {
	t.Helper()
	driver := &sharedProcessDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		exit:               make(chan struct{}), release: make(chan struct{}),
	}
	close(driver.release)
	svc, ctx := newProcessService(t, driver, nil)
	original, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "slow"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	svc.mu.Lock()
	run := svc.runs["agent"]
	l := run.lanes[ref.SessionID]
	l.overloaded = true
	source := l.source
	svc.mu.Unlock()
	fact := acceptedExitFact(t, original.Status.NativeID, "slow", source)
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	require.NoError(t, broadcast.AddHandler(&firstFactGate{first: fact.EventID, wait: gate, entered: entered}))
	require.NoError(t, driver.pipe.Send(ctx, fact))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("required publication did not reach the handler")
	}

	autoCtx, expire := context.WithCancel(ctx)
	defer expire()
	auto := make(chan error, 1)
	go func() {
		_, err := svc.closeOverloadedSession(autoCtx, ref, run, source)
		auto <- err
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return l.nativeClosed && l.closeAttempt != nil
	}, time.Second, time.Millisecond)
	type result struct {
		session resource.Session
		err     error
	}
	requestClose := func(wait context.Context) <-chan result {
		explicit := make(chan result, 1)
		go func() {
			closed, err := svc.CloseSession(wait, ref)
			explicit <- result{closed, err}
		}()
		return explicit
	}
	wait, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	explicit := requestClose(wait)
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return run.historyChanged != nil
	}, time.Second, time.Millisecond, "public Close must join the in-flight overload drain")
	var waiters []<-chan result
	if abandon {
		stopWaiting()
		select {
		case closed := <-explicit:
			require.ErrorContains(t, closed.err, "lifecycle_wait_abandoned")
		case <-ctx.Done():
			t.Fatal("public Close did not return after its caller canceled")
		}
	} else {
		waiters = append(waiters, explicit, requestClose(ctx))
	}
	expire()
	select {
	case err := <-auto:
		require.ErrorContains(t, err, sessionCloseFailed)
	case <-ctx.Done():
		t.Fatal("overload drain did not relinquish its ownership")
	}
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	release()
	for _, waiter := range waiters {
		select {
		case closed := <-waiter:
			require.NoError(t, closed.err)
			require.Equal(t, original.Metadata.UID, closed.session.Metadata.UID)
			require.Equal(t, events.SessionState("offline"), closed.session.Status.State)
		case <-ctx.Done():
			t.Fatal("public Close did not finish draining the original binding")
		}
	}
	require.Eventually(t, func() bool {
		current, err = svc.GetSession(ref)
		return err == nil && current.Status.State == "offline"
	}, time.Second, time.Millisecond, "the accepted Close must finish without another request")
	require.Equal(t, original.Metadata.UID, current.Metadata.UID)
	require.Equal(t, resource.SessionReasonOwnerReleased, current.Status.Reason)
	require.EqualValues(t, 1, driver.closes.Load())
	awaitServiceHistory(t, svc, ref, fact)
}

type failOfflineOnce struct {
	metastore.MetaStore
	failed atomic.Bool
}

func (m *failOfflineOnce) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == "offline" && m.failed.CompareAndSwap(false, true) {
		return resource.Session{}, errors.New("injected offline status failure")
	}
	return m.MetaStore.UpdateSession(r)
}

func TestCloseSettlesPendingWithoutHandleUsingReleaseProof(t *testing.T) {
	for _, test := range []struct {
		name      string
		released  bool
		closeErr  error
		offline   bool
		closeCall int32
	}{
		{name: "already-released", released: true, offline: true},
		{name: "close-succeeds", closeErr: nil, offline: true, closeCall: 1},
		{name: "close-unresolved", closeErr: errors.New("private provider failure"), offline: false, closeCall: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, st, driver, ref := newPendingCloseFixture(t)
			driver.closeErr = test.closeErr
			op := &opening{
				address:  runtime.Address{Namespace: "one", SessionName: "pending"},
				done:     make(chan struct{}),
				native:   runtime.SessionInfo{SessionID: "native-pending"},
				released: test.released,
				err:      errors.New("private pending failure"),
			}
			svc.mu.Lock()
			op.binding = pendingBinding(driver, op.native.SessionID)
			svc.runs["agent"].pending[addressKey(op.address)] = op
			close(op.done)
			svc.mu.Unlock()

			closed, err := svc.CloseSession(context.Background(), ref)
			current, readErr := st.Meta.GetSession(ref)
			require.NoError(t, readErr)
			if test.offline {
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
				require.Equal(t, events.SessionState("offline"), current.Status.State)
				svc.mu.Lock()
				_, retained := svc.runs["agent"].pending[addressKey(op.address)]
				svc.mu.Unlock()
				require.False(t, retained, "settled reservation must not remain owned")
			} else {
				require.Error(t, err)
				require.Equal(t, events.SessionState("closing"), current.Status.State)
				require.Equal(t, "session_close_failed", current.Status.Reason)
				svc.mu.Lock()
				retained := svc.runs["agent"].pending[addressKey(op.address)]
				svc.mu.Unlock()
				require.Same(t, op, retained, "unresolved reservation must retain its original owner")

				driver.closeErr = nil
				closed, err = svc.CloseSession(context.Background(), ref)
				require.NoError(t, err, "explicit retry must settle the retained SDK target")
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
			}
			require.Equal(t, test.closeCall, driver.closes.Load())

			svc.mu.Lock()
			delete(svc.runs["agent"].pending, addressKey(op.address))
			svc.mu.Unlock()
		})
	}
}

func TestCloseRetainsPendingWithoutHandleOrReleaseProof(t *testing.T) {
	svc, st, driver, ref := newPendingCloseFixture(t)
	op := &opening{
		address: runtime.Address{Namespace: "one", SessionName: "pending"},
		done:    make(chan struct{}),
		err:     errors.New("private pending failure"),
	}
	svc.mu.Lock()
	op.binding = pendingBinding(driver, op.native.SessionID)
	svc.runs["agent"].pending[addressKey(op.address)] = op
	close(op.done)
	svc.mu.Unlock()

	_, err := svc.CloseSession(context.Background(), ref)
	require.Error(t, err)
	current, readErr := st.Meta.GetSession(ref)
	require.NoError(t, readErr)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, "session_close_failed", current.Status.Reason)
	require.Zero(t, driver.closes.Load())
	svc.mu.Lock()
	require.Same(t, op, svc.runs["agent"].pending[addressKey(op.address)])
	delete(svc.runs["agent"].pending, addressKey(op.address))
	svc.mu.Unlock()
}

func TestCloseSettlesPendingBufferedEventsBeforeOffline(t *testing.T) {
	svc, _, driver, ref := newPendingCloseFixture(t)
	source := events.NewSource()
	event, err := events.NewEvent(events.EventBase{
		EventID:   "10000000-0000-4000-8000-000000000322",
		Namespace: "one", SessionName: "pending", SessionID: "native-pending",
		ItemID: "pending-final", Time: time.Now(),
	}, events.AgentMessage{MessageID: "pending-final", Content: []events.ContentBlock{events.Text("settled")}}, source)
	require.NoError(t, err)
	op := &opening{
		address: runtime.Address{Namespace: "one", SessionName: "pending"},
		done:    make(chan struct{}),
		native:  runtime.SessionInfo{SessionID: "native-pending", Source: source},
		events:  []events.StreamItem{{Event: event}},
	}
	svc.mu.Lock()
	op.binding = pendingBinding(driver, op.native.SessionID)
	svc.runs["agent"].pending[addressKey(op.address)] = op
	close(op.done)
	svc.mu.Unlock()

	closed, err := svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.EqualValues(t, 1, driver.closes.Load())
	awaitOnlyProjectedFact(t, svc, ref, event.EventID)
}

func TestCloseWithoutHandleRetainsUnresolvedHistoryLoad(t *testing.T) {
	svc, st, driver, _ := newPendingCloseFixture(t)
	ref := resource.SessionRef{SessionID: serviceTestSessionID("unresolved-load")}
	_, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "unresolved-load"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status: resource.SessionStatus{
			SessionID: ref.SessionID,
			NativeID:  "unresolved-load",
			State:     events.Unknown,
			HistoryLoad: &resource.HistoryLoadStatus{
				LoadID: "load-pending",
				Phase:  "accepted",
			},
		},
	})
	require.NoError(t, err)

	_, err = svc.CloseSession(context.Background(), ref)
	require.Error(t, err)
	current, readErr := st.Meta.GetSession(ref)
	require.NoError(t, readErr)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, "session_close_failed", current.Status.Reason)
	require.Zero(t, driver.closes.Load())
}

func TestCloseRetriesStatusOnlyFailureWithoutHandle(t *testing.T) {
	svc, st, driver, _ := newPendingCloseFixture(t)
	ref := resource.SessionRef{SessionID: serviceTestSessionID("status-only")}
	_, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "status-only"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: ref.SessionID, NativeID: "status-only", State: events.SessionState("closing")},
	})
	require.NoError(t, err)

	closed, err := svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Zero(t, driver.closes.Load())
}

func TestCloseRetriesPendingReleaseAfterStatusFailure(t *testing.T) {
	svc, st, driver, ref := newPendingCloseFixtureWithMeta(t, func(meta metastore.MetaStore) metastore.MetaStore {
		return &failOfflineOnce{MetaStore: meta}
	})
	op := &opening{
		address: runtime.Address{Namespace: "one", SessionName: "pending"},
		done:    make(chan struct{}),
		native:  runtime.SessionInfo{SessionID: "status-only"},
	}
	svc.mu.Lock()
	op.binding = pendingBinding(driver, op.native.SessionID)
	svc.runs["agent"].pending[addressKey(op.address)] = op
	close(op.done)
	svc.mu.Unlock()

	_, err := svc.CloseSession(context.Background(), ref)
	require.Error(t, err)
	current, readErr := st.Meta.GetSession(ref)
	require.NoError(t, readErr)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, "session_close_failed", current.Status.Reason)
	svc.mu.Lock()
	require.Same(t, op, svc.runs["agent"].pending[addressKey(op.address)], "release proof must survive a status-only failure")
	svc.mu.Unlock()

	closed, err := svc.CloseSession(context.Background(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.EqualValues(t, 1, driver.closes.Load(), "retry must not repeat a confirmed SDK close")
	svc.mu.Lock()
	_, retained := svc.runs["agent"].pending[addressKey(op.address)]
	svc.mu.Unlock()
	require.False(t, retained)
}

func TestCloseFailureReasonOmitsProviderDiagnostics(t *testing.T) {
	native := &runtime.OperationError{Code: "unavailable", Reason: "private_reason"}
	require.Equal(t, "failed", closetrace.Outcome(native))
	require.Equal(t, "context_canceled", closetrace.Outcome(context.Canceled))
	require.Equal(t, "context_deadline_exceeded", closetrace.Outcome(errors.Join(native, context.DeadlineExceeded)))
	require.Equal(t, "failed", closetrace.Outcome(errors.New("/private/provider/path and token")))
}

func newPendingCloseFixture(t *testing.T) (*Service, *massdtest.FileStores, *pendingCloseDriver, resource.SessionRef) {
	return newPendingCloseFixtureWithMeta(t, nil)
}

func newPendingCloseFixtureWithMeta(t *testing.T, wrap func(metastore.MetaStore) metastore.MetaStore) (*Service, *massdtest.FileStores, *pendingCloseDriver, resource.SessionRef) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	driver := &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}
	var meta metastore.MetaStore = st.Meta
	if wrap != nil {
		meta = wrap(meta)
	}
	svc := NewWithOptions(
		meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"pending": pendingCloseFactory{driver}}),
		Options{SessionIdleTimeout: DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "pending", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	_, err = st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "pending"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status: resource.SessionStatus{
			SessionID:         serviceTestSessionID("native-pending"),
			NativeID:          "native-pending",
			State:             events.Unknown,
			AppliedGeneration: 1,
		},
		Recovery: serviceTestRecovery(t, svc),
	})
	require.NoError(t, err)
	return svc, st, driver, resource.SessionRef{SessionID: serviceTestSessionID("native-pending")}
}

func (d *pendingCloseDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
