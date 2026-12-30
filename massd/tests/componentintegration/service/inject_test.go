package componentintegration_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type injectWorkDriver struct {
	*fixture.WorkDriver
	state   atomic.Pointer[agent.SessionStatus]
	receipt runtime.InjectReceipt
	err     error
}

func (d *injectWorkDriver) SessionStatus(string, events.Source) agent.SessionStatus {
	if status := d.state.Load(); status != nil {
		return status.Clone()
	}
	return agent.SessionStatus{State: agent.StateUnknown}
}

func (d *injectWorkDriver) Inject(ctx context.Context, _ string, _ runtime.Input) (runtime.InjectReceipt, error) {
	d.Calls.Add(1)
	d.Entered <- ctx
	select {
	case <-d.Release:
	case <-ctx.Done():
		return runtime.InjectReceipt{}, ctx.Err()
	}
	return d.receipt, d.err
}

type injectWorkFactory struct{ d runtimefixture.Scenario }

func (injectWorkFactory) Validate(runtime.Config) error { return nil }

func (injectWorkFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f injectWorkFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.d), nil
}

func injectService(t *testing.T, d runtimefixture.Scenario, options ...service.Options) (*service.Service, resource.SessionRef) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": injectWorkFactory{d}})
	svc := service.NewWithOptions(
		st.Meta, st.Events, registry,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	if len(options) > 0 {
		svc = service.NewWithOptions(st.Meta, st.Events, registry, options[0])
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	r, err := svc.CreateSession(t.Context(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "context"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
	require.NoError(t, err)
	return svc, resource.SessionRef{SessionID: r.Status.SessionID}
}

func newInjectWorkDriver() *injectWorkDriver {
	return &injectWorkDriver{WorkDriver: &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16), Entered: make(chan context.Context, 8), Release: make(chan struct{})}}
}

func TestInjectServiceEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence runtime.Acceptance
		code     string
	}{
		{"absent", runtime.Acceptance{}, ""},
		{"not_applied", runtime.Acceptance{Sent: runtime.Bool(false), NativeAccepted: runtime.Bool(false)}, ""},
		{"native_rejected", runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}, "native_rejected"},
		{"unknown", runtime.Acceptance{}, "outcome_unknown"},
		{"empty_non_unknown_error", runtime.Acceptance{}, "native_rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newInjectWorkDriver()
			close(d.Release)
			d.receipt = runtime.InjectReceipt{Acceptance: tc.evidence}
			if tc.code != "" {
				d.err = &runtime.OperationError{Code: tc.code, Reason: "synthetic", Message: "Synthetic outcome"}
			}
			svc, ref := injectService(t, d)
			input := runtime.Input{Content: []events.ContentBlock{events.Text("context")}}
			r, err := svc.Inject(t.Context(), ref, input)
			require.Equal(t, d.receipt, r)
			if tc.code != "" {
				require.ErrorIs(t, err, d.err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestInjectServiceOptionalDriver(t *testing.T) {
	d := newInjectWorkDriver()
	close(d.Release)
	// Expose only the mandatory Driver methods, hiding the optional capability.
	svc, ref := injectService(t, d.WorkDriver)
	r, err := svc.Inject(t.Context(), ref, runtime.Input{Content: []events.ContentBlock{events.Text("context")}})
	var p *runtime.OperationError
	require.ErrorAs(t, err, &p)
	require.Equal(t, "unsupported", p.Code)
	require.Equal(t, runtime.Bool(false), r.Acceptance.Sent)
	require.Zero(t, d.Calls.Load())
}

func TestInjectServiceAbandonedWaitRetainsGate(t *testing.T) {
	d := newInjectWorkDriver()
	d.receipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}
	// Cleanup releases the original operation even if an assertion fails.
	svc, ref := injectService(t, d)
	t.Cleanup(func() {
		select {
		case <-d.Release:
		default:
			close(d.Release)
		}
	})
	input := runtime.Input{Content: []events.ContentBlock{events.Text("context")}}
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := svc.Inject(caller, ref, input); done <- err }()
	select {
	case owner := <-d.Entered:
		require.NoError(t, owner.Err())
	case <-time.After(time.Second):
		t.Fatal("input not dispatched")
	}
	cancel()
	var p *runtime.OperationError
	require.ErrorAs(t, <-done, &p)
	require.Equal(t, "outcome_unknown", p.Code)
	_, err := svc.SendPrompt(t.Context(), ref, input)
	require.ErrorAs(t, err, &p)
	require.Equal(t, "input_in_flight", p.Reason)
	close(d.Release)
	require.Eventually(t, func() bool { _, err := svc.Inject(t.Context(), ref, input); return err == nil }, time.Second, time.Millisecond)
}

func TestIndependentInputAfterUnknownDispatch(t *testing.T) {
	for _, first := range []string{"prompt", "inject"} {
		t.Run(first, func(t *testing.T) {
			d := newInjectWorkDriver()
			close(d.Release)
			unknown := &runtime.OperationError{Code: "outcome_unknown", Reason: "native_timeout"}
			a := runtime.Input{Content: []events.ContentBlock{events.Text("A")}}
			b := runtime.Input{Content: []events.ContentBlock{events.Text("B")}}
			d.receipt.Acceptance.Sent = runtime.Bool(true)
			svc, ref := injectService(t, d)
			if first == "prompt" {
				d.OnFinish = func() error { return unknown }
				prompt, err := svc.SendPrompt(t.Context(), ref, a)
				require.ErrorIs(t, err, unknown)
				require.Nil(t, prompt.Acceptance.Sent)

				injected, err := svc.Inject(t.Context(), ref, b)
				require.NoError(t, err)
				require.Equal(t, d.receipt, injected)
			} else {
				d.err = unknown
				injected, err := svc.Inject(t.Context(), ref, a)
				require.ErrorIs(t, err, unknown)
				require.Equal(t, d.receipt, injected)
				require.Nil(t, injected.Acceptance.NativeAccepted)

				prompt, err := svc.SendPrompt(t.Context(), ref, b)
				require.NoError(t, err)
				require.Equal(t, "work-1", prompt.Submission)
				require.Equal(t, runtime.Bool(true), prompt.Acceptance.Sent)
			}
			require.EqualValues(t, 2, d.Calls.Load())
			cancel, err := svc.Cancel(t.Context(), ref)
			require.NoError(t, err)
			require.Equal(t, "noActiveWork", cancel.Result)
		})
	}
}

func TestInjectServiceRearmsIdleWithoutNativeStateEvent(t *testing.T) {
	d := newInjectWorkDriver()
	close(d.Release)
	d.receipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}
	clock := newManualClock()
	svc, ref := injectService(t, d, service.Options{Clock: clock, SessionIdleTimeout: 10 * time.Second})
	waitForInjectIdleTimer(t, svc, d, ref, clock)
	clock.Advance(5 * time.Second)
	_, err := svc.Inject(t.Context(), ref, runtime.Input{Content: []events.ContentBlock{events.Text("context")}})
	require.NoError(t, err)
	require.Equal(t, 1, clock.Active(), "Inject has no native idle event to rearm the timer")
	clock.Advance(5 * time.Second)
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.Idle, r.Status.State)
	clock.Advance(5 * time.Second)
	require.Eventually(t, func() bool {
		r, err := svc.GetSession(ref)
		return err == nil && r.Status.State == events.SessionState("offline")
	}, time.Second, time.Millisecond)
}

func TestInjectServiceUnknownStillRearmsIdle(t *testing.T) {
	d := newInjectWorkDriver()
	close(d.Release)
	d.err = &runtime.OperationError{Code: "outcome_unknown", Reason: "synthetic_inject_unknown"}
	clock := newManualClock()
	svc, ref := injectService(t, d, service.Options{Clock: clock, SessionIdleTimeout: time.Second})
	waitForInjectIdleTimer(t, svc, d, ref, clock)
	_, err := svc.Inject(t.Context(), ref, runtime.Input{Content: []events.ContentBlock{events.Text("context")}})
	require.ErrorIs(t, err, d.err)
	require.Equal(t, 1, clock.Active(), "context injection does not start work")
	clock.Advance(time.Second)
	require.Eventually(t, func() bool {
		r, err := svc.GetSession(ref)
		return err == nil && r.Status.State == "offline"
	}, time.Second, time.Millisecond)
}

func waitForInjectIdleTimer(t *testing.T, svc *service.Service, d *injectWorkDriver, ref resource.SessionRef, clock *manualClock) {
	t.Helper()
	state := events.Idle
	d.state.Store(&agent.SessionStatus{State: state})
	idle, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: "context", SessionID: mustSession(t, svc, ref).Status.NativeID, Time: time.Now()}, events.StateUpdate{State: state}, d.Source)
	require.NoError(t, err)
	require.NoError(t, d.Pipe.Send(t.Context(), idle))
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(ref)
		return err == nil && current.Status.State == events.Idle && clock.Active() == 1
	}, time.Second, time.Millisecond)
}

// Pause an operation at its cancellation check following Service admission.
type workDispatchContext struct {
	context.Context
	checks  int
	pauseAt int
	paused  chan struct{}
	resume  chan struct{}
}

func (c *workDispatchContext) Err() error {
	c.checks++
	if c.checks == c.pauseAt {
		close(c.paused)
		<-c.resume
	}
	return c.Context.Err()
}

func TestInjectServiceIdleAfterOverlappingPrompt(t *testing.T) {
	d := newInjectWorkDriver()
	d.receipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}
	clock := newManualClock()
	svc, ref := injectService(t, d, service.Options{Clock: clock, SessionIdleTimeout: time.Second})
	settleInject := sync.OnceFunc(func() { close(d.Release) })
	t.Cleanup(settleInject)
	waitForInjectIdleTimer(t, svc, d, ref, clock)
	input := runtime.Input{Content: []events.ContentBlock{events.Text("context")}}
	injected := make(chan error, 1)
	go func() { _, err := svc.Inject(t.Context(), ref, input); injected <- err }()
	select {
	case <-d.Entered:
	case <-time.After(time.Second):
		t.Fatal("Inject did not reach the driver")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prompt := &workDispatchContext{Context: ctx, pauseAt: 3, paused: make(chan struct{}), resume: make(chan struct{})}
	resumePrompt := sync.OnceFunc(func() { close(prompt.resume) })
	t.Cleanup(resumePrompt)
	prompted := make(chan error, 1)
	go func() { _, err := svc.SendPrompt(prompt, ref, input); prompted <- err }()
	select {
	case err := <-prompted:
		var problem *runtime.OperationError
		require.ErrorAs(t, err, &problem)
		require.Equal(t, "input_in_flight", problem.Reason)
		settleInject()
		require.NoError(t, <-injected)
	case <-prompt.paused:
		// Expose the former interleaving. Inject settled while a contender
		// still held lane admission, then cancellation dropped that reader.
		settleInject()
		require.NoError(t, <-injected)
		cancel()
		resumePrompt()
		require.ErrorIs(t, <-prompted, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("overlapping Prompt made no progress")
	}

	require.EqualValues(t, 1, d.Calls.Load())
	require.Equal(t, 1, clock.Active(), "settled Inject must leave an idle timer without a new native event")
	clock.Advance(time.Second)
	require.Eventually(t, func() bool {
		r, err := svc.GetSession(ref)
		return err == nil && r.Status.State == events.SessionState("offline")
	}, time.Second, time.Millisecond)
}

func TestPromptCancellationBeforeDispatchRestoresIdleTimer(t *testing.T) {
	d := newInjectWorkDriver()
	close(d.Release)
	clock := newManualClock()
	svc, ref := injectService(t, d, service.Options{Clock: clock, SessionIdleTimeout: time.Second})
	waitForInjectIdleTimer(t, svc, d, ref, clock)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prompt := &workDispatchContext{Context: ctx, pauseAt: 3, paused: make(chan struct{}), resume: make(chan struct{})}
	resumePrompt := sync.OnceFunc(func() { close(prompt.resume) })
	t.Cleanup(resumePrompt)
	prompted := make(chan error, 1)
	go func() {
		_, err := svc.SendPrompt(prompt, ref, runtime.Input{Content: []events.ContentBlock{events.Text("context")}})
		prompted <- err
	}()
	select {
	case <-prompt.paused:
	case <-time.After(time.Second):
		t.Fatal("Prompt did not reach the post-admission checkpoint")
	}
	require.Zero(t, clock.Active(), "admitted Prompt pauses idle close while dispatch is possible")
	cancel()
	resumePrompt()
	require.ErrorIs(t, <-prompted, context.Canceled)

	require.Zero(t, d.Calls.Load())
	require.Equal(t, 1, clock.Active())
}

type idlePromptDriver struct {
	*injectWorkDriver
	promptReceipt runtime.InputReceipt
	promptErr     error
}

func (d *idlePromptDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	if d.promptErr == nil && d.promptReceipt.Result == agent.InputApplied {
		d.state.Store(&agent.SessionStatus{State: agent.StateRunning})
	}
	return d.promptReceipt, d.promptErr
}

func TestInjectServiceDefersIdleTimerUntilOverlappingAnswerSettles(t *testing.T) {
	tests := []struct {
		name          string
		prompt        bool
		promptReceipt runtime.InputReceipt
		promptErr     error
	}{
		{name: "answer only"},
		{
			name:          "prompt not applied",
			prompt:        true,
			promptReceipt: runtime.InputReceipt{Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}},
		},
		{
			name:      "prompt rejected",
			prompt:    true,
			promptErr: &runtime.OperationError{Code: "native_rejected", Reason: "synthetic_rejection"},
		},
		{
			name:          "prompt confirmed unsent",
			prompt:        true,
			promptReceipt: runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}},
			promptErr:     &runtime.OperationError{Code: "resource_exhausted", Reason: "synthetic_queue_full"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testDeferredIdleRearm(t, tt.prompt, tt.promptReceipt, tt.promptErr)
		})
	}
}

func testDeferredIdleRearm(t *testing.T, prompt bool, promptReceipt runtime.InputReceipt, promptErr error) {
	t.Helper()
	d := &idlePromptDriver{injectWorkDriver: newInjectWorkDriver(), promptReceipt: promptReceipt, promptErr: promptErr}
	d.receipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}
	answerRelease := make(chan struct{})
	d.OnFinish = func() error {
		<-answerRelease
		return nil
	}
	clock := newManualClock()
	svc, ref := injectService(t, d, service.Options{Clock: clock, SessionIdleTimeout: time.Second})
	settleInject := sync.OnceFunc(func() { close(d.Release) })
	t.Cleanup(settleInject)
	settleAnswer := sync.OnceFunc(func() { close(answerRelease) })
	t.Cleanup(settleAnswer)
	waitForInjectIdleTimer(t, svc, d.injectWorkDriver, ref, clock)

	input := runtime.Input{Content: []events.ContentBlock{events.Text("context")}}
	injected := make(chan error, 1)
	go func() {
		_, err := svc.Inject(t.Context(), ref, input)
		injected <- err
	}()
	select {
	case <-d.Entered:
	case <-time.After(time.Second):
		t.Fatal("Inject did not reach the driver")
	}
	answered := make(chan error, 1)
	go func() {
		_, err := svc.AnswerInteraction(t.Context(), ref, "question", nil)
		answered <- err
	}()
	select {
	case <-d.Entered:
	case <-time.After(time.Second):
		t.Fatal("Answer did not reach the driver")
	}

	settleInject()
	require.NoError(t, <-injected)
	require.Zero(t, clock.Active(), "idle close must wait for the in-flight answer")
	if prompt {
		receipt, err := svc.SendPrompt(t.Context(), ref, input)
		require.ErrorIs(t, err, promptErr)
		require.NoError(t, uuid.Validate(receipt.InputID))
		promptReceipt.InputID = receipt.InputID
		require.Equal(t, promptReceipt, receipt)
		require.Zero(t, clock.Active(), "the Answer still holds admission")
	}
	settleAnswer()
	require.NoError(t, <-answered)
	require.Equal(t, 1, clock.Active(), "the final work owner must honor the pending idle rearm")
}

func TestIdleUnsentPromptPreservesEarlierUnobservedWork(t *testing.T) {
	d := &idlePromptDriver{
		injectWorkDriver: newInjectWorkDriver(),
		promptReceipt: runtime.InputReceipt{
			Submission: "first", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)},
		},
	}
	close(d.Release)
	clock := newManualClock()
	svc, ref := injectService(t, d, service.Options{Clock: clock, SessionIdleTimeout: time.Second})
	waitForInjectIdleTimer(t, svc, d.injectWorkDriver, ref, clock)

	input := runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}}
	_, err := svc.SendPrompt(t.Context(), ref, input)
	require.NoError(t, err)
	require.Zero(t, clock.Active())

	d.promptReceipt = runtime.InputReceipt{
		Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)},
	}
	_, err = svc.SendPrompt(t.Context(), ref, input)
	require.NoError(t, err)
	require.Zero(t, clock.Active(), "the second Prompt cannot settle earlier unobserved work")
	waitForInjectIdleTimer(t, svc, d.injectWorkDriver, ref, clock)
}
