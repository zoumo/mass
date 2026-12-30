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

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type mixedResumeDriver struct {
	*failedResumeDriver
	retired  events.Source
	buffered []events.SessionEvent
}

func (d *mixedResumeDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{SessionID: d.native.SessionID, Source: d.retired}, nil
}

func (d *mixedResumeDriver) CloseSession(ctx context.Context, id string) error {
	if d.restores.Load() == 0 {
		return d.pendingCloseDriver.CloseSession(ctx, id)
	}
	return d.failedResumeDriver.CloseSession(ctx, id)
}

func (d *mixedResumeDriver) openRestore(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	for _, fact := range d.buffered {
		if err := d.pipe.Send(ctx, fact); err != nil {
			return d.native, err
		}
	}
	if err := d.pipe.Flush(ctx); err != nil {
		return d.native, err
	}
	return d.failedResumeDriver.openRestore(ctx, id, address, spec)
}

func TestFailedResumeCleanupPreservesSourceOrder(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "close"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			testFailedResumeCleanupPreservesSourceOrder(t, stop)
		})
	}
}

func testFailedResumeCleanupPreservesSourceOrder(t *testing.T, stop bool) {
	t.Helper()
	const id = "thread-original"
	driver := &mixedResumeDriver{
		failedResumeDriver: &failedResumeDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
			native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
			exit:               make(chan struct{}),
			watcherEntered:     make(chan struct{}),
			watcherReady:       make(chan struct{}),
		},
		retired: events.NewSource(),
	}
	head := acceptedExitFact(t, id, "original", driver.native.Source)
	current := acceptedExitFact(t, id, "original", driver.native.Source)
	retired := acceptedExitFact(t, id, "original", driver.retired)
	stale := acceptedExitFact(t, id, "original", events.NewSource())
	driver.buffered = []events.SessionEvent{head, current, stale, retired}
	var fault atomic.Bool
	fault.Store(true)
	writeErr := errors.New("original history append failed")
	svc, ctx := newProcessService(t, driver, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			if batch[0].EventID == head.EventID && fault.Load() {
				return nil, writeErr
			}
			return history.Append(id, batch)
		}}
	})
	exit := sync.OnceFunc(func() { close(driver.exit) })
	defer close(driver.watcherReady)
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	t.Cleanup(func() {
		fault.Store(false)
		exit()
		// Keep the fixture releasable even on a regression in prefix routing.
		svc.mu.Lock()
		if run := svc.runs["agent"]; run != nil {
			if op := run.pending[addressKey(runtime.Address{Namespace: "one", SessionName: "original"})]; op != nil {
				op.events = nil
			}
		}
		svc.mu.Unlock()
	})
	created, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref.SessionID = created.Status.SessionID
	_, err = svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	subscription, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, subscription.Close()) })
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("one input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	exit()
	settle := func() error {
		if stop {
			_, err := svc.StopRuntime(ctx, "agent")
			return err
		}
		_, err := svc.CloseSession(ctx, ref)
		return err
	}
	err = settle()
	if stop {
		require.ErrorIs(t, err, writeErr)
	} else {
		require.ErrorContains(t, err, sessionCloseFailed)
	}
	page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Events, "later facts must wait for the first accepted fact")
	require.Empty(t, subscription.Events())

	fault.Store(false)
	require.NoError(t, settle())
	require.NoError(t, settle())
	currentSession, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), currentSession.Status.State)
	require.EqualValues(t, 1, driver.releases.Load())
	require.EqualValues(t, 1, driver.restores.Load())
	require.Len(t, subscription.Events(), 2)
	for _, eventID := range []string{head.EventID, current.EventID} {
		require.Equal(t, eventID, (<-subscription.Events()).EventID)
	}
	awaitServiceHistory(t, svc, ref, head, current)
}

func TestStopFailedResumeRetainsMisroutedCurrentFact(t *testing.T) {
	const id = "thread-original"
	driver := &failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		exit:               make(chan struct{}),
		watcherEntered:     make(chan struct{}),
		watcherReady:       make(chan struct{}),
	}
	driver.fact = acceptedExitFact(t, "wrong-session", "original", driver.native.Source)
	svc, ctx := newProcessService(t, driver, nil)
	exit := sync.OnceFunc(func() { close(driver.exit) })
	defer close(driver.watcherReady)
	key := addressKey(runtime.Address{Namespace: "one", SessionName: "original"})
	t.Cleanup(func() {
		exit()
		svc.mu.Lock()
		if run := svc.runs["agent"]; run != nil && run.pending[key] != nil {
			run.pending[key].events = nil
		}
		svc.mu.Unlock()
	})
	_, err := svc.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"},
		Recovery: serviceTestRecovery(t, svc),
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("one input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	_, err = svc.StopRuntime(ctx, "agent")
	require.ErrorContains(t, err, "runtime_stop_unsettled")
	exit()
	for range 2 {
		_, err = svc.StopRuntime(ctx, "agent")
		require.ErrorContains(t, err, "pending event source mismatch")
	}
	require.Zero(t, driver.releases.Load())
	svc.mu.Lock()
	retained := append([]events.StreamItem(nil), svc.runs["agent"].pending[key].events...)
	svc.mu.Unlock()
	require.Len(t, retained, 1)
	require.Equal(t, driver.fact.EventID, retained[0].Event.EventID)
}

type failedResumeBurstDriver struct {
	*failedResumeDriver
	burst      []events.SessionEvent
	retired    events.Source
	firstTaken <-chan struct{}
}

func (d *failedResumeBurstDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{SessionID: d.native.SessionID, Source: d.retired}, nil
}

func (d *failedResumeBurstDriver) CloseSession(ctx context.Context, id string) error {
	if d.restores.Load() == 0 {
		return d.pendingCloseDriver.CloseSession(ctx, id)
	}
	return d.failedResumeDriver.CloseSession(ctx, id)
}

func (d *failedResumeBurstDriver) Release(ctx context.Context, id string, source events.Source) (bool, error) {
	select {
	case <-d.exit:
	default:
		return false, nil
	}
	if err := d.sendBurst(ctx); err != nil {
		return true, err
	}
	return d.failedResumeDriver.Release(ctx, id, source)
}

func (d *failedResumeBurstDriver) sendBurst(ctx context.Context) error {
	for i, f := range d.burst {
		if err := d.pipe.Send(ctx, f); err != nil {
			return err
		}
		if i == 0 && d.firstTaken != nil {
			select {
			case <-d.firstTaken:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

type firstFactGate struct {
	first   string
	wait    <-chan struct{}
	entered chan<- struct{}
	handled atomic.Int32
}

func (h *firstFactGate) Handle(e events.SessionEvent) error {
	if e.EventID == h.first {
		close(h.entered)
		<-h.wait
	}
	h.handled.Add(1)
	return nil
}
func (*firstFactGate) Required() bool { return true }
func (*firstFactGate) Close() error   { return nil }

func TestCloseFailedResumeRestartsPausedReader(t *testing.T) {
	t.Run("current source", func(t *testing.T) { testCloseFailedResumeRestartsPausedReader(t, false) })
	t.Run("retired source cannot enter new lane", func(t *testing.T) { testCloseFailedResumeRestartsPausedReader(t, true) })
}

func testCloseFailedResumeRestartsPausedReader(t *testing.T, retired bool) {
	t.Helper()
	const id = "thread-original"
	source := events.NewSource()
	driver := &failedResumeBurstDriver{
		failedResumeDriver: &failedResumeDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(512)},
			native:             runtime.SessionInfo{SessionID: id, Source: source},
			exit:               make(chan struct{}), watcherEntered: make(chan struct{}), watcherReady: make(chan struct{}),
		},
		retired: events.NewSource(),
	}
	for range queueCapacity + 1 {
		driver.burst = append(driver.burst, failedResumeStateFact(t, id, source))
	}
	lastSource := source
	if retired {
		driver.burst = append(driver.burst, acceptedExitFact(t, id, "original", driver.retired))
	}
	late := acceptedExitFact(t, id, "original", lastSource)
	driver.burst = append(driver.burst, late)
	svc, ctx := newProcessService(t, driver, nil)
	defer close(driver.watcherReady)
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	if retired {
		initial := failedResumeSession(t, svc, id)
		initial.Status = resource.SessionStatus{}
		created, err := svc.CreateSession(ctx, initial)
		require.NoError(t, err)
		ref.SessionID = created.Status.SessionID
		_, err = svc.CloseSession(ctx, ref)
		require.NoError(t, err)
	} else {
		_, err := svc.meta.CreateSession(failedResumeSession(t, svc, id))
		require.NoError(t, err)
	}
	gate := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(gate) })
	defer unblock()
	b, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	firstTaken := make(chan struct{})
	driver.firstTaken = firstTaken
	handler := &firstFactGate{first: driver.burst[0].EventID, wait: gate, entered: firstTaken}
	require.NoError(t, b.AddHandler(handler))
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	close(driver.exit)
	result := make(chan error, 1)
	go func() { _, err := svc.CloseSession(ctx, ref); result <- err }()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		run := svc.runs["agent"]
		return run.retained() != nil && run.retained().entry.item.Event.EventID == late.EventID && run.retained().destination(run) == run.lanes[ref.SessionID]
	}, time.Second, time.Millisecond)
	unblock()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		require.NoError(t, svc.ReconcileDelivery(ctx, "agent"), "cleanup hands the retained event back to the reader")
		require.NoError(t, <-result)
		t.Fatal("public Close failed to restart the paused reader")
	}
	require.EqualValues(t, queueCapacity+2, handler.handled.Load())
	require.EqualValues(t, 1, driver.releases.Load())
	awaitServiceHistory(t, svc, ref, late)
}

func TestFailedResumeAdoptsPausedOpeningDelivery(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "close"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			const id = "thread-original"
			driver := &failedResumeDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(512), closeErr: errors.New("native binding still active")},
				native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
				exit:               make(chan struct{}), watcherEntered: make(chan struct{}), watcherReady: make(chan struct{}),
			}
			svc, ctx := newProcessService(t, driver, nil)
			defer close(driver.watcherReady)
			ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
			_, err := svc.meta.CreateSession(failedResumeSession(t, svc, id))
			require.NoError(t, err)
			_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}})
			require.ErrorContains(t, err, "outcome_unknown")
			first := acceptedExitFact(t, id, "original", driver.native.Source)
			require.NoError(t, driver.pipe.Send(ctx, first))
			for range queueCapacity - 1 {
				require.NoError(t, driver.pipe.Send(ctx, failedResumeStateFact(t, id, driver.native.Source)))
			}
			retained := acceptedExitFact(t, id, "original", driver.native.Source)
			after := acceptedExitFact(t, id, "original", driver.native.Source)
			require.NoError(t, driver.pipe.Send(ctx, retained))
			require.NoError(t, driver.pipe.Send(ctx, after))
			require.Eventually(t, func() bool {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				return svc.runs["agent"].retained() != nil
			}, time.Second, time.Millisecond)
			close(driver.exit)
			for range 2 {
				require.NoError(t, settleFailedResume(ctx, svc, ref, stop))
			}
			require.EqualValues(t, 1, driver.releases.Load())
			awaitServiceHistory(t, svc, ref, first, retained, after)
		})
	}
}

func TestFailedResumePublicRetryRecoversHistoryDuringRelease(t *testing.T) {
	t.Run("close Session", func(t *testing.T) { testFailedResumeRetriesLateHistoryFailure(t, false) })
	t.Run("stop releasing Session", func(t *testing.T) { testFailedResumeRetriesLateHistoryFailure(t, true) })
}

func testFailedResumeRetriesLateHistoryFailure(t *testing.T, stop bool) {
	t.Helper()
	const id = "thread-original"
	source := events.NewSource()
	driver := &failedResumeBurstDriver{
		failedResumeDriver: &failedResumeDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(512), closeErr: errors.New("native binding still active")},
			native:             runtime.SessionInfo{SessionID: id, Source: source},
			exit:               make(chan struct{}), watcherEntered: make(chan struct{}), watcherReady: make(chan struct{}),
		},
	}
	first := acceptedExitFact(t, id, "original", source)
	last := acceptedExitFact(t, id, "original", source)
	driver.burst = append(driver.burst, first)
	for range queueCapacity + 7 {
		driver.burst = append(driver.burst, failedResumeStateFact(t, id, source))
	}
	driver.burst = append(driver.burst, last)
	var fault atomic.Bool
	fault.Store(true)
	appendErr := errors.New("transient history outage during native release")
	svc, ctx := newProcessService(t, driver, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			if batch[0].EventID == first.EventID && fault.Load() {
				return nil, appendErr
			}
			return history.Append(id, batch)
		}}
	})
	defer close(driver.watcherReady)
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	t.Cleanup(func() {
		fault.Store(false)
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = svc.ReconcileHistory(cleanup, ref)
	})
	_, err := svc.meta.CreateSession(failedResumeSession(t, svc, id))
	require.NoError(t, err)
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	close(driver.exit)
	original := make(chan error, 1)
	go func() { original <- settleFailedResume(ctx, svc, ref, stop) }()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		run := svc.runs["agent"]
		return run != nil && run.retained() != nil && run.lanes[ref.SessionID] != nil && run.lanes[ref.SessionID].historyRetry != nil
	}, time.Second, time.Millisecond)
	page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Events)
	keptFault := settleFailedResume(ctx, svc, ref, stop)
	if stop {
		require.ErrorIs(t, keptFault, appendErr)
	} else {
		require.ErrorContains(t, keptFault, "session_close_failed")
	}
	fault.Store(false)
	require.NoError(t, settleFailedResume(ctx, svc, ref, stop))
	require.NoError(t, <-original)
	require.EqualValues(t, 1, driver.releases.Load())
	awaitServiceHistory(t, svc, ref, first, last)
}

func settleFailedResume(ctx context.Context, svc *Service, ref resource.SessionRef, stop bool) error {
	if stop {
		_, err := svc.StopRuntime(ctx, "agent")
		return err
	}
	_, err := svc.CloseSession(ctx, ref)
	return err
}

func serviceTestSessionID(nativeID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nativeID)).String()
}

func serviceTestRecovery(t *testing.T, svc *Service) resource.SessionRecovery {
	t.Helper()
	owner, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	return resource.SessionRecovery{RuntimeUID: owner.Metadata.UID}
}

func failedResumeSession(t *testing.T, svc *Service, id string) resource.Session {
	t.Helper()
	return resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"},
		Recovery: serviceTestRecovery(t, svc),
	}
}

func failedResumeStateFact(t *testing.T, id string, source events.Source) events.SessionEvent {
	t.Helper()
	idle := events.Idle
	e, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), SessionID: id, Namespace: "one", SessionName: "original", Time: time.Now(),
	}, events.StateUpdate{State: idle}, source)
	require.NoError(t, err)
	return e
}

func awaitServiceHistory(t *testing.T, svc *Service, ref resource.SessionRef, want ...events.SessionEvent) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
		require.NoError(c, err)
		require.Len(c, page.Events, len(want))
		for i, fact := range want {
			require.Equal(c, fact.EventID, page.Events[i].EventID)
		}
	}, time.Second, time.Millisecond)
}

func (d *mixedResumeDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID != "" {
		return d.openRestore(ctx, request.ResumeID, address, request.Spec)
	}
	return d.OpenSession(ctx, address, request.Spec)
}

func (d *failedResumeBurstDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.failedResumeDriver.Open(ctx, address, request)
}
