package componentintegration_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

// Fault/timing fixture only. Native recovery evidence lives in vertical tests.
type recoveryDriver struct {
	runtime.Driver
	pipe         *events.EventPipe
	closeEntered chan context.Context
	closeRelease chan struct{}
	closeErr     error
	fastCloses   atomic.Int64
	source       events.Source
	slowSource   events.Source
	onResume     func() error
	resumeSource events.Source
	resumeID     string
	failedResume runtime.DriverSession
}

func (d *recoveryDriver) Events() (events.Stream, error) { return d.pipe, nil }
func (d *recoveryDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *recoveryDriver) OpenSession(_ context.Context, a runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	d.source = events.NewSource()
	if a.SessionName == "slow" {
		d.slowSource = d.source
	}
	effective := agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()}
	return runtime.DriverSession{SessionID: a.SessionName, EffectiveTools: effective, Source: d.source}, nil
}

func (d *recoveryDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, spec runtime.SessionSpec) (runtime.DriverSession, error) {
	if d.onResume != nil {
		if err := d.onResume(); err != nil {
			return d.failedResume, err
		}
	}
	source := d.resumeSource
	if source == (events.Source{}) {
		source = events.NewSource()
	}
	if d.resumeID != "" {
		id = d.resumeID
	}
	effective := agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()}
	return runtime.DriverSession{SessionID: id, EffectiveTools: effective, Source: source}, nil
}

func (*recoveryDriver) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateTextInput(input)
}

func (d *recoveryDriver) OpenSessionWithInput(context.Context, runtime.Address, runtime.SessionSpec, runtime.Input) (runtime.DriverSession, error) {
	return runtime.DriverSession{}, errors.New("unexpected initial input on create")
}

func (d *recoveryDriver) ResumeSessionWithInput(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, _ runtime.Input) (runtime.DriverSession, error) {
	return d.ResumeSession(ctx, id, address, spec)
}

func (d *recoveryDriver) CloseSession(ctx context.Context, id string) error {
	if id == "fast" {
		d.fastCloses.Add(1)
	}
	if d.closeErr != nil {
		return d.closeErr
	}
	if id == "slow" {
		d.closeEntered <- ctx
		select {
		case <-d.closeRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (*recoveryDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}
func (d *recoveryDriver) Stop(context.Context) error { d.pipe.End(nil); return nil }

type recoveryFactory struct{ d *recoveryDriver }

func (f recoveryFactory) Validate(runtime.Config) error                      { return nil }
func (f recoveryFactory) New(string, runtime.Config) (runtime.Driver, error) { return f.d, nil }

type recoveryHistory struct {
	service.EventStore
	read    func(string, store.HistoryQuery) (store.HistoryPage, error)
	blocked atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *recoveryHistory) ListHistory(id string, query store.HistoryQuery) (store.HistoryPage, error) {
	if h.read != nil {
		return h.read(id, query)
	}
	return h.EventStore.ListHistory(id, query)
}

func (h *recoveryHistory) Append(id string, records []events.SessionEvent) (*string, error) {
	if h.blocked.Load() {
		h.once.Do(func() { close(h.entered) })
		<-h.release
	}
	return h.EventStore.Append(id, records)
}

type recoveryMeta struct {
	metastore.MetaStore
	failPublication atomic.Bool
	failRestoration atomic.Bool
	failOffline     atomic.Bool
}

var errOfflineCommit = errors.New("injected offline status commit failure")

func (m *recoveryMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == "offline" && m.failOffline.CompareAndSwap(true, false) {
		return resource.Session{}, errOfflineCommit
	}
	if r.Status.State == events.Unknown && m.failRestoration.CompareAndSwap(true, false) {
		return resource.Session{}, errors.New("injected failure restoring original status")
	}
	if r.Status.State == events.Unknown && r.Status.AppliedGeneration != 0 && m.failPublication.CompareAndSwap(true, false) {
		return resource.Session{}, errors.New("injected resume status publication failure")
	}
	return m.MetaStore.UpdateSession(r)
}

type RecoverySuite struct {
	meta *recoveryMeta
	suite.Suite
	history *recoveryHistory
	svc     *service.Service
	d       *recoveryDriver
	release func()
}

func (s *RecoverySuite) SetupTest() {
	st, err := massdtest.OpenFileStores(s.T().TempDir(), false)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(st.Close()) })
	s.d = &recoveryDriver{pipe: events.NewEventPipe(32), closeEntered: make(chan context.Context, 16), closeRelease: make(chan struct{})}
	var once sync.Once
	s.release = func() { once.Do(func() { close(s.d.closeRelease) }) }
	s.meta = &recoveryMeta{MetaStore: st.Meta}
	s.history = &recoveryHistory{EventStore: st.Events, entered: make(chan struct{}), release: make(chan struct{})}
	s.svc = service.NewWithOptions(
		s.meta, s.history, runtime.NewRegistry(map[string]runtime.Factory{"fixture": recoveryFactory{s.d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	s.T().Cleanup(func() {
		s.release()
		select {
		case <-s.history.release:
		default:
			close(s.history.release)
		}
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Require().NoError(s.svc.Shutdown(c))
	})
	_, err = s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	s.Require().NoError(err)
	_, err = s.svc.StartRuntime(context.Background(), "agent")
	s.Require().NoError(err)
	for _, name := range []string{"slow", "fast"} {
		spec := runtime.SessionSpec{Cwd: "/remote"}
		if name == "fast" {
			spec.Tools = &runtime.ToolOptions{Elicitation: runtime.Bool(false)}
		}
		_, err = s.svc.CreateSession(context.Background(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: name}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: spec}})
		s.Require().NoError(err)
	}
}

func (s *RecoverySuite) TestEffectiveToolsProjectedAndCleared() {
	r, err := s.svc.GetSession(resource.SessionRef{SessionID: "fast"})
	s.Require().NoError(err)
	s.Require().NotNil(r.Status.EffectiveTools)
	s.False(r.Status.EffectiveTools.Elicitation)

	_, err = s.svc.CloseSession(context.Background(), resource.SessionRef{SessionID: "fast"})
	s.Require().NoError(err)
	r, err = s.svc.GetSession(resource.SessionRef{SessionID: "fast"})
	s.Require().NoError(err)
	s.Nil(r.Status.EffectiveTools)

	r, err = s.svc.ResumeSession(context.Background(), resource.SessionRef{SessionID: "fast"})
	s.Require().NoError(err)
	s.Require().NotNil(r.Status.EffectiveTools)
	s.False(r.Status.EffectiveTools.Elicitation)
}

func (s *RecoverySuite) TestSlowCloseDoesNotBlockAnotherSessionsLifecycle() {
	done := make(chan error, 1)
	go func() {
		_, err := s.svc.CloseSession(context.Background(), resource.SessionRef{SessionID: "slow"})
		done <- err
	}()
	select {
	case <-s.d.closeEntered:
	case <-time.After(time.Second):
		s.FailNow("close not dispatched")
	}
	fast := make(chan error, 1)
	go func() {
		_, err := s.svc.CloseSession(context.Background(), resource.SessionRef{SessionID: "fast"})
		if err == nil {
			_, err = s.svc.ResumeSession(context.Background(), resource.SessionRef{SessionID: "fast"})
		}
		fast <- err
	}()
	select {
	case err := <-fast:
		s.Require().NoError(err)
	case <-time.After(time.Second):
		s.Fail("unrelated Session lifecycle blocked")
	}
	r, err := s.svc.GetSession(resource.SessionRef{SessionID: "slow"})
	s.Require().NoError(err)
	s.Equal(events.SessionState("closing"), r.Status.State)
	s.release()
	s.Require().NoError(<-done)
}
func TestRecoverySuite(t *testing.T) { suite.Run(t, new(RecoverySuite)) }

func (s *RecoverySuite) TestResumeValidatesEveryHistoryPage() {
	capacity := &runtime.OperationError{Code: "resource_exhausted", Reason: "history_page_capacity"}
	for _, test := range []struct {
		name        string
		pageError   error
		fitsAtOne   bool
		corruptTail bool
	}{
		{name: "ordinary pages"},
		{name: "corrupt final page", corruptTail: true},
		{name: "page fits after shrinking", pageError: capacity, fitsAtOne: true},
		{name: "corrupt final page after shrinking", pageError: capacity, fitsAtOne: true, corruptTail: true},
		{name: "single event still exceeds capacity", pageError: capacity},
		{name: "other capacity error", pageError: &runtime.OperationError{Code: "resource_exhausted", Reason: "other"}},
		{name: "other error code", pageError: &runtime.OperationError{Code: "unavailable", Reason: "history_page_capacity"}},
	} {
		s.Run(test.name, func() {
			ctx := s.T().Context()
			id := uuid.NewString()
			ref := resource.SessionRef{SessionID: id}
			original, err := s.meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: id},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
				Status:   resource.SessionStatus{SessionID: id, State: "offline"},
			})
			s.Require().NoError(err)
			first, middle, tail := s.historyFact(id, "first"), s.historyFact(id, "middle"), s.historyFact(id, "tail")
			firstRead, tailRead, resumed := false, false, false
			var limits []int
			s.T().Cleanup(func() { s.history.read, s.d.onResume = nil, nil })
			s.history.read = func(sessionID string, query store.HistoryQuery) (store.HistoryPage, error) {
				s.Require().Equal(id, sessionID)
				switch query.After {
				case "":
					s.Require().False(firstRead, "restarted from the beginning")
					firstRead = true
					return store.HistoryPage{Events: []events.SessionEvent{first}, Next: "middle"}, nil
				case "middle":
					if len(limits) > 0 {
						s.Require().Positive(query.Limit)
						s.Require().Less(query.Limit, limits[len(limits)-1])
					}
					limits = append(limits, query.Limit)
					if test.pageError != nil && (!test.fitsAtOne || query.Limit != 1) {
						return store.HistoryPage{}, test.pageError
					}
					return store.HistoryPage{Events: []events.SessionEvent{middle}, Next: "tail"}, nil
				case "tail":
					tailRead = true
					if test.corruptTail {
						tail.SessionID = "different"
					}
					return store.HistoryPage{Events: []events.SessionEvent{tail}}, nil
				default:
					s.T().Fatalf("unexpected cursor %q", query.After)
					return store.HistoryPage{}, nil
				}
			}
			s.d.onResume = func() error { resumed = true; return nil }
			got, err := s.svc.ResumeSession(ctx, ref)
			if test.pageError == nil || test.fitsAtOne {
				s.Require().True(tailRead)
				s.Equal(!test.corruptTail, resumed)
				if test.corruptTail {
					s.Require().EqualError(err, "invalid committed history identity")
				} else {
					s.Require().NoError(err)
					s.Equal(original.Metadata.UID, got.Metadata.UID)
				}
				return
			}
			s.Require().ErrorIs(err, test.pageError)
			s.False(resumed)
			s.False(tailRead)
			s.Require().NotEmpty(limits)
			if errors.Is(test.pageError, capacity) {
				s.Equal(1, limits[len(limits)-1])
			} else {
				s.Len(limits, 1)
			}
		})
	}
}

func (s *RecoverySuite) TestResumeLargeCommittedHistory() {
	ctx := s.T().Context()
	ref := resource.SessionRef{SessionID: "fast"}
	offline, err := s.svc.CloseSession(ctx, ref)
	s.Require().NoError(err)
	payload := strings.Repeat("x", 512<<10)
	batch := make([]events.SessionEvent, 65)
	for index := range batch {
		batch[index] = s.historyFact(ref.SessionID, payload)
	}
	_, err = s.history.Append(ref.SessionID, batch)
	s.Require().NoError(err)

	_, err = s.svc.ListHistoryEvents(ref, store.HistoryQuery{})
	var failure *runtime.OperationError
	s.Require().ErrorAs(err, &failure)
	s.Equal("resource_exhausted", failure.Code)
	s.Equal("history_page_capacity", failure.Reason)
	page, err := s.svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: 10})
	s.Require().NoError(err)
	s.Len(page.Events, 10)
	s.NotEmpty(page.Next)

	resumed, err := s.svc.ResumeSession(ctx, ref)
	s.Require().NoError(err)
	s.Equal(offline.Metadata.UID, resumed.Metadata.UID)
	s.NotEqual(offline.Status.State, resumed.Status.State)
}

func (s *RecoverySuite) historyFact(id, text string) events.SessionEvent {
	s.T().Helper()
	itemID := uuid.NewString()
	fact, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), SessionID: id, Namespace: "one", SessionName: id, ItemID: itemID, Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: itemID, Content: []events.ContentBlock{events.Text(text)}}, events.NewSource())
	s.Require().NoError(err)
	return fact
}

func (s *RecoverySuite) TestCloseCallerCancellationOnlyEndsWait() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.svc.CloseSession(ctx, resource.SessionRef{SessionID: "slow"}); done <- err }()
	var owner context.Context
	select {
	case owner = <-s.d.closeEntered:
	case <-time.After(time.Second):
		s.FailNow("close not dispatched")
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
	s.Require().NoError(owner.Err(), "original release must outlive HTTP/caller cancellation")
	r, err := s.svc.GetSession(resource.SessionRef{SessionID: "slow"})
	s.Require().NoError(err)
	s.Equal(events.SessionState("closing"), r.Status.State)
	s.release()
	s.Eventually(func() bool {
		r, err := s.svc.GetSession(resource.SessionRef{SessionID: "slow"})
		return err == nil && r.Status.State == "offline"
	}, time.Second, time.Millisecond)
}

func (s *RecoverySuite) TestResumePublishesOpeningAndRestoresReleasedFailure() {
	ref := resource.SessionRef{SessionID: "fast"}
	original, err := s.svc.CloseSession(context.Background(), ref)
	s.Require().NoError(err)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.d.onResume = func() error {
		close(entered)
		<-release
		return errors.Join(runtime.ErrResourcesReleased, errors.New("invalid private evidence"))
	}
	done := make(chan error, 1)
	go func() { _, err := s.svc.ResumeSession(context.Background(), ref); done <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		s.FailNow("resume not dispatched")
	}
	r, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(events.SessionState("opening"), r.Status.State)
	unblock()
	s.Require().Error(<-done)
	r, err = s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(original.Status, r.Status)
	s.Equal(original.Metadata.UID, r.Metadata.UID)
}

func (s *RecoverySuite) TestRecoveryMissingRequiresConfirmedOwnerRelease() {
	ctx := s.T().Context()
	detached, err := s.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "detached"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		Status:   resource.SessionStatus{SessionID: "detached", State: events.Unknown},
	})
	s.Require().NoError(err)
	s.d.onResume = func() error {
		return errors.Join(runtime.ErrRecoveryMaterialMissing, runtime.ErrResourcesReleased)
	}
	for _, test := range []struct {
		id, closeReason, failureReason string
	}{
		{id: detached.Status.SessionID},
		{id: "fast", closeReason: resource.SessionReasonOwnerReleased, failureReason: resource.SessionReasonRecoveryMissing},
	} {
		s.Run(test.id, func() {
			ref := resource.SessionRef{SessionID: test.id}
			released, err := s.svc.CloseSession(ctx, ref)
			s.Require().NoError(err)
			s.Equal(events.SessionState("offline"), released.Status.State)
			s.Equal(test.closeReason, released.Status.Reason)
			_, err = s.svc.ResumeSession(ctx, ref)
			s.Require().Error(err)
			if test.failureReason != "" {
				var public *runtime.OperationError
				s.Require().ErrorAs(err, &public)
				s.Equal("conflict", public.Code)
				s.Equal(test.failureReason, public.Reason)
			}
			current, err := s.svc.GetSession(ref)
			s.Require().NoError(err)
			s.Equal(released.Metadata.UID, current.Metadata.UID)
			s.Equal(events.SessionState("offline"), current.Status.State)
			s.Equal(test.failureReason, current.Status.Reason)
		})
	}
}

func (s *RecoverySuite) TestResumeOutcomeEvidence() {
	missing := errors.Join(runtime.ErrRecoveryMaterialMissing, runtime.ErrResourcesReleased)
	for _, tc := range []struct {
		name, code, reason             string
		result                         error
		input, native, cleanup, status bool
	}{
		{name: "missing", code: "conflict", reason: runtime.ResumeReasonRecoveryMaterialMissing, result: missing},
		{name: "capacity", code: "conflict", reason: runtime.ResumeReasonCapacity, result: errors.Join(runtime.ErrResumeCapacity, runtime.ErrResourcesReleased)},
		{name: "runtime temporarily unavailable", code: "conflict", reason: runtime.ResumeReasonRuntimeUnavailable, result: errors.Join(runtime.ErrResumeUnavailable, runtime.ErrResourcesReleased)},
		{name: "permission", code: "conflict", reason: "native_open_failed", result: errors.Join(os.ErrPermission, runtime.ErrResourcesReleased)},
		{name: "IO", code: "conflict", reason: "native_open_failed", result: errors.Join(io.ErrUnexpectedEOF, runtime.ErrResourcesReleased)},
		{name: "material text without evidence", code: "conflict", reason: "native_open_failed", result: errors.Join(errors.New(runtime.ResumeReasonRecoveryMaterialMissing), runtime.ErrResourcesReleased)},
		{name: "reserved provider reason without evidence", code: "conflict", reason: "native_open_failed", result: errors.Join(&runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonRecoveryMaterialMissing}, runtime.ErrResourcesReleased)},
		{name: "missing with unsettled status", code: "outcome_unknown", reason: "operation_unconfirmed", result: missing, status: true},
		{name: "missing with unsettled cleanup", code: "outcome_unknown", reason: "operation_unconfirmed", result: missing, native: true, cleanup: true},
		{name: "possible input even after cleanup", code: "outcome_unknown", reason: "operation_unconfirmed", result: missing, input: true, native: true},
		{name: "unknown input without a handle", code: "outcome_unknown", reason: "resume_input_unverified", result: errors.Join(&runtime.OperationError{Code: "outcome_unknown", Reason: "resume_input_unverified"}, missing), input: true},
		{name: "capacity after native dispatch", code: "conflict", reason: "native_open_failed", result: runtime.ErrResumeCapacity, native: true},
	} {
		s.Run(tc.name, func() {
			ctx := s.T().Context()
			name := "detached-" + uuid.NewString()
			ref := resource.SessionRef{SessionID: name}
			original, err := s.meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: name},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
				Status:   resource.SessionStatus{SessionID: name, State: events.Unknown},
			})
			s.Require().NoError(err)
			s.d.onResume = func() error { return tc.result }
			if tc.native {
				s.d.failedResume = runtime.DriverSession{SessionID: name, Source: events.NewSource()}
			}
			if tc.cleanup {
				s.d.closeErr = errors.New("cleanup unconfirmed")
			}
			s.meta.failRestoration.Store(tc.status)
			var options resource.SessionResume
			if tc.input {
				options.InitialInput = &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}
			}
			result, err := s.svc.ResumeSessionWithOptions(ctx, ref, options)
			s.d.closeErr = nil
			s.d.failedResume = runtime.DriverSession{}
			s.Require().Error(err)
			public := transport.PublicError(err)
			s.Equal(tc.code, public.Code)
			s.Equal(tc.reason, public.Reason)
			s.Nil(result.InitialInputReceipt)
			current, err := s.svc.GetSession(ref)
			s.Require().NoError(err)
			s.Equal(original.Metadata.UID, current.Metadata.UID)
			s.Empty(current.Status.Reason)
			if tc.status {
				s.EqualValues("opening", current.Status.State)
			} else {
				s.Equal(events.Unknown, current.Status.State)
			}
			if tc.status {
				s.Require().NoError(s.svc.ReconcileOpening(ctx, "agent", runtime.Address{Namespace: "one", SessionName: name}))
			}
			if tc.cleanup {
				_, err := s.svc.ResumeSession(ctx, ref)
				s.Require().Error(err)
				s.Equal(runtime.ResumeReasonOwnerConflict, transport.PublicError(err).Reason)
				_, err = s.svc.CloseSession(ctx, ref)
				s.Require().NoError(err)
			}
		})
	}
}

func (s *RecoverySuite) TestUnknownCloseRetainsOwnershipAndPreventsRestore() {
	ref := resource.SessionRef{SessionID: "fast"}
	s.d.closeErr = errors.New("release unconfirmed")
	_, err := s.svc.CloseSession(context.Background(), ref)
	s.Require().Error(err)
	r, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(events.SessionState("closing"), r.Status.State)
	s.NotZero(r.Status.AppliedGeneration)
	_, err = s.svc.ResumeSession(context.Background(), ref)
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition)
	s.Equal(runtime.ResumeReasonOwnerConflict, transport.PublicError(err).Reason)
	s.d.closeErr = nil
	r, err = s.svc.CloseSession(context.Background(), ref)
	s.Require().NoError(err)
	s.Equal(events.SessionState("offline"), r.Status.State)
	r, err = s.svc.ResumeSession(context.Background(), ref)
	s.Require().NoError(err)
	s.Equal("fast", r.Status.SessionID)
}

func (s *RecoverySuite) TestLateReleasedEventDoesNotPoisonRuntime() {
	old := s.d.source
	fast := resource.SessionRef{SessionID: "fast"}
	_, err := s.svc.CloseSession(context.Background(), fast)
	s.Require().NoError(err)
	sub, err := s.svc.SubscribeEvents(resource.SessionRef{SessionID: "slow"})
	s.Require().NoError(err)
	defer sub.Close()
	state := events.Running
	makeEvent := func(name string, source events.Source) events.SessionEvent {
		e, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: name, SessionID: name, Time: time.Now().UTC()}, events.StateUpdate{State: &state}, source)
		s.Require().NoError(err)
		return e
	}
	s.Require().NoError(s.d.pipe.Send(context.Background(), makeEvent("fast", old)))
	s.Require().NoError(s.d.pipe.Send(context.Background(), makeEvent("slow", s.d.slowSource)))
	c, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = nextSubscription(sub, c)
	s.Require().NoError(err, "old released source must not stop shared delivery")
	r, err := s.svc.GetSession(fast)
	s.Require().NoError(err)
	s.Equal(events.SessionState("offline"), r.Status.State)
	_, err = s.svc.ResumeSession(context.Background(), fast)
	s.Require().NoError(err)
}

func (s *RecoverySuite) TestResumePublicationFailureSettlesWithoutReplacingIdentity() {
	ref := resource.SessionRef{SessionID: "fast"}
	original, err := s.svc.CloseSession(context.Background(), ref)
	s.Require().NoError(err)
	s.meta.failPublication.Store(true)
	_, err = s.svc.ResumeSession(context.Background(), ref)
	s.Require().Error(err)
	_, err = s.svc.ResumeSession(context.Background(), ref)
	s.Require().ErrorIs(err, runtime.ErrFailedPrecondition)
	s.Require().NoError(s.svc.ReconcileOpening(context.Background(), "agent", runtime.Address{Namespace: "one", SessionName: "fast"}))
	saved, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(original.Status, saved.Status)
	s.Equal(original.Spec, saved.Spec)
	s.Equal(original.Metadata.UID, saved.Metadata.UID)
	_, err = s.svc.ResumeSession(context.Background(), ref)
	s.Require().NoError(err)
}

func (s *RecoverySuite) TestReconcileOpeningRetriesOfflineCommitWithoutClosingAgain() {
	ctx := context.Background()
	ref := resource.SessionRef{SessionID: "fast"}
	address := runtime.Address{Namespace: "one", SessionName: "fast"}
	original, err := s.svc.CloseSession(ctx, ref)
	s.Require().NoError(err)
	s.meta.failPublication.Store(true)
	s.d.closeErr = errors.New("resume cleanup release unconfirmed")
	_, err = s.svc.ResumeSession(ctx, ref)
	s.Require().Error(err)
	s.d.closeErr = nil
	previousCloses := s.d.fastCloses.Load()

	s.meta.failOffline.Store(true)
	s.Require().ErrorIs(s.svc.ReconcileOpening(ctx, "agent", address), errOfflineCommit)
	s.Require().Equal(previousCloses+1, s.d.fastCloses.Load())
	unsettled, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(events.SessionState("closing"), unsettled.Status.State)

	s.Require().NoError(s.svc.ReconcileOpening(ctx, "agent", address))
	s.Equal(previousCloses+1, s.d.fastCloses.Load(), "retry must not repeat a confirmed Driver close")
	saved, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(original.Status, saved.Status)
	s.Equal(original.Metadata.UID, saved.Metadata.UID)
}

func (s *RecoverySuite) TestSameSessionCloseAndResumeHaveOneController() {
	ref := resource.SessionRef{SessionID: "slow"}
	closed := make(chan error, 1)
	restored := make(chan error, 1)
	go func() { _, err := s.svc.CloseSession(context.Background(), ref); closed <- err }()
	select {
	case <-s.d.closeEntered:
	case <-time.After(time.Second):
		s.FailNow("close not dispatched")
	}
	go func() { _, err := s.svc.ResumeSession(context.Background(), ref); restored <- err }()
	select {
	case err := <-restored:
		s.Fail("restore escaped original close", "%v", err)
		return
	case <-time.After(50 * time.Millisecond):
	}
	s.release()
	s.Require().NoError(<-closed)
	s.Require().ErrorIs(<-restored, runtime.ErrFailedPrecondition)
	_, err := s.svc.ResumeSession(context.Background(), ref)
	s.Require().NoError(err)
	r, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal("slow", r.Status.SessionID)
	s.NotZero(r.Status.AppliedGeneration)
}

func (s *RecoverySuite) TestLateOriginalFactsKeepIdentityWithoutGrantingRunControl() {
	ref := resource.SessionRef{SessionID: "fast"}
	old := s.d.source
	sub, err := s.svc.SubscribeEvents(ref)
	s.Require().NoError(err)
	defer sub.Close()
	_, err = s.svc.CloseSession(context.Background(), ref)
	s.Require().NoError(err)
	current, err := s.svc.ResumeSession(context.Background(), ref)
	s.Require().NoError(err)
	state := events.Running
	message, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "fast", SessionID: "fast", ItemID: "late-original", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "late-original", Content: []events.ContentBlock{events.Text("original fact")}}, old)
	s.Require().NoError(err)
	update, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ac", Namespace: "one", SessionName: "fast", SessionID: "fast", Time: time.Now().UTC()}, events.StateUpdate{State: &state}, old)
	s.Require().NoError(err)
	s.Require().NoError(s.d.pipe.Send(context.Background(), message))
	s.Require().NoError(s.d.pipe.Send(context.Background(), update))
	c, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	delivered, err := nextSubscription(sub, c)
	s.Require().NoError(err)
	s.Equal(message.EventBase, delivered.EventBase)
	s.Equal(message.Payload(), delivered.Payload())
	s.Equal(events.Source{}, delivered.Source())
	_, err = nextSubscription(sub, c)
	s.Require().NoError(err)
	saved, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	// Observations are Session-scoped and may lag across resume. They cannot
	// replace the synchronous lifecycle identity or its applied configuration.
	s.Equal(current.Status.SessionID, saved.Status.SessionID)
	s.Equal(current.Status.AppliedGeneration, saved.Status.AppliedGeneration)
	s.Equal(current.Status.RuntimeGeneration, saved.Status.RuntimeGeneration)
	s.Equal(current.Status.Capabilities, saved.Status.Capabilities)
	page, err := s.svc.ListHistoryEvents(ref, store.HistoryQuery{})
	s.Require().NoError(err)
	s.Require().Len(page.Events, 1)
	s.Equal(message.EventID, page.Events[0].EventID)
	s.Equal("fast", page.Events[0].SessionID)
}

func (s *RecoverySuite) TestRestoreBacklogDoesNotBlockAnotherSession() {
	ref := resource.SessionRef{SessionID: "fast"}
	old := s.d.source
	_, err := s.svc.CloseSession(context.Background(), ref)
	s.Require().NoError(err)
	s.history.blocked.Store(true)
	message, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "fast", SessionID: "fast", ItemID: "backlog", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "backlog", Content: []events.ContentBlock{events.Text("old complete fact")}}, old)
	s.Require().NoError(err)
	s.Require().NoError(s.d.pipe.Send(context.Background(), message))
	select {
	case <-s.history.entered:
	case <-time.After(time.Second):
		s.FailNow("history did not block")
	}
	state := events.Running
	update := func(source events.Source) events.SessionEvent {
		e, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ac", Namespace: "one", SessionName: "fast", SessionID: "fast", Time: time.Now().UTC()}, events.StateUpdate{State: &state}, source)
		s.Require().NoError(err)
		return e
	}
	for range 100 {
		s.Require().NoError(s.d.pipe.Send(context.Background(), update(old)))
	}
	s.d.resumeSource = events.NewSource()
	early := update(s.d.resumeSource)
	entered := make(chan struct{})
	s.d.onResume = func() error {
		for range 60 {
			if err := s.d.pipe.Send(context.Background(), early); err != nil {
				return err
			}
		}
		close(entered)
		return nil
	}
	resumed := make(chan error, 1)
	go func() { _, err := s.svc.ResumeSession(context.Background(), ref); resumed <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		s.FailNow("resume notifications not delivered")
	}
	s.release()
	unrelated := make(chan error, 1)
	go func() {
		_, err := s.svc.CloseSession(context.Background(), resource.SessionRef{SessionID: "slow"})
		unrelated <- err
	}()
	select {
	case err := <-unrelated:
		s.Require().NoError(err)
	case <-time.After(time.Second):
		s.FailNow("backlog handoff held global Service ownership")
	}
	close(s.history.release)
	select {
	case err := <-resumed:
		s.Require().NoError(err)
	case <-time.After(time.Second):
		s.FailNow("restore did not finish after backlog release")
	}
}

func (s *RecoverySuite) assertFailedRestoreKeepsOldFact(mode string) {
	ref := resource.SessionRef{SessionID: "fast"}
	old := s.d.source
	original, err := s.svc.CloseSession(context.Background(), ref)
	s.Require().NoError(err)
	// A slow-Session subscriber supplies an ordered shared-stream barrier.
	barrier, err := s.svc.SubscribeEvents(resource.SessionRef{SessionID: "slow"})
	s.Require().NoError(err)
	defer barrier.Close()
	message, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "fast", SessionID: "fast", ItemID: "late-original", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "late-original", Content: []events.ContentBlock{events.Text("original accepted fact")}}, old)
	s.Require().NoError(err)
	state := events.Running
	update, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ac", Namespace: "one", SessionName: "slow", SessionID: "slow", Time: time.Now().UTC()}, events.StateUpdate{State: &state}, s.d.slowSource)
	s.Require().NoError(err)
	if mode != "released" {
		s.d.resumeID = "replacement"
		s.d.resumeSource = events.NewSource()
	}
	if mode == "cleanup" {
		s.d.closeErr = errors.New("replacement release unknown")
	}
	s.d.onResume = func() error {
		if err := s.d.pipe.Send(context.Background(), message); err != nil {
			return err
		}
		if err := s.d.pipe.Send(context.Background(), update); err != nil {
			return err
		}
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := nextSubscription(barrier, c); err != nil {
			return err
		}
		if mode == "released" {
			return errors.Join(runtime.ErrResourcesReleased, errors.New("private restore rejected"))
		}
		return nil
	}
	_, err = s.svc.ResumeSession(context.Background(), ref)
	s.Require().Error(err)
	if mode == "cleanup" {
		s.d.closeErr = nil
		s.Require().NoError(s.svc.ReconcileOpening(context.Background(), "agent", runtime.Address{Namespace: "one", SessionName: "fast"}))
	}
	s.Eventually(func() bool {
		page, err := s.svc.ListHistoryEvents(ref, store.HistoryQuery{})
		return err == nil && len(page.Events) == 1 && page.Events[0].EventID == message.EventID
	}, time.Second, time.Millisecond, "rejected restore must not discard original complete fact")
	saved, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(original.Status, saved.Status)
}

func (s *RecoverySuite) TestResourceFreeRestoreFailureKeepsOldFact() {
	s.assertFailedRestoreKeepsOldFact("released")
}

func (s *RecoverySuite) TestReplacementRestoreFailureKeepsOldFact() {
	s.assertFailedRestoreKeepsOldFact("replacement")
}

func (s *RecoverySuite) TestReplacementCleanupSettlementKeepsOldFact() {
	s.assertFailedRestoreKeepsOldFact("cleanup")
}
