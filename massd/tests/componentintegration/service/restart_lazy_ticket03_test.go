package componentintegration_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"go.opentelemetry.io/otel/attribute"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type ticket03Driver struct {
	pipe *runtimefixture.Outputs

	source    events.Source
	resumeErr error
	resumeTo  events.SessionState
	startGate <-chan struct{}
	started   chan struct{}
	startOnce sync.Once

	opens   atomic.Int32
	resumes atomic.Int32
	starts  atomic.Int32
	stops   atomic.Int32
	prompts atomic.Int32
	answers atomic.Int32
	cancels atomic.Int32
	closes  atomic.Int32
}

func newTicket03Driver() *ticket03Driver {
	return &ticket03Driver{pipe: runtimefixture.NewOutputs(64)}
}

func (d *ticket03Driver) Outputs() *runtimefixture.Outputs { return d.pipe }

func (d *ticket03Driver) Start(context.Context) (agent.Capabilities, error) {
	d.starts.Add(1)
	if d.started != nil {
		d.startOnce.Do(func() { close(d.started) })
	}
	if d.startGate != nil {
		<-d.startGate
	}
	return agent.Capabilities{}, nil
}

func (d *ticket03Driver) OpenSession(_ context.Context, a runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.opens.Add(1)
	d.source = events.NewSource()
	return runtime.SessionInfo{
		SessionID:      a.SessionName,
		Source:         d.source,
		EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()},
	}, nil
}

func (d *ticket03Driver) ResumeSession(ctx context.Context, id string, a runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.resumes.Add(1)
	if d.resumeErr != nil {
		return runtime.SessionInfo{}, d.resumeErr
	}
	d.source = events.NewSource()
	if d.resumeTo != "" {
		state := d.resumeTo
		event, err := events.NewEvent(events.EventBase{
			EventID:     "10000000-0000-4000-8000-000000000303",
			Namespace:   a.Namespace,
			SessionName: a.SessionName,
			SessionID:   id,
			Time:        time.Now().UTC(),
		}, events.StateUpdate{State: state}, d.source)
		if err != nil {
			return runtime.SessionInfo{}, err
		}
		if err := d.pipe.Send(ctx, event); err != nil {
			return runtime.SessionInfo{}, err
		}
	}
	return runtime.SessionInfo{
		SessionID:      id,
		Source:         d.source,
		EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()},
	}, nil
}

func (*ticket03Driver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return nil
}

func (*ticket03Driver) CancelHistoryLoad(context.Context, string, string) error { return nil }

func (d *ticket03Driver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	d.prompts.Add(1)
	return runtime.InputReceipt{Submission: "ticket03", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

func (d *ticket03Driver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	d.cancels.Add(1)
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *ticket03Driver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	d.answers.Add(1)
	return runtime.Acceptance{Sent: runtime.Bool(true)}, nil
}

func (d *ticket03Driver) CloseSession(context.Context, string) error {
	d.closes.Add(1)
	return nil
}

func (d *ticket03Driver) Stop(context.Context) error {
	d.stops.Add(1)
	d.pipe.End(nil)
	return nil
}

func observeTicket03Idle(t *testing.T, svc *service.Service, d *ticket03Driver, r resource.Session) {
	t.Helper()
	idle := events.Idle
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   r.Metadata.Namespace,
		SessionName: r.Metadata.Name,
		SessionID:   r.Status.NativeID,
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: idle}, d.source)
	require.NoError(t, err)
	require.NoError(t, d.pipe.Send(context.Background(), event))
	require.Eventually(t, func() bool {
		current, getErr := svc.GetSession(resource.SessionRef{SessionID: r.Status.SessionID})
		return getErr == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)
}

type ticket03Factory struct {
	mu        sync.Mutex
	drivers   []*ticket03Driver
	configure func(*ticket03Driver)
	created   atomic.Int32
}

func (f *ticket03Factory) Validate(runtime.Config) error { return nil }

func (*ticket03Factory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f *ticket03Factory) New(string, runtime.Config) (runtime.Core, error) {
	f.created.Add(1)
	d := newTicket03Driver()
	if f.configure != nil {
		f.configure(d)
	}
	f.mu.Lock()
	f.drivers = append(f.drivers, d)
	f.mu.Unlock()
	return runtimefixture.New(d), nil
}

func (f *ticket03Factory) only(t *testing.T) *ticket03Driver {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.drivers, 1)
	return f.drivers[0]
}

func openTicket03StoreAt(t *testing.T, dir string) *massdtest.FileStores {
	t.Helper()
	st, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	return st
}

func openTicket03Store(t *testing.T) *massdtest.FileStores {
	t.Helper()
	return openTicket03StoreAt(t, t.TempDir())
}

func createTicket03Runtime(t *testing.T, st *massdtest.FileStores, name, state string) resource.Runtime {
	t.Helper()
	r, err := st.Meta.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: name},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
		Status:   resource.RuntimeStatus{State: state},
	})
	require.NoError(t, err)
	return r
}

func createTicket03Session(t *testing.T, st *massdtest.FileStores, runtimeRef, name string, state events.SessionState) resource.Session {
	t.Helper()
	runtimeRecord, err := st.Meta.GetRuntime(runtimeRef)
	require.NoError(t, err)
	r, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: name},
		Spec:     resource.SessionSpec{RuntimeRef: runtimeRef, SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
		Recovery: resource.SessionRecovery{RuntimeUID: runtimeRecord.Metadata.UID},
		Status: resource.SessionStatus{
			SessionID:         uuid.NewString(),
			NativeID:          name,
			State:             state,
			AppliedGeneration: 2,
			RuntimeGeneration: 1,
		},
	})
	require.NoError(t, err)
	return r
}

func TestTicket03PrepareReconcilesPersistedStateWithoutStartingAnything(t *testing.T) {
	dir := t.TempDir()
	st := openTicket03StoreAt(t, dir)
	runtimes := map[string]resource.Runtime{}
	for _, state := range []string{"stopped", "starting", "running", "stopping", "unknown"} {
		runtimes[state] = createTicket03Runtime(t, st, "runtime-"+state, state)
	}
	sessions := map[events.SessionState]resource.Session{}
	for _, state := range []events.SessionState{"offline", "opening", events.Idle, events.Running, events.RequiresAction, "closing", events.Unknown} {
		name := "session-" + string(state)
		sessions[state] = createTicket03Session(t, st, "runtime-stopped", name, state)
	}
	require.NoError(t, st.Close())
	st = openTicket03StoreAt(t, dir)

	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	require.NoError(t, svc.Prepare(context.Background()))

	require.Zero(t, factory.created.Load(), "startup reconciliation must not construct a Driver")

	for _, state := range []string{"stopped", "starting", "running", "stopping", "unknown"} {
		got, err := svc.GetRuntime("runtime-" + state)
		require.NoError(t, err)
		require.Equal(t, runtimes[state].Metadata.UID, got.Metadata.UID)
		require.Equal(t, runtimes[state].Spec, got.Spec)
		require.Equal(t, runtimes[state].Metadata.Generation, got.Metadata.Generation)
		if state == "stopped" {
			require.Equal(t, "stopped", got.Status.State)
			require.Equal(t, runtimes[state].Metadata.ResourceVersion, got.Metadata.ResourceVersion)
		} else {
			require.Equal(t, "unknown", got.Status.State)
		}
	}

	for state, original := range sessions {
		got, err := svc.GetSession(resource.SessionRef{SessionID: original.Status.SessionID})
		require.NoError(t, err)
		require.Equal(t, original.Metadata.UID, got.Metadata.UID)
		require.Equal(t, original.Spec, got.Spec)
		require.Equal(t, original.Metadata.Generation, got.Metadata.Generation)
		switch state {
		case "offline", events.Unknown:
			require.Equal(t, state, got.Status.State)
			require.Equal(t, original.Metadata.ResourceVersion, got.Metadata.ResourceVersion)
		default:
			require.Equal(t, events.Unknown, got.Status.State)
			require.NotEmpty(t, got.Status.Reason)
			require.Equal(t, original.Status.AppliedGeneration, got.Status.AppliedGeneration)
			require.Equal(t, original.Status.RuntimeGeneration, got.Status.RuntimeGeneration)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	oldRuntime, originalVersion := runtimes["running"], runtimes["running"].Metadata.ResourceVersion
	require.NoError(t, svc.Prepare(ctx))
	current, err := svc.GetRuntime(oldRuntime.Metadata.Name)
	require.NoError(t, err)
	require.Equal(t, "unknown", current.Status.State)
	require.NotEqual(t, originalVersion, current.Metadata.ResourceVersion)
	require.NoError(t, svc.Prepare(ctx))
	again, err := svc.GetRuntime(oldRuntime.Metadata.Name)
	require.NoError(t, err)
	require.Equal(t, current.Metadata.ResourceVersion, again.Metadata.ResourceVersion, "repeated startup must be idempotent")
	require.Zero(t, factory.created.Load())
}

func TestTicket03CreateSessionStartsRuntimeOnDemandAndReusesIt(t *testing.T) {
	telemetry := newServiceTelemetryFixture(t)
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	factory := &ticket03Factory{}
	var options service.Options
	telemetry.configure(&options)
	svc := service.NewWithOptions(st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}), options)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	first, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "first"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.NoError(t, err)
	require.Equal(t, "first", first.Status.NativeID)
	require.Equal(t, first.Metadata.UID, first.Status.SessionID)
	require.EqualValues(t, 1, factory.created.Load())
	driver := factory.only(t)
	require.EqualValues(t, 1, driver.starts.Load())
	require.EqualValues(t, 1, driver.opens.Load())

	runtimeResource, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", runtimeResource.Status.State)

	second, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "second"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.NoError(t, err)
	require.Equal(t, "second", second.Status.NativeID)
	require.Equal(t, second.Metadata.UID, second.Status.SessionID)
	require.EqualValues(t, 1, factory.created.Load())
	require.EqualValues(t, 1, driver.starts.Load())
	require.EqualValues(t, 2, driver.opens.Load())
	_, err = svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	require.EqualValues(t, 1, driver.starts.Load())
	spans := telemetry.spans("mass.runtime.start")
	require.Len(t, spans, 2, "one cold start and one explicit request to reuse")
	require.Contains(t, spans[0].Attributes(), attribute.String("outcome", "success"))
	require.Contains(t, spans[1].Attributes(), attribute.String("outcome", "reused"))
}

func TestTicket03ConcurrentCreateAndExplicitStartShareOneRuntimeBinding(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	gate := make(chan struct{})
	entered := make(chan struct{})
	factory := &ticket03Factory{configure: func(d *ticket03Driver) {
		d.startGate = gate
		d.started = entered
	}}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	type result struct{ err error }
	started := make(chan result, 1)
	created := make(chan result, 1)
	go func() {
		_, err := svc.StartRuntime(context.Background(), "agent")
		started <- result{err: err}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("explicit start did not reach the Driver")
	}
	go func() {
		_, err := svc.CreateSession(context.Background(), resource.Session{
			Metadata: resource.Metadata{Namespace: "default", Name: "during-start"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
		})
		created <- result{err: err}
	}()
	close(gate)
	require.NoError(t, (<-started).err)
	require.NoError(t, (<-created).err)

	require.EqualValues(t, 1, factory.created.Load(), "one runtime must have exactly one Driver")
	driver := factory.only(t)
	require.EqualValues(t, 1, driver.starts.Load())
	require.EqualValues(t, 1, driver.opens.Load())
}

func TestTicket03UnknownResumeStartsRuntimeAndUsesObservedState(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	original := createTicket03Session(t, st, "agent", "restored", events.Unknown)
	factory := &ticket03Factory{configure: func(d *ticket03Driver) {
		d.resumeTo = events.Idle
	}}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	resumed, err := svc.ResumeSession(context.Background(), resource.SessionRef{Namespace: "default", Name: "restored"})
	require.NoError(t, err)
	require.Equal(t, original.Status.SessionID, resumed.Status.SessionID)
	require.EqualValues(t, 1, factory.created.Load())
	driver := factory.only(t)
	require.EqualValues(t, 1, driver.starts.Load())
	require.EqualValues(t, 1, driver.resumes.Load())
	require.Zero(t, driver.opens.Load())
	require.Zero(t, driver.prompts.Load())
	require.Zero(t, driver.answers.Load())

	require.Eventually(t, func() bool {
		r, err := svc.GetSession(resource.SessionRef{Namespace: "default", Name: "restored"})
		return err == nil && r.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	runtimeResource, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", runtimeResource.Status.State)
}

func TestTicket03ColdRestartStartsUnknownRuntimeAndResumesSession(t *testing.T) {
	dir := t.TempDir()
	st := openTicket03StoreAt(t, dir)
	createTicket03Runtime(t, st, "agent", "running")
	original := createTicket03Session(t, st, "agent", "restored", events.Idle)
	require.NoError(t, st.Close())

	st = openTicket03StoreAt(t, dir)
	factory := &ticket03Factory{configure: func(d *ticket03Driver) {
		d.resumeTo = events.Idle
	}}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	require.NoError(t, svc.Prepare(context.Background()))
	runtimeResource, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "unknown", runtimeResource.Status.State)
	current, err := svc.GetSession(resource.SessionRef{SessionID: original.Status.SessionID})
	require.NoError(t, err)
	require.Equal(t, events.Unknown, current.Status.State)
	require.Zero(t, factory.created.Load(), "startup reconciliation must not start the Runtime")

	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	input := runtime.Input{Content: []events.ContentBlock{events.Text("unsupported")}}
	_, err = svc.ResumeSessionWithOptions(t.Context(), ref, resource.SessionResume{InitialInput: &input})
	var failure *runtime.OperationError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "unsupported", failure.Code)
	require.Zero(t, factory.created.Load(), "reject invalid input before constructing a cold Core")
	unchanged, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, current, unchanged)

	resumed, err := svc.ResumeSession(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, original.Status.SessionID, resumed.Status.SessionID)
	require.Equal(t, original.Metadata.UID, resumed.Metadata.UID)
	driver := factory.only(t)
	require.EqualValues(t, 1, driver.starts.Load())
	require.EqualValues(t, 1, driver.resumes.Load())
	require.Zero(t, driver.opens.Load())

	require.Eventually(t, func() bool {
		current, getErr := svc.GetSession(resource.SessionRef{SessionID: original.Status.SessionID})
		return getErr == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	runtimeResource, err = svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", runtimeResource.Status.State)
}

func TestTicket03UnknownResumeFailureKeepsUnknown(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	original := createTicket03Session(t, st, "agent", "restored", events.Unknown)
	factory := &ticket03Factory{configure: func(d *ticket03Driver) {
		d.resumeErr = errors.Join(runtime.ErrResourcesReleased, errors.New("native resume rejected"))
	}}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	_, err := svc.ResumeSession(context.Background(), resource.SessionRef{Namespace: "default", Name: "restored"})
	require.Error(t, err)
	current, err := svc.GetSession(resource.SessionRef{Namespace: "default", Name: "restored"})
	require.NoError(t, err)
	require.Equal(t, events.Unknown, current.Status.State)
	require.Equal(t, original.Spec, current.Spec)
	require.Equal(t, original.Metadata.UID, current.Metadata.UID)

	driver := factory.only(t)
	require.EqualValues(t, 1, driver.starts.Load())
	require.EqualValues(t, 1, driver.resumes.Load())
	require.Zero(t, driver.opens.Load())
	require.Zero(t, driver.prompts.Load())
	require.Zero(t, driver.answers.Load())
	runtimeResource, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", runtimeResource.Status.State)
}

func TestTicket03ReadOperationsDoNotStartRuntime(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	original := createTicket03Session(t, st, "agent", "offline", "offline")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	ref := resource.SessionRef{SessionID: original.Status.SessionID}

	_, err := svc.GetSession(ref)
	require.NoError(t, err)
	_, err = svc.ListSessions(resource.SessionQuery{})
	require.NoError(t, err)
	_, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	subscription, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	require.NoError(t, subscription.Close())

	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	runtimeResource, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopped", runtimeResource.Status.State)
	require.Zero(t, factory.created.Load())
}

func requireTicket03ResumeError(t *testing.T, err error, state events.SessionState) {
	t.Helper()
	require.Error(t, err)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "conflict", public.Code)
	require.Equal(t, "session_resume_required", public.Reason)
	require.Contains(t, strings.ToLower(public.Message), string(state))
	require.Contains(t, strings.ToLower(public.Message), "resume")
}

func TestTicket03PromptFailsFastOnDetachedUnknownAndNonExecutableStates(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	for _, state := range []events.SessionState{"offline", events.Unknown, "opening", "closing"} {
		createTicket03Session(t, st, "agent", "prompt-"+string(state), state)
	}
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	for _, state := range []events.SessionState{"offline", events.Unknown, "opening", "closing"} {
		t.Run(string(state), func(t *testing.T) {
			_, err := svc.SendPrompt(context.Background(), resource.SessionRef{Namespace: "default", Name: "prompt-" + string(state)}, runtime.Input{Content: []events.ContentBlock{events.Text("must not dispatch")}})
			requireTicket03ResumeError(t, err, state)
		})
	}
	require.Zero(t, factory.created.Load(), "prompt must not start Runtime")
}

func TestTicket03AnswerAndCancelFailFastWithoutEffectiveRun(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	createTicket03Session(t, st, "agent", "detached", "offline")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	ref := resource.SessionRef{Namespace: "default", Name: "detached"}

	_, err := svc.AnswerInteraction(context.Background(), ref, "old-interaction", map[string]any{"outcome": "selected", "optionId": "allow-once"})
	requireTicket03ResumeError(t, err, "offline")
	_, err = svc.Cancel(context.Background(), ref)
	requireTicket03ResumeError(t, err, "offline")
	require.Zero(t, factory.created.Load())
}

func TestTicket03WorkDispatchesOnlyWithEffectiveRunAndExecutableState(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	for _, state := range []events.SessionState{events.Idle, events.Running, events.RequiresAction} {
		created, err := svc.CreateSession(context.Background(), resource.Session{
			Metadata: resource.Metadata{Namespace: "default", Name: "executable-" + strings.ReplaceAll(string(state), "_", "-")},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
		})
		require.NoError(t, err)
		created.Status.State = state
		_, err = st.Meta.UpdateSession(created)
		require.NoError(t, err)
		observeTicket03Idle(t, svc, factory.only(t), created)
		_, err = svc.SendPrompt(context.Background(), resource.SessionRef{SessionID: created.Status.SessionID}, runtime.Input{Content: []events.ContentBlock{events.Text("dispatch")}})
		require.NoError(t, err)
	}
	driver := factory.only(t)
	require.EqualValues(t, 3, driver.prompts.Load())
	require.Zero(t, driver.resumes.Load())

	created, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "actionable"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.NoError(t, err)
	created.Status.State = events.RequiresAction
	_, err = st.Meta.UpdateSession(created)
	require.NoError(t, err)
	_, err = svc.AnswerInteraction(context.Background(), resource.SessionRef{SessionID: created.Status.SessionID}, "question", map[string]any{"outcome": "selected", "optionId": "allow-once"})
	require.NoError(t, err)

	created, err = svc.GetSession(resource.SessionRef{SessionID: created.Status.SessionID})
	require.NoError(t, err)
	created.Status.State = events.Running
	_, err = st.Meta.UpdateSession(created)
	require.NoError(t, err)
	_, err = svc.Cancel(context.Background(), resource.SessionRef{SessionID: created.Status.SessionID})
	require.NoError(t, err)
	require.EqualValues(t, 1, driver.answers.Load())
	require.EqualValues(t, 1, driver.cancels.Load())
}

func TestTicket03FreshLiveUnknownAdmitsWorkBeforeObservedState(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	created, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "fresh"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.NoError(t, err)
	require.Equal(t, events.Unknown, created.Status.State)

	_, err = svc.SendPrompt(context.Background(), resource.SessionRef{SessionID: created.Status.SessionID}, runtime.Input{Content: []events.ContentBlock{events.Text("dispatch")}})
	require.NoError(t, err)
	require.EqualValues(t, 1, factory.only(t).prompts.Load())
	require.EqualValues(t, 1, factory.only(t).opens.Load(), "prompt must not reopen the Session")
	require.Zero(t, factory.only(t).resumes.Load(), "prompt must not resume the Session")
}

func TestTicket03ObservedUnknownRejectsWorkWithoutDispatchSideEffects(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	created, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "lost"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.NoError(t, err)
	driver := factory.only(t)
	subscription, err := svc.SubscribeEvents(resource.SessionRef{SessionID: created.Status.SessionID})
	require.NoError(t, err)
	defer subscription.Close()

	event, err := events.NewEvent(events.EventBase{
		EventID:     "10000000-0000-4000-8000-000000000304",
		Namespace:   created.Metadata.Namespace,
		SessionName: created.Metadata.Name,
		SessionID:   created.Status.NativeID,
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: events.Unknown}, driver.source)
	require.NoError(t, err)
	require.NoError(t, driver.pipe.Send(context.Background(), event))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = nextSubscription(subscription, ctx)
	require.NoError(t, err)

	_, err = svc.SendPrompt(context.Background(), resource.SessionRef{SessionID: created.Status.SessionID}, runtime.Input{Content: []events.ContentBlock{events.Text("must not dispatch")}})
	requireTicket03ResumeError(t, err, events.Unknown)
	require.Zero(t, driver.prompts.Load(), "an observed unknown Session must not reach the Driver")
	require.Zero(t, driver.resumes.Load(), "prompt must not implicitly resume the Session")
	require.EqualValues(t, 1, driver.opens.Load(), "prompt must not open another Session")
	require.EqualValues(t, 1, factory.created.Load(), "prompt must reuse the bound Runtime")

	_, err = svc.Cancel(context.Background(), resource.SessionRef{SessionID: created.Status.SessionID})
	require.NoError(t, err)
	require.EqualValues(t, 1, driver.cancels.Load())
}

func TestTicket03DetachedUnknownRejectsWorkWithoutDispatchSideEffects(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	_, err := svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	driver := factory.only(t)
	require.EqualValues(t, 1, driver.starts.Load())

	detached := createTicket03Session(t, st, "agent", "detached-unknown", events.Unknown)
	_, err = svc.SendPrompt(context.Background(), resource.SessionRef{SessionID: detached.Status.SessionID}, runtime.Input{Content: []events.ContentBlock{events.Text("must not dispatch")}})
	requireTicket03ResumeError(t, err, events.Unknown)
	require.Zero(t, driver.prompts.Load(), "a Session without a current binding must not reach the Driver")
	require.Zero(t, driver.resumes.Load(), "prompt must not implicitly resume the Session")
	require.Zero(t, driver.opens.Load(), "prompt must not implicitly open the Session")
	require.EqualValues(t, 1, factory.created.Load(), "prompt must reuse the running Runtime")
}

func TestTicket03ResumeRejectsNonResumableStateBeforeStartingRuntime(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	createTicket03Session(t, st, "agent", "still-idle", events.Idle)
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	_, err := svc.ResumeSession(context.Background(), resource.SessionRef{Namespace: "default", Name: "still-idle"})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	require.Zero(t, factory.created.Load(), "resume must reject before starting the Runtime")
}

func TestTicket03DuplicateCreateDoesNotStartRuntime(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	createTicket03Session(t, st, "agent", "existing", "offline")
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	_, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "existing"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.ErrorIs(t, err, store.ErrConflict)
	require.Zero(t, factory.created.Load(), "duplicate create must not start the Runtime")
}

func (d *ticket03Driver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
