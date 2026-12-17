package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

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
	_, archiveErr := svc.ArchiveSession(ref)
	require.NoError(t, archiveErr)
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
	current, readErr := svc.GetSession(ref)
	require.NoError(t, readErr)
	require.True(t, current.Spec.Archived)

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
