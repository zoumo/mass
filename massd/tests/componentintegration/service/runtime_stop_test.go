package componentintegration_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

// The public RuntimeService must retain stop ownership after its caller leaves.
func (s *RecoverySuite) TestStopCallerLeavesButOriginalOwnerCompletes() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := s.svc.StopRuntime(ctx, "agent"); done <- err }()
	var owner context.Context
	select {
	case owner = <-s.d.closeEntered:
	case <-time.After(time.Second):
		s.FailNow("stop did not dispatch close")
	}
	cancel()
	select {
	case err := <-done:
		var public *runtime.OperationError
		s.Require().ErrorAs(err, &public)
		s.Equal("outcome_unknown", public.Code)
	case <-time.After(time.Second):
		s.FailNow("caller wait did not end")
	}
	s.Require().NoError(owner.Err(), "original stop must outlive caller cancellation")
	s.release()
	s.Eventually(func() bool {
		r, err := s.svc.GetRuntime("agent")
		return err == nil && r.Status.State == "stopped"
	}, time.Second, time.Millisecond)
	r, err := s.svc.GetSession(resource.SessionRef{Namespace: "one", Name: "slow"})
	s.Require().NoError(err)
	s.Equal("slow", r.Status.NativeID)
	s.EqualValues("offline", r.Status.State)
	s.Zero(r.Status.AppliedGeneration)
}

type stopDriver struct {
	fixture.WorkDriver
	closes   atomic.Int32
	cancels  atomic.Int32
	stops    atomic.Int32
	failStop atomic.Bool
	onClose  func(context.Context) error
	onStop   func(context.Context) error
	config   runtime.Config
	onStart  func(context.Context) (agent.Capabilities, error)
	onCancel func(context.Context, string) (runtime.CancelReceipt, error)
}

func (d *stopDriver) Cancel(ctx context.Context, id string) (runtime.CancelReceipt, error) {
	d.cancels.Add(1)
	if d.onCancel != nil {
		return d.onCancel(ctx, id)
	}
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *stopDriver) Start(ctx context.Context) (agent.Capabilities, error) {
	if d.onStart != nil {
		return d.onStart(ctx)
	}
	return agent.Capabilities{Trace: &agent.TraceCapabilities{Prompt: true}}, nil
}

func (d *stopDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.Source = events.NewSource()
	return runtime.SessionInfo{SessionID: id, Source: d.Source}, nil
}

func (d *stopDriver) CloseSession(ctx context.Context, _ string) error {
	d.closes.Add(1)
	if d.onClose != nil {
		return d.onClose(ctx)
	}
	return nil
}

func (d *stopDriver) Stop(ctx context.Context) error {
	if d.onStop != nil {
		if err := d.onStop(ctx); err != nil {
			return err
		}
	}
	d.stops.Add(1)
	if d.failStop.Load() {
		return errors.New("stop release unknown")
	}
	d.Pipe.End(nil)
	return nil
}

type stopFactory struct {
	drivers []*stopDriver
	onStart func(context.Context) (agent.Capabilities, error)
}

func (f *stopFactory) Validate(runtime.Config) error { return nil }

func (*stopFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f *stopFactory) New(_ string, config runtime.Config) (runtime.Core, error) {
	d := &stopDriver{Pipe: runtimefixture.NewOutputs(32), Entered: make(chan context.Context, 16), Release: make(chan struct{})}
	d.config = config
	d.onStart = f.onStart
	f.drivers = append(f.drivers, d)
	return runtimefixture.New(d), nil
}

type RuntimeStopSuite struct {
	suite.Suite
	svc     *service.Service
	factory *stopFactory
	d       *stopDriver
	ref     resource.SessionRef
	history *recoveryHistory
	meta    *stopMeta
	unknown bool
}

func TestRuntimeStopSuite(t *testing.T) { suite.Run(t, new(RuntimeStopSuite)) }
func (s *RuntimeStopSuite) SetupTest() {
	s.unknown = false
	st, err := massdtest.OpenFileStores(s.T().TempDir(), false)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(st.Close()) })
	s.factory = &stopFactory{}
	s.history = &recoveryHistory{EventStore: st.Events, entered: make(chan struct{}), release: make(chan struct{})}
	s.meta = &stopMeta{MetaStore: st.Meta, entered: make(chan struct{}), release: make(chan struct{})}
	s.svc = service.NewWithOptions(
		s.meta, s.history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": s.factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	s.T().Cleanup(func() {
		for _, d := range s.factory.drivers {
			d.failStop.Store(false)
			select {
			case <-d.Release:
			default:
				close(d.Release)
			}
		}
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := s.svc.Shutdown(c)
		if s.unknown {
			s.Require().Error(err)
		} else {
			s.Require().NoError(err)
		}
	})
	_, err = s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	s.Require().NoError(err)
	_, err = s.svc.StartRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	s.d = s.factory.drivers[0]
	r, err := s.svc.CreateSession(context.Background(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
	s.Require().NoError(err)
	s.ref = resource.SessionRef{SessionID: r.Status.SessionID}
}

func (s *RuntimeStopSuite) TestConfirmedSessionReleaseIsNotRedispatchedAfterDriverFailure() {
	s.d.failStop.Store(true)
	_, err := s.svc.StopRuntime(context.Background(), "agent")
	s.Require().Error(err)
	r, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal("stopping", r.Status.State)
	s.NotZero(r.Status.AppliedGeneration)
	s.Require().Error(s.svc.DeleteRuntime("agent"))
	_, err = s.svc.StartRuntime(context.Background(), "agent")
	s.Require().Error(err)
	s.d.failStop.Store(false)
	r, err = s.svc.StopRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	s.Equal("stopped", r.Status.State)
	s.Equal(int32(1), s.d.closes.Load(), "confirmed native release must not be sent again")
	s.Equal(int32(2), s.d.stops.Load(), "only unknown Driver stop is explicitly retried")
}

func (s *RuntimeStopSuite) TestCancelCannotEnterSessionAlreadyBeingReleased() {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.d.onClose = func(context.Context) error { close(entered); <-release; return nil }
	done := make(chan error, 1)
	go func() { _, err := s.svc.StopRuntime(context.Background(), "agent"); done <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		s.FailNow("close not entered")
	}
	c, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.svc.Cancel(c, s.ref)
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition, "release must atomically seal cancel dispatch too")
	unblock()
	s.Require().NoError(<-done)
}

func (s *SessionWorkSuite) TestStopWaitsForAllOriginalDispatchesAndTheirFacts() {
	s.driver.CancelBlock.Store(true)
	for _, kind := range []string{"input", "answer", "cancel"} {
		c, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			var err error
			switch kind {
			case "input":
				_, err = s.svc.SendPrompt(c, s.ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
			case "answer":
				_, err = s.svc.AnswerInteraction(c, s.ref, "original", nil)
			default:
				_, err = s.svc.Cancel(c, s.ref)
			}
			done <- err
		}()
		select {
		case <-s.driver.Entered:
		case <-time.After(time.Second):
			s.FailNow("dispatch not entered")
		}
		cancel()
		s.Require().Error(<-done)
	}
	e, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "accepted", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "accepted", Content: []events.ContentBlock{events.Text("complete fact")}}, s.driver.Source)
	s.Require().NoError(err)
	var once sync.Once
	s.driver.OnFinish = func() error {
		var err error
		once.Do(func() { err = s.driver.Pipe.Send(context.Background(), e) })
		return err
	}
	c, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = s.svc.StopRuntime(c, "agent")
	var public *runtime.OperationError
	s.Require().ErrorAs(err, &public)
	s.Equal("outcome_unknown", public.Code)
	s.driver.CancelBlock.Store(false)
	close(s.driver.Release)
	_, err = s.svc.StopRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	page := fixture.AwaitHistory(s.T(), e.EventID, func(page *store.HistoryPage) error {
		result, err := s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	s.Require().Len(page.Events, 1)
	s.Equal(e.EventID, page.Events[0].EventID)
}

func (s *RuntimeStopSuite) TestConcurrentStopWaitersShareOneDriverRelease() {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.d.onStop = func(context.Context) error { close(entered); <-release; return nil }
	done := make(chan error, 8)
	for range 8 {
		go func() { _, err := s.svc.StopRuntime(context.Background(), "agent"); done <- err }()
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		s.FailNow("driver release not entered")
	}
	unblock()
	for range 8 {
		s.Require().NoError(<-done)
	}
	s.Equal(int32(1), s.d.stops.Load())
	s.Equal(int32(1), s.d.closes.Load())
}

func (s *RuntimeStopSuite) TestRestartUsesNewConfigurationAndRetainsDirectory() {
	original, err := s.svc.GetSession(s.ref)
	s.Require().NoError(err)
	updated, err := s.svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"next": true}})
	s.Require().NoError(err)
	running, err := s.svc.StartRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	s.Equal(uint64(1), running.Status.AppliedGeneration)
	s.Require().Len(s.factory.drivers, 1)
	_, err = s.svc.StopRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	s.Require().ErrorIs(s.svc.DeleteRuntime("agent"), runtime.ErrFailedPrecondition)
	current, err := s.svc.GetSession(s.ref)
	s.Require().NoError(err)
	s.Equal(original.Metadata.UID, current.Metadata.UID)
	s.Equal(original.Metadata.CreatedAt, current.Metadata.CreatedAt)
	s.Equal(original.Metadata.Generation, current.Metadata.Generation)
	s.Equal(original.Spec, current.Spec)
	s.EqualValues("offline", current.Status.State)
	running, err = s.svc.StartRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	s.Equal(updated.Metadata.Generation, running.Status.AppliedGeneration)
	s.Require().Len(s.factory.drivers, 2)
	s.Equal(true, s.factory.drivers[1].config["next"])
	s.Empty(s.d.config)
}

func (s *RuntimeStopSuite) TestFailureLeavesOtherRuntimeIndependent() {
	s.d.failStop.Store(true)
	_, err := s.svc.StopRuntime(context.Background(), "agent")
	s.Require().Error(err)
	_, err = s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "healthy"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	s.Require().NoError(err)
	r, err := s.svc.StartRuntime(context.Background(), "healthy")
	s.Require().NoError(err)
	s.Equal("running", r.Status.State)
	s.Require().ErrorIs(s.svc.DeleteRuntime("healthy"), runtime.ErrFailedPrecondition)
	r, err = s.svc.StopRuntime(context.Background(), "healthy")
	s.Require().NoError(err)
	s.Equal("stopped", r.Status.State)
	s.Require().NoError(s.svc.DeleteRuntime("healthy"))
	r, err = s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal("stopping", r.Status.State)
}

func (s *RuntimeStopSuite) TestRPCStopRestartAndSafeDelete() {
	h, err := transport.New(s.svc, withServiceTestWriteTimeout(transport.Options{Token: "test-token"}))
	s.Require().NoError(err)
	defer h.Shutdown()
	server := httptest.NewServer(h)
	defer server.Close()
	c := newServiceTestClient(s.T(), "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", "test-token")
	defer c.Close()
	ctx := s.T().Context()
	var public *runtime.OperationError
	err = c.DeleteRuntime(ctx, "agent")
	s.Require().ErrorAs(err, &public)
	s.Equal("conflict", public.Code)
	s.d.failStop.Store(true)
	err = c.StopRuntime(ctx, "agent", nil)
	s.Require().ErrorAs(err, &public)
	s.Equal("outcome_unknown", public.Code)
	var runtimeValue resource.Runtime
	s.Require().NoError(c.GetRuntime(ctx, "agent", &runtimeValue))
	s.Equal("stopping", runtimeValue.Status.State)
	err = c.StartRuntime(ctx, "agent", nil)
	s.Require().ErrorAs(err, &public)
	s.Equal("conflict", public.Code)
	var healthy resource.Runtime
	s.Require().NoError(c.CreateRuntime(ctx, resource.Runtime{Metadata: resource.Metadata{Name: "healthy"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}}, &healthy))
	s.Require().NoError(c.StartRuntime(ctx, "healthy", &healthy))
	s.Require().NoError(c.StopRuntime(ctx, "healthy", &healthy))
	s.Require().NoError(c.DeleteRuntime(ctx, "healthy"))
	s.d.failStop.Store(false)
	s.Require().NoError(c.StopRuntime(ctx, "agent", &runtimeValue))
	s.Equal("stopped", runtimeValue.Status.State)
	err = c.DeleteRuntime(ctx, "agent")
	s.Require().ErrorAs(err, &public)
	s.Equal("conflict", public.Code)
	s.Require().NoError(c.StartRuntime(ctx, "agent", &runtimeValue))
	s.Equal("running", runtimeValue.Status.State)
	var unused resource.Runtime
	s.Require().NoError(c.CreateRuntime(ctx, resource.Runtime{Metadata: resource.Metadata{Name: "unused"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}}, &unused))
	s.Require().NoError(c.DeleteRuntime(ctx, "unused"))
	err = c.GetRuntime(ctx, "unused", &unused)
	s.Require().ErrorAs(err, &public)
	s.Equal("not_found", public.Code)
}

func (s *RuntimeStopSuite) TestStopRetainsOverflowArrivingDuringSessionRelease() {
	s.assertStopRetainsOverflow(false)
}

func (s *RuntimeStopSuite) TestCloseDoesNotCancelOriginalWorkBeforeFinalFactSettlement() {
	const finalEventID = "01234567-89ab-4cde-8fab-0123456789ab"
	var closed atomic.Bool
	s.d.onClose = func(ctx context.Context) error {
		closed.Store(true)
		final, err := events.NewEvent(events.EventBase{EventID: finalEventID, Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "final", Time: time.Now()}, events.AgentMessage{MessageID: "final", Content: []events.ContentBlock{events.Text("final close fact")}}, s.d.Source)
		if err != nil {
			return err
		}
		if err := s.d.Pipe.Send(ctx, final); err != nil {
			return err
		}
		return s.d.Pipe.Flush(ctx)
	}
	r, err := s.svc.CloseSession(context.Background(), s.ref)
	s.Require().NoError(err)
	s.EqualValues("offline", r.Status.State)
	s.True(closed.Load())
	s.Zero(s.d.cancels.Load(), "close must not cancel original work")
	page := fixture.AwaitHistory(s.T(), finalEventID, func(page *store.HistoryPage) error {
		result, err := s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	s.Require().Len(page.Events, 1)
	s.Equal(finalEventID, page.Events[0].EventID)
	s.Equal(fixture.ScopedItemID("original", "final"), page.Events[0].ItemID)
}

type unavailableFinalHistory struct {
	service.EventStore
	unavailable atomic.Bool
	rejected    atomic.Bool
}

func (h *unavailableFinalHistory) Append(id string, records []events.SessionEvent) (*string, error) {
	if h.unavailable.Load() {
		h.rejected.Store(true)
		return nil, errors.New("injected final history unavailable")
	}
	return h.EventStore.Append(id, records)
}

func (s *RuntimeStopSuite) TestCloseStorageFailureRetainsOriginalOwner() {
	const finalEventID = "01234567-89ab-4cde-8fab-0123456789ab"
	fault := &unavailableFinalHistory{EventStore: s.history.EventStore}
	fault.unavailable.Store(true)
	s.history.EventStore = fault
	var closed atomic.Bool
	s.d.onClose = func(ctx context.Context) error {
		if closed.Swap(true) {
			return errors.New("confirmed native release was redispatched")
		}
		final, err := events.NewEvent(events.EventBase{EventID: finalEventID, Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "final", Time: time.Now()}, events.AgentMessage{MessageID: "final", Content: []events.ContentBlock{events.Text("retained final fact")}}, s.d.Source)
		if err != nil {
			return err
		}
		if err := s.d.Pipe.Send(ctx, final); err != nil {
			return err
		}
		return s.d.Pipe.Flush(ctx)
	}
	_, err := s.svc.CloseSession(context.Background(), s.ref)
	var failure *runtime.OperationError
	s.Require().ErrorAs(err, &failure)
	s.Equal("outcome_unknown", failure.Code)
	s.Equal("session_close_failed", failure.Reason)
	s.Require().True(fault.rejected.Load(), "the first close must reach the final append fault")
	r, err := s.svc.GetSession(s.ref)
	s.Require().NoError(err)
	s.EqualValues("closing", r.Status.State, "release is not archival settlement")
	_, err = s.svc.SendPrompt(context.Background(), s.ref, runtime.Input{Content: []events.ContentBlock{events.Text("sealed")}})
	s.Require().Error(err, "storage failure must not reopen input admission")
	fault.unavailable.Store(false)
	closedSession, err := s.svc.CloseSession(context.Background(), s.ref)
	s.Require().NoError(err, "explicit close must settle storage without repeating native release")
	s.EqualValues("offline", closedSession.Status.State)
	page := fixture.AwaitHistory(s.T(), finalEventID, func(page *store.HistoryPage) error {
		result, err := s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	s.Require().Len(page.Events, 1)
	s.Equal(finalEventID, page.Events[0].EventID)
	s.Equal(fixture.ScopedItemID("original", "final"), page.Events[0].ItemID)
	s.EqualValues(1, s.d.closes.Load())
}

func (s *RuntimeStopSuite) TestClosePublicationFailureDoesNotRepeatConfirmedClose() {
	s.meta.failClose.Store(true)
	var closed atomic.Bool
	s.d.onClose = func(context.Context) error {
		if closed.Swap(true) {
			return errors.New("confirmed native release was redispatched")
		}
		return nil
	}
	_, err := s.svc.CloseSession(context.Background(), s.ref)
	s.Require().ErrorContains(err, "session_close_failed")
	r, err := s.svc.GetSession(s.ref)
	s.Require().NoError(err)
	s.EqualValues("closing", r.Status.State)
	_, err = s.svc.CloseSession(context.Background(), s.ref)
	s.Require().NoError(err, "retry storage publication without repeating native release")
	s.EqualValues(1, s.d.closes.Load())
}

func (s *RuntimeStopSuite) TestStopRejectsRetiredSourceAfterRecovery() {
	s.assertStopRetainsOverflow(true)
}

func (s *RuntimeStopSuite) assertStopRetainsOverflow(recovered bool) {
	source := s.d.Source
	if recovered {
		_, err := s.svc.CloseSession(context.Background(), s.ref)
		s.Require().NoError(err)
		_, err = s.svc.ResumeSession(context.Background(), s.ref)
		s.Require().NoError(err)
	}
	state := events.Idle
	message, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "final", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "final", Content: []events.ContentBlock{events.Text("final complete fact")}}, source)
	s.Require().NoError(err)
	update, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ac", Namespace: "one", SessionName: "demo", SessionID: "original", Time: time.Now().UTC()}, events.StateUpdate{State: state}, source)
	s.Require().NoError(err)
	var once sync.Once
	release := func() { once.Do(func() { close(s.history.release) }) }
	defer release()
	s.d.onClose = func(ctx context.Context) error {
		if err := s.d.Pipe.Send(ctx, message); err != nil {
			return err
		}
		for range 129 {
			if err := s.d.Pipe.Send(ctx, update); err != nil {
				return err
			}
		}
		return nil
	}
	if recovered {
		_, err = s.svc.StopRuntime(s.T().Context(), "agent")
		s.Require().NoError(err)
		page, err := s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		s.Require().NoError(err)
		s.Empty(page.Events)
		return
	}
	s.history.blocked.Store(true)
	result := make(chan error, 1)
	go func() { _, err := s.svc.StopRuntime(s.T().Context(), "agent"); result <- err }()
	select {
	case <-s.history.entered:
	case <-time.After(3 * time.Second):
		s.FailNow("history gate")
	}
	s.Zero(s.d.stops.Load())
	release()
	s.Require().NoError(<-result)
	page := fixture.AwaitHistory(s.T(), message.EventID, func(page *store.HistoryPage) error {
		result, err := s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	s.Require().Len(page.Events, 1)
	s.Equal(message.EventID, page.Events[0].EventID)
	s.Equal(int32(1), s.d.stops.Load(), "confirmed Driver release must survive delivery settlement")
}

type stopMeta struct {
	metastore.MetaStore
	failClose  atomic.Bool
	pauseWrite atomic.Bool
	pauseRead  atomic.Bool
	entered    chan struct{}
	release    chan struct{}
}

func (m *stopMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == "offline" && m.failClose.CompareAndSwap(true, false) {
		return resource.Session{}, errors.New("injected close publication failure")
	}
	return m.MetaStore.UpdateSession(r)
}

func (m *stopMeta) UpdateRuntime(r resource.Runtime) (resource.Runtime, error) {
	if r.Status.State == "stopping" && r.Status.AppliedGeneration == 0 && m.pauseWrite.CompareAndSwap(true, false) {
		close(m.entered)
		<-m.release
	}
	return m.MetaStore.UpdateRuntime(r)
}

func (m *stopMeta) GetRuntime(name string) (resource.Runtime, error) {
	r, err := m.MetaStore.GetRuntime(name)
	if err == nil && m.pauseRead.CompareAndSwap(true, false) {
		close(m.entered)
		<-m.release
	}
	return r, err
}

func (s *RuntimeStopSuite) TestStopRetainsFactsConfirmedByConcurrentStart() {
	entered, startRelease := make(chan struct{}), make(chan struct{})
	var startOnce, metaOnce sync.Once
	releaseStart := func() { startOnce.Do(func() { close(startRelease) }) }
	defer releaseStart()
	releaseMeta := func() { metaOnce.Do(func() { close(s.meta.release) }) }
	defer releaseMeta()
	s.factory.onStart = func(context.Context) (agent.Capabilities, error) {
		close(entered)
		<-startRelease
		return agent.Capabilities{Trace: &agent.TraceCapabilities{Prompt: true}}, nil
	}
	_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "starting"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	s.Require().NoError(err)
	startDone, stopDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.svc.StartRuntime(context.Background(), "starting"); startDone <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		s.FailNow("start gate")
	}
	s.factory.drivers[1].failStop.Store(true)
	s.meta.pauseWrite.Store(true)
	go func() { _, err := s.svc.StopRuntime(context.Background(), "starting"); stopDone <- err }()
	select {
	case <-s.meta.entered:
	case <-time.After(time.Second):
		s.FailNow("stopping status gate")
	}
	releaseStart()
	s.Require().NoError(<-startDone)
	releaseMeta()
	s.Require().Error(<-stopDone)
	r, err := s.svc.GetRuntime("starting")
	s.Require().NoError(err)
	s.Equal("stopping", r.Status.State)
	s.Equal(uint64(1), r.Status.AppliedGeneration, "stale stopping snapshot must preserve newly confirmed start")
	s.Equal(&agent.Capabilities{Trace: &agent.TraceCapabilities{Prompt: true}}, r.Status.Capabilities)
}

func (s *RuntimeStopSuite) TestConcurrentStopReadingOldStateStillObservesCompletedRelease() {
	entered, driverRelease := make(chan struct{}), make(chan struct{})
	var driverOnce, metaOnce sync.Once
	unblockDriver := func() { driverOnce.Do(func() { close(driverRelease) }) }
	defer unblockDriver()
	unblockMeta := func() { metaOnce.Do(func() { close(s.meta.release) }) }
	defer unblockMeta()
	s.d.onStop = func(context.Context) error { close(entered); <-driverRelease; return nil }
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.svc.StopRuntime(context.Background(), "agent"); first <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		s.FailNow("driver gate")
	}
	s.meta.pauseRead.Store(true)
	go func() { _, err := s.svc.StopRuntime(context.Background(), "agent"); second <- err }()
	select {
	case <-s.meta.entered:
	case <-time.After(time.Second):
		s.FailNow("read gate")
	}
	unblockDriver()
	s.Require().NoError(<-first)
	unblockMeta()
	s.Require().NoError(<-second, "completed shared stop must not be rejected using stale stopping state")
}

func (s *RuntimeStopSuite) TestAbnormalFinalStreamCannotProveFactDrain() {
	s.unknown = true
	s.d.onClose = func(context.Context) error { s.d.Pipe.End(errors.New("final stream failed")); return nil }
	_, err := s.svc.StopRuntime(context.Background(), "agent")
	s.Require().Error(err)
	r, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal("stopping", r.Status.State)
	s.Require().ErrorIs(s.svc.DeleteRuntime("agent"), runtime.ErrFailedPrecondition)
	_, err = s.svc.StartRuntime(context.Background(), "agent")
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition)
}

func (s *RuntimeStopSuite) TestStopCommitsClosedFactsBeforeDriverRelease() {
	source := s.d.Source

	s.history.blocked.Store(true)
	var once sync.Once
	release := func() { once.Do(func() { close(s.history.release) }) }
	defer release()
	message, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "retired", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "retired", Content: []events.ContentBlock{events.Text("original complete fact")}}, source)
	s.Require().NoError(err)
	s.d.onClose = func(ctx context.Context) error { return s.d.Pipe.Send(ctx, message) }
	result := make(chan error, 1)
	go func() { _, err := s.svc.StopRuntime(s.T().Context(), "agent"); result <- err }()
	select {
	case <-s.history.entered:
	case <-time.After(time.Second):
		s.FailNow("old fact commit gate")
	}
	c, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = s.svc.StopRuntime(c, "agent")
	s.Require().Error(err)
	s.Equal(int32(0), s.d.stops.Load(), "retired accepted facts must commit before Driver release")
	release()
	s.Require().NoError(<-result)
	_, err = s.svc.StopRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	page := fixture.AwaitHistory(s.T(), message.EventID, func(page *store.HistoryPage) error {
		result, err := s.svc.ListHistoryEvents(s.ref, store.HistoryQuery{})
		*page = result
		return err
	})
	s.Require().Len(page.Events, 1)
	s.Equal(message.EventID, page.Events[0].EventID)
}

func (d *stopDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID != "" {
		return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
	}
	return d.WorkDriver.Open(ctx, address, request)
}
