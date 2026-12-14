package componentintegration_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

type manualTimer struct {
	clock    *manualClock
	deadline time.Duration
	callback func()
	stopped  bool
	fired    bool
}

func (t *manualTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	delete(t.clock.timers, t)
	return true
}

type manualClock struct {
	mu     sync.Mutex
	now    time.Duration
	timers map[*manualTimer]struct{}
}

func newManualClock() *manualClock {
	return &manualClock{timers: map[*manualTimer]struct{}{}}
}

func (c *manualClock) AfterFunc(delay time.Duration, callback func()) service.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &manualTimer{clock: c, deadline: c.now + delay, callback: callback}
	c.timers[timer] = struct{}{}
	return timer
}

func (c *manualClock) Advance(elapsed time.Duration) {
	c.mu.Lock()
	c.now += elapsed
	var due []*manualTimer
	for timer := range c.timers {
		if timer.deadline <= c.now {
			timer.fired = true
			delete(c.timers, timer)
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.callback()
	}
}

func (c *manualClock) Active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

type idleFixture struct {
	clock  *manualClock
	driver *closeDriver
	store  *massdtest.FileStores
	svc    *service.Service
	ref    resource.SessionRef
}

func newIdleFixture(t *testing.T, timeout time.Duration, configure ...func(*service.Options)) *idleFixture {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	clock := newManualClock()
	d := &closeDriver{
		pipe:          runtimefixture.NewOutputs(64),
		promptEntered: make(chan context.Context, 4),
		promptRelease: make(chan struct{}),
		resumeEntered: make(chan struct{}, 4),
		resumeRelease: make(chan struct{}),
		closeEntered:  make(chan struct{}, 4),
		closeRelease:  make(chan struct{}),
	}
	options := service.Options{SessionIdleTimeout: timeout, Clock: clock}
	for _, apply := range configure {
		apply(&options)
	}
	svc := service.NewWithOptions(st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": closeFactory{d}}), options)
	t.Cleanup(func() {
		d.releasePrompt()
		d.releaseResume()
		d.releaseClose()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	created, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
	})
	require.NoError(t, err)
	return &idleFixture{clock: clock, driver: d, store: st, svc: svc, ref: resource.SessionRef{SessionID: created.Status.SessionID}}
}

func (f *idleFixture) emitState(t *testing.T, state events.SessionState) {
	t.Helper()
	f.emitStatus(t, agent.SessionStatus{State: state})
}

func (f *idleFixture) emitStatus(t *testing.T, status agent.SessionStatus) {
	t.Helper()
	f.driver.setStatus(status)
	f.emit(t, events.StateUpdate{SessionStatus: status})
}

func (f *idleFixture) emit(t *testing.T, payload events.Payload) {
	t.Helper()
	f.emitWork(t, payload, "", false)
}

//nolint:contextcheck // testing.T owns the fixture lifetime.
func (f *idleFixture) emitWork(t *testing.T, payload events.Payload, work string, terminal bool) {
	t.Helper()
	f.driver.mu.Lock()
	source := f.driver.source.WithWork(work)
	if terminal {
		source = source.WithTerminalWork(work)
	}
	f.driver.mu.Unlock()
	var itemID string
	switch payload.(type) {
	case events.AgentMessage, events.ToolCall, events.ToolResult, events.ToolChunk:
		itemID = uuid.NewString()
	}
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   f.ref.SessionID,
		Time:        time.Now().UTC(),
		ItemID:      itemID,
	}, payload, source)
	require.NoError(t, err)
	require.NoError(t, f.driver.pipe.Send(t.Context(), event))
	require.NoError(t, f.driver.pipe.Flush(t.Context()))
}

func (f *idleFixture) waitIdle(t *testing.T) {
	t.Helper()
	f.emitState(t, events.Idle)
	require.Eventually(t, func() bool {
		r, err := f.svc.GetSession(f.ref)
		return err == nil && r.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return f.clock.Active() == 1 }, time.Second, time.Millisecond)
}

func TestIdleSessionAutoClosesWithoutStoppingRuntime(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	beforeRuntime, err := f.svc.GetRuntime("agent")
	require.NoError(t, err)
	beforeSession := mustSession(t, f.svc, f.ref)
	f.waitIdle(t)

	f.clock.Advance(5 * time.Second)
	require.Eventually(t, func() bool {
		current, getErr := f.svc.GetSession(f.ref)
		return getErr == nil && current.Status.State == "offline"
	}, time.Second, time.Millisecond)

	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, beforeSession.Metadata.Generation, current.Metadata.Generation)
	require.EqualValues(t, 1, f.driver.closes.Load())
	require.Zero(t, f.driver.stops.Load())
	afterRuntime, err := f.svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "running", afterRuntime.Status.State)
	require.Equal(t, beforeRuntime.Metadata.Generation, afterRuntime.Metadata.Generation)
	require.Equal(t, beforeRuntime.Status.AppliedGeneration, afterRuntime.Status.AppliedGeneration)
}

func TestIdleSessionRepeatedStateAndOutputKeepDeadline(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	f.clock.Advance(4 * time.Second)
	f.waitIdle(t)
	f.emit(t, events.AgentMessage{MessageID: "late", Content: []events.ContentBlock{events.Text("late output")}})
	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleNativeObservationKeepsDeadline(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	sub, err := f.svc.SubscribeEvents(f.ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })
	f.clock.Advance(4 * time.Second)

	f.driver.mu.Lock()
	source := f.driver.source.WithWork("")
	f.driver.mu.Unlock()
	native := &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(`{"method":"thread/status/changed"}`)}
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "one", SessionName: "demo",
		SessionID: f.ref.SessionID, Time: time.Now().UTC(), Native: native,
	}, events.NativeEventPayload{Reason: agent.NativeEventConsumed}, source)
	require.NoError(t, err)
	require.NoError(t, f.driver.pipe.Send(t.Context(), event))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
delivered:
	for {
		select {
		case observed, ok := <-sub.Events():
			require.True(t, ok)
			if observed.EventID == event.EventID {
				require.Equal(t, native, observed.Native)
				break delivered
			}
		case <-ctx.Done():
			t.Fatal("native observation was not delivered")
		}
	}

	current := mustSession(t, f.svc, f.ref)
	require.Equal(t, events.Idle, current.Status.State)
	history, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, history.Events)

	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleExpiredCallbackCannotReleaseReplacementAttachment(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)

	f.clock.mu.Lock()
	var expiredCallback func()
	for timer := range f.clock.timers {
		expiredCallback = timer.callback
	}
	f.clock.mu.Unlock()
	require.NotNil(t, expiredCallback)

	_, err := f.svc.CloseSession(t.Context(), f.ref)
	require.NoError(t, err)
	f.clock.Advance(2 * time.Second)
	f.driver.releaseResume()
	_, err = f.svc.ResumeSession(t.Context(), f.ref)
	require.NoError(t, err)
	f.waitIdle(t)

	expiredCallback()
	f.clock.Advance(3 * time.Second)
	require.EqualValues(t, 1, f.driver.closes.Load())
	require.Equal(t, events.Idle, mustSession(t, f.svc, f.ref).Status.State)
	f.clock.Advance(2 * time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 2 }, time.Second, time.Millisecond)
}

func TestIdleReadsDoNotResetDeadline(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	f.clock.Advance(4 * time.Second)

	_, err := f.svc.GetSession(f.ref)
	require.NoError(t, err)
	_, err = f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
	require.NoError(t, err)
	subscription, err := f.svc.SubscribeEvents(f.ref)
	require.NoError(t, err)
	require.NoError(t, subscription.Close())

	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleSessionNonIdleStateDoesNotAutoClose(t *testing.T) {
	for _, state := range []events.SessionState{events.Running, events.RequiresAction} {
		t.Run(string(state), func(t *testing.T) {
			f := newIdleFixture(t, time.Second)
			f.driver.releaseClose()
			f.emitState(t, state)
			require.Eventually(t, func() bool {
				current, err := f.svc.GetSession(f.ref)
				return err == nil && current.Status.State == state
			}, time.Second, time.Millisecond)
			require.Eventually(t, func() bool { return f.clock.Active() == 0 }, time.Second, time.Millisecond)

			f.clock.Advance(time.Hour)
			select {
			case <-f.driver.closeEntered:
				t.Fatalf("%s Session was automatically closed", state)
			case <-time.After(50 * time.Millisecond):
			}
			require.Zero(t, f.driver.closes.Load())
		})
	}
}

func TestIdleSessionUnknownWithoutObservationDoesNotAutoClose(t *testing.T) {
	f := newIdleFixture(t, time.Second)
	f.driver.releaseClose()
	require.Eventually(t, func() bool {
		current, err := f.svc.GetSession(f.ref)
		return err == nil && current.Status.State == events.Unknown
	}, time.Second, time.Millisecond)
	require.Zero(t, f.clock.Active())

	f.clock.Advance(time.Hour)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("unknown Session was automatically closed")
	case <-time.After(50 * time.Millisecond):
	}
	require.Zero(t, f.driver.closes.Load())
}

func TestIdleBackgroundWorkMustDrainBeforeFullTimeout(t *testing.T) {
	for _, provider := range []struct {
		name string
		work []agent.BackgroundWork
	}{
		{"Claude", []agent.BackgroundWork{
			{Type: agent.BackgroundToolCall, ToolCallID: "shell", Title: "CI"},
			{Type: agent.BackgroundSubagent, SessionID: "child", Title: "Review"},
		}},
		{"Codex", []agent.BackgroundWork{
			{Type: agent.BackgroundTerminal, TerminalID: "one", Title: "CI"},
			{Type: agent.BackgroundTerminal, TerminalID: "two", Title: "Build"},
		}},
	} {
		t.Run(provider.name, func(t *testing.T) {
			f := newIdleFixture(t, time.Second)
			f.driver.releaseClose()
			f.waitIdle(t)
			subscription, err := f.svc.SubscribeEvents(f.ref)
			require.NoError(t, err)
			defer subscription.Close()

			for _, background := range [][]agent.BackgroundWork{provider.work, provider.work[1:], {}} {
				status := agent.SessionStatus{State: agent.StateIdle, Background: background}
				f.emitStatus(t, status)
				event, err := nextSubscription(subscription, t.Context())
				require.NoError(t, err)
				require.Equal(t, status, event.Payload().(events.StateUpdate).SessionStatus)
				require.False(t, event.Source().WorkTerminal())
				if len(background) != 0 {
					if provider.name == "Codex" {
						f.emitWork(t, events.ToolResult{
							ToolCallID: "old-command", Kind: events.ToolKindExecute, ToolName: "Bash",
							Provider: events.ToolProviderAgent, Status: "completed",
						}, "previous-turn", false)
						late, err := nextSubscription(subscription, t.Context())
						require.NoError(t, err)
						require.IsType(t, events.ToolResult{}, late.Payload())
					}
					require.Zero(t, f.clock.Active())
					f.clock.Advance(2 * time.Second)
					require.Zero(t, f.driver.closes.Load())
				}
			}
			f.clock.Advance(time.Second - time.Nanosecond)
			require.Zero(t, f.driver.closes.Load())
			f.clock.Advance(time.Nanosecond)
			require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
			f.clock.Advance(2 * time.Second)
			require.EqualValues(t, 1, f.driver.closes.Load())
		})
	}
}

func TestIdleQueuedBackgroundTransitionsRestartDeadline(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	f.clock.Advance(4 * time.Second)

	busy := agent.SessionStatus{
		State: agent.StateIdle,
		Background: []agent.BackgroundWork{
			{Type: agent.BackgroundTerminal, TerminalID: "a", Title: "CI"},
		},
	}
	free := agent.SessionStatus{State: agent.StateIdle}
	// Both transitions have already settled in the SDK when Service reads the
	// ordered notifications. emit flushes each notification through routing.
	f.driver.setStatus(busy)
	f.driver.setStatus(free)
	f.emit(t, events.StateUpdate{SessionStatus: busy, PreviousState: agent.StateIdle})
	f.emit(t, events.StateUpdate{SessionStatus: free, PreviousState: agent.StateIdle})

	f.clock.Advance(5*time.Second - time.Nanosecond)
	require.Equal(t, 1, f.clock.Active(), "the timer must still be armed just before the new deadline")
	require.Zero(t, f.driver.closes.Load())

	f.clock.Advance(time.Nanosecond)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleRechecksStatusBeforeRelease(t *testing.T) {
	f := newIdleFixture(t, time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)

	rechecked := make(chan struct{})
	f.driver.mu.Lock()
	reads := 0
	f.driver.statusRead = func(status agent.SessionStatus) agent.SessionStatus {
		reads++
		if reads == 3 {
			status.State = agent.StateRunning
		}
		if reads == 4 {
			close(rechecked)
		}
		return status
	}
	f.driver.mu.Unlock()

	f.clock.Advance(time.Second)
	select {
	case <-rechecked:
	case <-time.After(time.Second):
		t.Fatal("close did not recheck SDK state before release")
	}
	require.Zero(t, f.driver.closes.Load())
	f.driver.setStatus(agent.SessionStatus{State: agent.StateRunning})
	f.emit(t, events.StateUpdate{State: agent.StateIdle})
	require.Zero(t, f.clock.Active(), "stale idle event cannot arm a timer for a running attachment")
	f.clock.Advance(2 * time.Second)
	require.Zero(t, f.driver.closes.Load(), "stale idle event cannot close a running attachment")

	f.waitIdle(t)
	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleCancelWithoutWorkRestartsDeadline(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	f.clock.Advance(4 * time.Second)

	receipt, err := f.svc.Cancel(context.Background(), f.ref)
	require.NoError(t, err)
	require.Equal(t, "noActiveWork", receipt.Result)
	require.EqualValues(t, 1, f.driver.cancels.Load())
	require.Eventually(t, func() bool { return f.clock.Active() == 1 }, time.Second, time.Millisecond)

	f.clock.Advance(4 * time.Second)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("idle deadline was not reset by accepted cancel activity")
	case <-time.After(50 * time.Millisecond):
	}
	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleAcceptedPromptInvalidatesTimer(t *testing.T) {
	f := newIdleFixture(t, 5*time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	f.clock.Advance(4 * time.Second)

	promptDone := make(chan error, 1)
	go func() {
		_, err := f.svc.SendPrompt(context.Background(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("accepted")}})
		promptDone <- err
	}()
	select {
	case <-f.driver.promptEntered:
	case err := <-promptDone:
		t.Fatalf("prompt was not admitted: %v", err)
	case <-time.After(time.Second):
		t.Fatal("prompt was not admitted")
	}

	f.clock.Advance(5 * time.Second)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("idle close overtook an in-flight prompt")
	case <-time.After(50 * time.Millisecond):
	}
	receipt, err := f.svc.Cancel(t.Context(), f.ref)
	require.NoError(t, err)
	require.Equal(t, "noActiveWork", receipt.Result)
	f.driver.releasePrompt()
	require.NoError(t, <-promptDone)
	require.Zero(t, f.clock.Active(), "a control operation cannot authorize idle close before the admitted Prompt's next native state")
	require.Zero(t, f.driver.closes.Load())

	// An unrelated canceled operation or an ordinary stream event may not
	// turn the last known idle state into authorization to close after input.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answer := &workDispatchContext{Context: ctx, pauseAt: 3, paused: make(chan struct{}), resume: make(chan struct{})}
	resumeAnswer := sync.OnceFunc(func() { close(answer.resume) })
	t.Cleanup(resumeAnswer)
	answered := make(chan error, 1)
	go func() {
		_, err := f.svc.AnswerInteraction(answer, f.ref, "question", nil)
		answered <- err
	}()
	select {
	case <-answer.paused:
	case <-time.After(time.Second):
		t.Fatal("Answer did not reach the post-admission checkpoint")
	}
	cancel()
	resumeAnswer()
	require.ErrorIs(t, <-answered, context.Canceled)
	require.Zero(t, f.clock.Active(), "canceling unrelated work cannot use the stale pre-Prompt idle state")

	subscription, err := f.svc.SubscribeEvents(f.ref)
	require.NoError(t, err)
	defer subscription.Close()
	f.emit(t, events.AgentMessage{MessageID: "idle-test", Content: []events.ContentBlock{events.Text("follow-up output")}})
	select {
	case <-subscription.Events():
	case <-time.After(time.Second):
		t.Fatal("message was not published")
	}
	require.Zero(t, f.clock.Active(), "a message is not a state observation")

	f.emitState(t, events.Idle)
	require.Eventually(t, func() bool { return f.clock.Active() == 1 }, time.Second, time.Millisecond)
	f.clock.Advance(5 * time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdleNativeObservationAtPromptSettlement(t *testing.T) {
	for _, queuedBefore := range []bool{false, true} {
		name := "arrived during prompt"
		if queuedBefore {
			name = "queued before prompt"
		}
		t.Run(name, func(t *testing.T) {
			testIdleObservationAtPromptSettlement(t, queuedBefore)
		})
	}
}

func testIdleObservationAtPromptSettlement(t *testing.T, queuedBefore bool) {
	t.Helper()
	f := newIdleFixture(t, time.Second)
	f.driver.releaseClose()
	f.waitIdle(t)
	subscription, err := f.svc.SubscribeEvents(f.ref)
	require.NoError(t, err)
	defer subscription.Close()

	var releasePublication func()
	if queuedBefore {
		broadcast, err := f.svc.EventBroadcast(f.ref)
		require.NoError(t, err)
		entered := make(chan struct{})
		release := make(chan struct{})
		releasePublication = sync.OnceFunc(func() { close(release) })
		t.Cleanup(releasePublication)
		require.NoError(t, broadcast.AddHandler(&observingHandler{required: true, handle: func(e events.SessionEvent) error {
			if _, ok := e.Payload().(events.AgentMessage); ok {
				close(entered)
				<-release
			}
			return nil
		}}))
		f.emit(t, events.AgentMessage{MessageID: "idle-test", Content: []events.ContentBlock{events.Text("publication barrier")}})
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("required handler did not hold publication")
		}
		// The stream reader receives this StateUpdate while the delivery
		// owner is blocked in the earlier handler.
		f.emitState(t, events.Idle)
	}

	promptDone := make(chan error, 1)
	go func() {
		_, err := f.svc.SendPrompt(t.Context(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("accepted")}})
		promptDone <- err
	}()
	select {
	case <-f.driver.promptEntered:
	case <-time.After(time.Second):
		t.Fatal("Prompt did not reach the driver")
	}

	if queuedBefore {
		releasePublication()
		// The barrier message precedes the queued state in the subscription.
		select {
		case <-subscription.Events():
		case <-time.After(time.Second):
			t.Fatal("barrier message was not published")
		}
	} else {
		f.driver.setStatus(agent.SessionStatus{State: agent.StateIdle})
		f.emit(t, events.StateUpdate{State: agent.StateIdle})
	}
	select {
	case event := <-subscription.Events():
		require.IsType(t, events.StateUpdate{}, event.Payload())
	case <-time.After(time.Second):
		t.Fatal("idle state was not published")
	}
	require.Zero(t, f.clock.Active(), "the in-flight Prompt still holds admission")

	f.driver.releasePrompt()
	require.NoError(t, <-promptDone)
	if queuedBefore {
		require.Zero(t, f.clock.Active(), "an idle state queued before the Prompt cannot settle it")
		f.emitState(t, events.Idle)
		require.Eventually(t, func() bool { return f.clock.Active() == 1 }, time.Second, time.Millisecond)
	} else {
		require.Equal(t, 1, f.clock.Active(), "the new idle observation must schedule close at settlement")
	}
	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool { return f.driver.closes.Load() == 1 }, time.Second, time.Millisecond)
}

func TestIdlePromptUnknownRequiresExplicitRelease(t *testing.T) {
	for _, work := range []string{"earlier-turn", ""} {
		name := "tagged"
		if work == "" {
			name = "untagged"
		}
		t.Run(name, func(t *testing.T) {
			f := newIdleFixture(t, time.Second)
			f.driver.promptErr = &runtime.OperationError{Code: "outcome_unknown", Reason: "synthetic_native_submit"}
			f.driver.releaseClose()
			f.waitIdle(t)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			subscription, err := f.svc.SubscribeEvents(f.ref)
			require.NoError(t, err)
			defer subscription.Close()
			emitIdle := func() {
				t.Helper()
				idle := events.Idle
				f.driver.setStatus(agent.SessionStatus{State: idle})
				f.emitWork(t, events.StateUpdate{State: idle}, work, false)
				event, err := nextSubscription(subscription, ctx)
				require.NoError(t, err)
				require.IsType(t, events.StateUpdate{}, event.Payload())
			}

			promptDone := make(chan error, 1)
			go func() {
				_, err := f.svc.SendPrompt(t.Context(), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("uncertain")}})
				promptDone <- err
			}()
			select {
			case <-f.driver.promptEntered:
			case <-ctx.Done():
				t.Fatal("Prompt did not reach the native submit gate")
			}
			emitIdle()
			f.driver.releasePrompt()
			require.ErrorIs(t, <-promptDone, f.driver.promptErr)
			require.Zero(t, f.clock.Active(), "an unresolved Prompt must keep automatic close fenced")
			emitIdle()
			require.Zero(t, f.clock.Active(), "later state without settlement proof cannot lift the fence")
			f.clock.Advance(time.Hour)
			require.Zero(t, f.driver.closes.Load())

			_, err = f.svc.CloseSession(ctx, f.ref)
			require.NoError(t, err)
			f.driver.releaseResume()
			_, err = f.svc.ResumeSession(ctx, f.ref)
			require.NoError(t, err)
			f.waitIdle(t)
		})
	}
}

func TestIdleCloseFailureStaysClosingWithoutRetry(t *testing.T) {
	f := newIdleFixture(t, time.Second)
	f.driver.closeErrors = []error{errors.New("private close failure")}
	f.driver.releaseClose()
	f.waitIdle(t)

	f.clock.Advance(time.Second)
	require.Eventually(t, func() bool {
		current, err := f.svc.GetSession(f.ref)
		return err == nil && current.Status.State == "closing" && current.Status.Reason == "session_close_failed"
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 1, f.driver.closes.Load())

	select {
	case <-f.driver.closeEntered:
	default:
	}
	f.clock.Advance(time.Hour)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("failed automatic close was retried")
	case <-time.After(50 * time.Millisecond):
	}
	require.EqualValues(t, 1, f.driver.closes.Load())
	require.Equal(t, events.SessionState("closing"), mustSession(t, f.svc, f.ref).Status.State)
}

func TestIdleExpiryDoesNotDuplicateInFlightManualClose(t *testing.T) {
	f := newIdleFixture(t, time.Second)
	f.waitIdle(t)

	closed := make(chan error, 1)
	go func() {
		_, err := f.svc.CloseSession(context.Background(), f.ref)
		closed <- err
	}()
	select {
	case <-f.driver.closeEntered:
	case <-time.After(time.Second):
		t.Fatal("manual close did not enter the SDK")
	}

	f.clock.Advance(time.Hour)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("idle expiry dispatched a duplicate close")
	case <-time.After(50 * time.Millisecond):
	}
	require.EqualValues(t, 1, f.driver.closes.Load())

	f.driver.releaseClose()
	require.NoError(t, <-closed)
	require.Equal(t, events.SessionState("offline"), mustSession(t, f.svc, f.ref).Status.State)
	f.clock.Advance(time.Hour)
	require.EqualValues(t, 1, f.driver.closes.Load())
}

func TestRestartDoesNotCreateIdleTimersForHistoricalSessions(t *testing.T) {
	st := openTicket03Store(t)
	createTicket03Runtime(t, st, "agent", "stopped")
	createTicket03Session(t, st, "agent", "idle-history", events.Idle)
	createTicket03Session(t, st, "agent", "running-history", events.Running)

	clock := newManualClock()
	factory := &ticket03Factory{}
	svc := service.NewWithOptions(st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}), service.Options{
		SessionIdleTimeout: time.Second,
		Clock:              clock,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	require.NoError(t, svc.Prepare(context.Background()))
	require.Zero(t, factory.created.Load())
	require.Zero(t, clock.Active())

	clock.Advance(24 * time.Hour)
	require.Zero(t, clock.Active())
	require.Zero(t, factory.created.Load())
	for _, name := range []string{"idle-history", "running-history"} {
		current, err := svc.GetSession(resource.SessionRef{Namespace: "default", Name: name})
		require.NoError(t, err)
		require.Equal(t, events.Unknown, current.Status.State)
	}
}

type idleReplayDriver struct {
	idle   atomic.Bool
	pipe   *runtimefixture.Outputs
	mu     sync.Mutex
	source events.Source
	closes atomic.Int32
}

func (d *idleReplayDriver) SessionStatus(string, events.Source) agent.SessionStatus {
	if d.idle.Load() {
		return agent.SessionStatus{State: agent.StateIdle}
	}
	return agent.SessionStatus{State: agent.StateUnknown}
}

func (d *idleReplayDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*idleReplayDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *idleReplayDriver) Replay(ctx context.Context, id string, address runtime.Address, _ runtime.SessionSpec, loadID string) error {
	source := events.NewSource()
	d.mu.Lock()
	d.source = source
	d.mu.Unlock()
	resumed := &events.ResumedSession{SessionID: id, EffectiveTools: agent.EffectiveTools{Elicitation: false}}
	control := events.LoadControl{Namespace: address.Namespace, SessionName: address.SessionName, SessionID: id, Source: source, LoadID: loadID, Phase: "started", ResumedSession: resumed}
	if err := d.pipe.SendLoadControl(ctx, control); err != nil {
		return err
	}
	payload := events.ToolCall{ToolCallID: "old-tool", Kind: events.ToolKindExecute, ToolName: "Bash", Provider: events.ToolProviderAgent, Status: "in_progress", RawInput: map[string]any{"command": "old"}}
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   address.Namespace,
		SessionName: address.SessionName,
		SessionID:   id,
		Time:        time.Now(),
		ItemID:      "old-tool",
		Replay:      &events.ReplaySource{LoadID: loadID, NativeRecordID: "old-tool"},
	}, payload, source)
	if err != nil {
		return err
	}
	if err := d.pipe.Send(ctx, event); err != nil {
		return err
	}
	control.Phase = "native_completed"
	return d.pipe.SendLoadControl(ctx, control)
}
func (*idleReplayDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (d *idleReplayDriver) CloseSession(context.Context, string) error {
	d.closes.Add(1)
	return nil
}

func (d *idleReplayDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type idleReplayFactory struct{ driver *idleReplayDriver }

func (idleReplayFactory) Validate(runtime.Config) error { return nil }
func (f idleReplayFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func TestIdleHistoryReplayToolWorkDoesNotSuppressClose(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	clock := newManualClock()
	driver := &idleReplayDriver{pipe: runtimefixture.NewOutputs(64)}
	svc := service.NewWithOptions(st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": idleReplayFactory{driver: driver}}), service.Options{
		SessionIdleTimeout: time.Second,
		Clock:              clock,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)

	loaded, err := svc.LoadSession(context.Background(), resource.SessionLoad{
		Metadata:   resource.Metadata{Namespace: "one", Name: "imported"},
		RuntimeRef: "agent",
		Cwd:        "/remote",
		SessionID:  "native-idle",
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		current, getErr := svc.GetSession(resource.SessionRef{SessionID: "native-idle"})
		return getErr == nil && current.Status.HistoryLoad != nil && current.Status.HistoryLoad.Phase == "completed"
	}, time.Second, time.Millisecond)

	driver.mu.Lock()
	source := driver.source
	driver.mu.Unlock()
	state := events.Idle
	driver.idle.Store(true)
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   "one",
		SessionName: "imported",
		SessionID:   "native-idle",
		Time:        time.Now(),
	}, events.StateUpdate{State: state}, source)
	require.NoError(t, err)
	require.NoError(t, driver.pipe.Send(context.Background(), event))
	require.NoError(t, driver.pipe.Flush(context.Background()))
	require.Eventually(t, func() bool {
		current, getErr := svc.GetSession(resource.SessionRef{SessionID: "native-idle"})
		return getErr == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)

	clock.Advance(time.Second)
	ref := resource.SessionRef{SessionID: loaded.Session.Status.SessionID}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(1), driver.closes.Load())
		current, err := svc.GetSession(ref)
		if assert.NoError(c, err) {
			assert.Equal(c, events.SessionState("offline"), current.Status.State)
		}
	}, time.Second, time.Millisecond)
}

func TestZeroIdleTimeoutDisablesAutomaticClose(t *testing.T) {
	f := newIdleFixture(t, 0)
	f.driver.releaseClose()
	f.emitState(t, events.Idle)
	require.Eventually(t, func() bool {
		current, err := f.svc.GetSession(f.ref)
		return err == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	require.Zero(t, f.clock.Active())

	f.clock.Advance(24 * time.Hour)
	select {
	case <-f.driver.closeEntered:
		t.Fatal("zero idle timeout must disable automatic close")
	case <-time.After(50 * time.Millisecond):
	}
	require.Zero(t, f.driver.closes.Load())
}
