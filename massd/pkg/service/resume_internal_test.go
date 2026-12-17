package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zoumo/mass/internal/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type resumeHistoryGate struct {
	EventStore
	onRead func() error
}

func (h resumeHistoryGate) CommittedBounds(id, after string) (uint64, uint64, error) {
	if err := h.onRead(); err != nil {
		return 0, 0, err
	}
	return h.EventStore.CommittedBounds(id, after)
}

func TestResumeAdmissionTraceRecordsDecidingCheck(t *testing.T) {
	for _, check := range []string{"session_close_accepted", "initial_persistent_state", "active_lane", "final_persistent_state"} {
		t.Run(check, func(t *testing.T) {
			svc, _, ref := newResumeFixture(t)
			recorder := recordResumeSpans(t, svc)
			id := ref.SessionID
			key := addressKey(runtime.Address{Namespace: "one", SessionName: "pending"})
			run := svc.runs["agent"]
			setOpening := func() error {
				_, err := svc.sessionStatus(ref, func(session *resource.Session) { session.Status.State = "opening" })
				return err
			}
			switch check {
			case "session_close_accepted", "initial_persistent_state", "active_lane":
				svc.mu.Lock()
				run.lanes[id] = &lane{}
				run.pending[key] = &opening{}
				if check == "session_close_accepted" {
					svc.sessionOps[id] = &sessionOperation{users: 1, closing: true}
				}
				svc.mu.Unlock()
				t.Cleanup(func() {
					svc.mu.Lock()
					delete(svc.sessionOps, id)
					delete(run.lanes, id)
					delete(run.pending, key)
					svc.mu.Unlock()
				})
				if check != "active_lane" {
					require.NoError(t, setOpening())
				}
			case "final_persistent_state":
				svc.history = resumeHistoryGate{EventStore: svc.history, onRead: setOpening}
			}
			_, err := svc.ResumeSession(t.Context(), ref)
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, runtime.ResumeReasonOwnerConflict, public.Reason)
			assertResumeTraceAttribute(t, recorder, "resume.admission_rejection", check)
		})
	}
}

type resumeFaultDriver struct {
	runtime.Core
	resume func() error
}

type resumeFaultSession struct {
	runtime.Session
	resume func() error
}

func (d resumeFaultDriver) NewSession(address runtime.Address) runtime.Session {
	return resumeFaultSession{Session: d.Core.NewSession(address), resume: d.resume}
}

func (d resumeFaultSession) Open(context.Context, runtime.OpenRequest) (runtime.SessionInfo, error) {
	d.Events().(*events.EventPipe).End(nil)
	return runtime.SessionInfo{}, d.resume()
}

func TestResumeDeliveryFaultKeepsPendingProtection(t *testing.T) {
	svc, _, ref := newResumeFixture(t)
	recorder := recordResumeSpans(t, svc)
	address := runtime.Address{Namespace: "one", SessionName: "pending"}
	run := svc.runs["agent"]
	nativeResumes := 0
	svc.mu.Lock()
	run.core = resumeFaultDriver{Core: run.core, resume: func() error {
		nativeResumes++
		svc.mu.Lock()
		run.err = errors.New("synthetic unresolved stream delivery")
		svc.mu.Unlock()
		return errors.Join(&runtime.OperationError{Code: "native_rejected", Reason: "resume_native_rejected"}, runtime.ErrResourcesReleased)
	}}
	svc.mu.Unlock()
	t.Cleanup(func() {
		svc.mu.Lock()
		run.err = nil
		svc.mu.Unlock()
		require.NoError(t, svc.ReconcileOpening(context.Background(), "agent", address))
	})
	_, err := svc.ResumeSession(t.Context(), ref)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "outcome_unknown", public.Code)
	assertResumeTraceAttribute(t, recorder, "resume.pending_settlement", "delivery_unsettled")

	_, err = svc.ResumeSession(t.Context(), ref)
	require.ErrorAs(t, err, &public)
	require.Equal(t, runtime.ResumeReasonOwnerConflict, public.Reason)
	assertResumeTraceAttribute(t, recorder, "resume.admission_rejection", "pending_opening")
	require.Equal(t, 1, nativeResumes)
}

func TestFailedResumeSettlementLeavesAnotherOpeningRegistered(t *testing.T) {
	svc := &Service{}
	original, other := &opening{}, &opening{}
	key := addressKey(runtime.Address{Namespace: "one", SessionName: "pending"})
	run := &runBinding{pending: map[string]*opening{key: other}}
	require.Error(t, svc.settleFailedRestore(run, original, key))
	require.Same(t, other, run.pending[key])
}

func newResumeFixture(t *testing.T) (*Service, *pendingCloseDriver, resource.SessionRef) {
	t.Helper()
	svc, stores, driver, ref := newPendingCloseFixture(t)
	session, err := stores.Meta.GetSession(ref)
	require.NoError(t, err)
	session.Spec.Cwd = t.TempDir()
	_, err = stores.Meta.UpdateSession(session)
	require.NoError(t, err)
	return svc, driver, ref
}

func recordResumeSpans(t *testing.T, svc *Service) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracer.Shutdown(context.Background())) })
	svc.telemetry.tracer = tracer.Tracer("massd.service")
	return recorder
}

func assertResumeTraceAttribute(t *testing.T, recorder *tracetest.SpanRecorder, name, value string) {
	t.Helper()
	spans := recorder.Ended()
	require.NotEmpty(t, spans)
	span := spans[len(spans)-1]
	require.Equal(t, "mass.session.resume", span.Name())
	for _, attr := range span.Attributes() {
		if string(attr.Key) == name {
			require.Equal(t, value, attr.Value.AsString())
			return
		}
	}
	t.Fatalf("span is missing %s", name)
}

type plainResumeDriver struct {
	*pendingCloseDriver
	opens   atomic.Int32
	entered chan runtime.OpenRequest
	release chan struct{}
	failure error
}

func (d *plainResumeDriver) Open(ctx context.Context, _ runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	d.opens.Add(1)
	select {
	case d.entered <- request:
	default:
	}
	select {
	case <-ctx.Done():
		return runtime.SessionInfo{}, errors.Join(ctx.Err(), runtime.ErrResourcesReleased)
	case <-d.release:
	}
	if d.failure != nil {
		return runtime.SessionInfo{}, d.failure
	}
	return runtime.SessionInfo{SessionID: request.ResumeID, Source: events.NewSource()}, nil
}

func plainResumeFixture(t *testing.T) (*Service, context.Context, *plainResumeDriver, resource.Session, func()) {
	t.Helper()
	d := &plainResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		entered:            make(chan runtime.OpenRequest, 1), release: make(chan struct{}),
	}
	svc, ctx := newProcessService(t, d, nil)
	release := sync.OnceFunc(func() { close(d.release) })
	t.Cleanup(release)
	session := stopCloseSession(t, "original")
	session.Status = resource.SessionStatus{SessionID: "thread-original", State: "offline"}
	original, err := svc.meta.CreateSession(session)
	require.NoError(t, err)
	return svc, ctx, d, original, release
}

// The waiter's Done channel is consulted when it joins the in-flight attempt.
type resumeWaitContext struct {
	context.Context
	joined chan struct{}
	once   sync.Once
}

func withResumeWait(ctx context.Context, joined chan struct{}) context.Context {
	return &resumeWaitContext{Context: ctx, joined: joined}
}

func (c *resumeWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.joined) })
	return c.Context.Done()
}

func TestPlainResumeSharesOpeningAndCancellation(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "released failure"
		}
		t.Run(name, func(t *testing.T) {
			svc, ctx, d, original, release := plainResumeFixture(t)
			if fail {
				d.failure = errors.Join(errors.New("native refused"), runtime.ErrResourcesReleased)
			}
			ref := resource.SessionRef{SessionID: original.Status.SessionID}
			first := make(chan error, 1)
			go func() {
				_, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{SystemPrompt: new("first")})
				first <- err
			}()
			select {
			case req := <-d.entered:
				require.Equal(t, "first", req.Spec.SystemPrompt)
				require.Nil(t, req.InitialInput)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.EqualValues(t, "opening", current.Status.State)
			join := func(wait context.Context) <-chan error {
				joined := make(chan struct{})
				result := make(chan error, 1)
				go func(ctx context.Context) {
					_, err := svc.ResumeSession(ctx, resource.SessionRef{Namespace: "one", Name: "original"})
					result <- err
				}(withResumeWait(wait, joined))
				select {
				case <-joined:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				return result
			}
			waiting := join(ctx)
			abandoned, cancel := context.WithCancel(ctx)
			canceled := join(abandoned)
			cancel()
			select {
			case err := <-canceled:
				require.ErrorContains(t, err, "lifecycle_wait_abandoned")
			case <-time.After(time.Second):
				t.Fatal("canceled waiter blocked")
			}
			release()
			for _, result := range []<-chan error{first, waiting} {
				if fail {
					require.ErrorContains(t, <-result, "native refused")
				} else {
					require.NoError(t, <-result)
				}
			}
			require.EqualValues(t, 1, d.opens.Load())
			current, err = svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, original.Metadata.UID, current.Metadata.UID)
			require.Equal(t, original.Spec, current.Spec)
			if fail {
				require.EqualValues(t, "offline", current.Status.State)
			}
		})
	}
}
