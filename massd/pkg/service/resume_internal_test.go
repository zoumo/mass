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
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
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
	return runtime.SessionInfo{}, d.resume()
}

func TestResumeDeliveryFaultKeepsPendingProtection(t *testing.T) {
	svc, driver, ref := newResumeFixture(t)
	_, archiveErr := svc.ArchiveSession(ref)
	require.NoError(t, archiveErr)
	recorder := recordResumeSpans(t, svc)
	address := runtime.Address{Namespace: "one", SessionName: "pending"}
	run := svc.runs["agent"]
	nativeResumes := 0
	svc.mu.Lock()
	run.core = resumeFaultDriver{Core: run.core, resume: func() error {
		driver.pipe.Session(address.Namespace, address.SessionName).End(nil)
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

type plainResumeDriver struct {
	submit func(runtime.Input) (runtime.InputReceipt, error)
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
	session.Status = resource.SessionStatus{SessionID: serviceTestSessionID("thread-original"), NativeID: "thread-original", State: "offline"}
	session.Recovery = serviceTestRecovery(t, svc)
	original, err := svc.meta.CreateSession(session)
	require.NoError(t, err)
	return svc, ctx, d, original, release
}

func TestResumeAdmissionCapacityRejectsBeforeNativeOpen(t *testing.T) {
	svc, ctx, driver, original, release := plainResumeFixture(t)
	release()
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	slots := svc.resumeSlots
	require.Positive(t, cap(slots))
	for range cap(slots) {
		slots <- struct{}{}
	}
	_, err := svc.ResumeSession(ctx, ref)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.Equal(t, "conflict", public.Code)
	require.Equal(t, runtime.ResumeReasonCapacity, public.Reason)
	require.Zero(t, driver.opens.Load())
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, original, current)

	<-slots
	resumed, err := svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, original.Status.SessionID, resumed.Status.SessionID)
	require.Equal(t, original.Metadata.UID, resumed.Metadata.UID)
	require.EqualValues(t, 1, driver.opens.Load())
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
				select {
				case err := <-result:
					if fail {
						require.ErrorContains(t, err, "native refused")
					} else {
						require.NoError(t, err)
					}
				case <-time.After(time.Second):
					t.Fatal("resume waiter never released")
				}
			}
			require.EqualValues(t, 1, d.opens.Load(), "duplicate native open")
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

func (*plainResumeDriver) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateTextInput(input)
}

func (d *plainResumeDriver) SendPrompt(_ context.Context, _ string, input runtime.Input) (runtime.InputReceipt, error) {
	return d.submit(input)
}

func TestResumeInputsShareOnlyOpening(t *testing.T) {
	svc, ctx, d, original, release := plainResumeFixture(t)
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	var calls atomic.Int32
	d.submit = func(input runtime.Input) (runtime.InputReceipt, error) {
		calls.Add(1)
		text := input.Content[0].Text.Text
		if text == "refused" {
			return runtime.InputReceipt{Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}}, nil
		}
		return runtime.InputReceipt{Submission: text, Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
	}
	_, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{}})
	require.Error(t, err)
	require.Zero(t, d.opens.Load())
	type outcome struct {
		value resource.SessionResumed
		err   error
	}
	start := func(ctx context.Context, text string) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			value, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text(text)}}})
			done <- outcome{value, err}
		}()
		return done
	}
	first := start(ctx, "refused")
	select {
	case req := <-d.entered:
		require.Nil(t, req.InitialInput)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{CredentialRotation: &resource.CredentialRotation{}})
	var conflict *runtime.OperationError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, runtime.ResumeReasonOwnerConflict, conflict.Reason)
	joined := make(chan struct{})
	second := start(withResumeWait(ctx, joined), "accepted")
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	release()
	a, b := <-first, <-second
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.Equal(t, original.Metadata.UID, a.value.Metadata.UID)
	require.Equal(t, original.Metadata.UID, b.value.Metadata.UID)
	require.NotNil(t, a.value.InitialInputError)
	require.Equal(t, "input_not_applied", a.value.InitialInputError.Reason)
	require.Equal(t, runtime.Bool(false), a.value.InitialInputReceipt.Acceptance.NativeAccepted)
	require.Nil(t, b.value.InitialInputError)
	require.Equal(t, "accepted", b.value.InitialInputReceipt.Submission)
	plain, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{})
	require.NoError(t, err)
	require.Nil(t, plain.InitialInputReceipt)
	require.Nil(t, plain.InitialInputError)
	require.EqualValues(t, 1, d.opens.Load())
	require.EqualValues(t, 2, calls.Load(), "replayed resume input")
}

func TestResumeInputUnknownAllowsIndependentPrompt(t *testing.T) {
	svc, ctx, d, original, release := plainResumeFixture(t)
	release()
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	var calls atomic.Int32
	d.submit = func(input runtime.Input) (runtime.InputReceipt, error) {
		receipt := runtime.InputReceipt{
			Submission: input.Content[0].Text.Text,
			Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)},
		}
		if calls.Add(1) == 1 {
			return receipt, &runtime.OperationError{Code: "outcome_unknown", Reason: "native_timeout"}
		}
		receipt.Result = agent.InputApplied
		return receipt, nil
	}
	initial := runtime.Input{Content: []events.ContentBlock{events.Text("A")}}
	resumed, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &initial})
	require.NoError(t, err)
	require.Equal(t, ref.SessionID, resumed.Status.SessionID)
	require.NotNil(t, resumed.InitialInputError)
	require.Equal(t, "outcome_unknown", resumed.InitialInputError.Code)
	require.NotNil(t, resumed.InitialInputReceipt)
	require.Equal(t, runtime.Bool(true), resumed.InitialInputReceipt.Acceptance.Sent)
	require.Nil(t, resumed.InitialInputReceipt.Acceptance.NativeAccepted)

	next, err := svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("B")}})
	require.NoError(t, err)
	require.Equal(t, "B", next.Submission)
	require.Equal(t, "A", resumed.InitialInputReceipt.Submission)
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 1, d.opens.Load())
}

func TestResumeInputLateReplyAndReplacement(t *testing.T) {
	svc, ctx, d, original, release := plainResumeFixture(t)
	release()
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	started, answer := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(finish)
	var calls atomic.Int32
	d.submit = func(input runtime.Input) (runtime.InputReceipt, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-answer
		}
		return runtime.InputReceipt{Result: agent.InputApplied, Submission: "late"}, nil
	}
	caller, cancel := context.WithCancel(ctx)
	defer cancel()
	input := runtime.Input{Content: []events.ContentBlock{events.Text("once")}}
	done := make(chan resource.SessionResumed, 1)
	go func() {
		result, err := svc.ResumeSessionWithOptions(caller, ref, resource.SessionResume{InitialInput: &input})
		if err != nil {
			t.Errorf("resume: %v", err)
		}
		done <- result
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	result := <-done
	require.Equal(t, ref.SessionID, result.Status.SessionID)
	require.Nil(t, result.InitialInputReceipt)
	require.NotNil(t, result.InitialInputError)
	require.Equal(t, "outcome_unknown", result.InitialInputError.Code)
	svc.mu.Lock()
	old := svc.runs[original.Spec.RuntimeRef].lanes[ref.SessionID]
	svc.mu.Unlock()
	_, err := svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	finish()
	_, err = svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	_, err = svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	stale := svc.submitResumeInput(ctx, resource.SessionResumed{Session: result.Session}, old, input)
	require.NotNil(t, stale.InitialInputError)
	require.Equal(t, runtime.Bool(false), stale.InitialInputReceipt.Acceptance.Sent)
	require.EqualValues(t, 1, calls.Load())
	require.Nil(t, result.InitialInputReceipt)
}

func TestResumeInputOnConfirmedLaneWithUnknownObservation(t *testing.T) {
	svc, ctx, d, original, release := plainResumeFixture(t)
	release()
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	var calls atomic.Int32
	d.submit = func(runtime.Input) (runtime.InputReceipt, error) {
		calls.Add(1)
		return runtime.InputReceipt{Submission: "original", Result: agent.InputApplied}, nil
	}
	result, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{})
	require.NoError(t, err)
	// Reproduce the first state observation racing the post-commit dispatch.
	svc.mu.Lock()
	confirmed := svc.runs[original.Spec.RuntimeRef].lanes[ref.SessionID]
	confirmed.stateObserved = true
	confirmed.observedState = events.Unknown
	svc.mu.Unlock()
	input := runtime.Input{Content: []events.ContentBlock{events.Text("once")}}
	result = svc.submitResumeInput(ctx, result, confirmed, input)
	require.Nil(t, result.InputError())
	_, err = svc.SendPrompt(ctx, ref, input)
	require.ErrorContains(t, err, "explicitly resume")
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &input})
	require.Error(t, err)
	require.EqualValues(t, 1, calls.Load())
}

func TestPlainResumeWhileProjectionBlocked(t *testing.T) {
	svc, ctx, d, original, release := plainResumeFixture(t)
	release()
	var inputs atomic.Int32
	d.submit = func(runtime.Input) (runtime.InputReceipt, error) {
		inputs.Add(1)
		return runtime.InputReceipt{}, nil
	}
	id := resource.SessionRef{SessionID: original.Status.SessionID}
	name := resource.SessionRef{Namespace: original.Metadata.Namespace, Name: original.Metadata.Name}
	for _, ref := range []resource.SessionRef{id, name} {
		current, err := svc.ResumeSession(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, events.Unknown, current.Status.State)
	}

	sub, err := svc.SubscribeEvents(id)
	require.NoError(t, err)
	defer func() { require.NoError(t, sub.Close()) }()
	blocked, releaseWrite := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseWrite) })
	defer unblock()
	svc.mu.Lock()
	old := svc.runs[original.Spec.RuntimeRef].lanes[id.SessionID]
	svc.broadcasts[id.SessionID].projection.meta = &stateConflictStore{
		read: svc.meta.GetSession,
		update: func(session resource.Session) (resource.Session, error) {
			select {
			case blocked <- struct{}{}:
				<-releaseWrite
			case <-releaseWrite:
			}
			return svc.meta.UpdateSession(session)
		},
	}
	svc.mu.Unlock()

	type result struct {
		session resource.Session
		err     error
	}
	resume := func(ref resource.SessionRef) <-chan result {
		t.Helper()
		joined := make(chan struct{})
		done := make(chan result, 1)
		go func() {
			session, err := svc.ResumeSession(withResumeWait(ctx, joined), ref)
			done <- result{session, err}
		}()
		select {
		case <-joined:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return done
	}
	var attempt *resumeAttempt
	previous := events.Unknown
	for _, state := range []events.SessionState{events.Running, events.RequiresAction, events.Idle} {
		event, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), SessionID: original.Status.NativeID, Namespace: name.Namespace,
			SessionName: name.Name, Time: time.Now(),
		}, events.StateUpdate{State: state}, old.source)
		require.NoError(t, err)
		require.NoError(t, d.pipe.Send(ctx, event))
		select {
		case update := <-sub.Events():
			require.Equal(t, state, update.Payload().(events.StateUpdate).State)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case <-blocked:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		// Hold the owner until the name-based caller joins the same attempt.
		unlock, err := svc.sessionOperation(id.SessionID)
		require.NoError(t, err)
		releaseOwner := sync.OnceFunc(unlock)
		t.Cleanup(releaseOwner)
		owner, waiter := resume(id), resume(name)
		svc.mu.Lock()
		attempt = svc.resumes[id.SessionID]
		svc.mu.Unlock()
		releaseOwner()
		for _, done := range []<-chan result{owner, waiter} {
			select {
			case got := <-done:
				require.NoError(t, got.err)
				require.Equal(t, original.Metadata.UID, got.session.Metadata.UID)
				require.Equal(t, state, got.session.Status.State)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		stored, err := svc.meta.GetSession(id)
		require.NoError(t, err)
		require.Equal(t, previous, stored.Status.State)
		previous = state
		releaseWrite <- struct{}{}
	}
	require.EqualValues(t, 1, d.opens.Load())
	require.Zero(t, inputs.Load())
	unblock()
	_, err = svc.CloseSession(ctx, id)
	require.NoError(t, err)
	_, err = svc.waitForResume(ctx, original, attempt, false)
	require.ErrorContains(t, err, runtime.ResumeReasonOwnerConflict)
	next, err := svc.ResumeSession(ctx, name)
	require.NoError(t, err)
	require.Equal(t, events.Unknown, next.Status.State)
	_, err = svc.waitForResume(ctx, original, attempt, false)
	require.ErrorContains(t, err, runtime.ResumeReasonOwnerConflict)
	require.EqualValues(t, 2, d.opens.Load())
	require.Zero(t, inputs.Load())
}
