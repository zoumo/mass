package componentintegration_test

import (
	"context"
	"io"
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
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type sharedTurnSDKCore struct {
	mu       sync.Mutex
	sessions []*sharedTurnSDKSession
	nextID   string
	initial  agent.SessionState
	stopped  chan struct{}
	stopOnce sync.Once
	opens    atomic.Int32
	resumes  atomic.Int32
}

func newSharedTurnSDKCore(sessionID string) *sharedTurnSDKCore {
	return &sharedTurnSDKCore{nextID: sessionID, stopped: make(chan struct{})}
}

func (*sharedTurnSDKCore) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (c *sharedTurnSDKCore) Open(context.Context, agent.OpenOptions) (agent.Session, error) {
	c.opens.Add(1)
	return c.newSession(), nil
}

func (c *sharedTurnSDKCore) Resume(_ context.Context, opts agent.ResumeOptions) (agent.Session, error) {
	c.resumes.Add(1)
	return c.newSessionWithID(opts.SessionID), nil
}

func (c *sharedTurnSDKCore) Stop(context.Context) error {
	c.stopOnce.Do(func() { close(c.stopped) })
	return nil
}

func (c *sharedTurnSDKCore) Wait(ctx context.Context) error {
	select {
	case <-c.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *sharedTurnSDKCore) newSession() *sharedTurnSDKSession {
	return c.newSessionWithID(c.nextID)
}

func (c *sharedTurnSDKCore) newSessionWithID(id string) *sharedTurnSDKSession {
	s := &sharedTurnSDKSession{
		id:      id,
		updates: make(chan agent.Event, 32),
		done:    make(chan struct{}),
		status:  agent.SessionStatus{State: c.initial},
	}
	c.mu.Lock()
	c.sessions = append(c.sessions, s)
	c.mu.Unlock()
	return s
}

func (c *sharedTurnSDKCore) latest() *sharedTurnSDKSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessions[len(c.sessions)-1]
}

type sharedTurnSDKSession struct {
	id             string
	updates        chan agent.Event
	done           chan struct{}
	closeOnce      sync.Once
	closes         atomic.Int32
	sendCount      atomic.Int32
	nextSubmission atomic.Value

	mu      sync.Mutex
	status  agent.SessionStatus
	pending []agent.Event
	checked chan struct{}
}

func (s *sharedTurnSDKSession) ID() string                         { return s.id }
func (*sharedTurnSDKSession) Capabilities() agent.Capabilities     { return agent.Capabilities{} }
func (*sharedTurnSDKSession) EffectiveTools() agent.EffectiveTools { return agent.EffectiveTools{} }
func (s *sharedTurnSDKSession) Events() (agent.EventStream, error) { return s, nil }
func (s *sharedTurnSDKSession) Interrupt(context.Context, agent.InterruptOptions) (agent.InterruptReceipt, error) {
	return agent.InterruptReceipt{Result: agent.InterruptNoActiveWork, Acceptance: agent.Acceptance{Sent: runtime.Bool(false)}}, nil
}

func (*sharedTurnSDKSession) Answer(context.Context, agent.InteractionRef, agent.Answer) (agent.InteractionReceipt, error) {
	return agent.InteractionReceipt{}, nil
}

func (*sharedTurnSDKSession) CancelBackground(context.Context, *agent.BackgroundCancel) error {
	return nil
}

func (s *sharedTurnSDKSession) StartOrSteer(context.Context, agent.Input) (agent.InputReceipt, error) {
	s.sendCount.Add(1)
	submission, _ := s.nextSubmission.Load().(string)
	if submission == "" {
		submission = "turn-x"
	}
	return agent.InputReceipt{
		Submission: submission,

		Result:     agent.InputApplied,
		Acceptance: agent.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)},
	}, nil
}

func (s *sharedTurnSDKSession) Status() agent.SessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.Clone()
}

func (s *sharedTurnSDKSession) PendingInteractions() ([]agent.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checked != nil {
		close(s.checked)
		s.checked = nil
	}
	return s.pending, nil
}

func (s *sharedTurnSDKSession) setStatus(state agent.SessionState) {
	s.mu.Lock()
	s.status = agent.SessionStatus{State: state}
	s.mu.Unlock()
}

func (s *sharedTurnSDKSession) emit(ev agent.Event) {
	s.updates <- ev
}

func (s *sharedTurnSDKSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case ev, ok := <-s.updates:
		if !ok {
			return agent.Event{}, io.EOF
		}
		return ev, nil
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func (s *sharedTurnSDKSession) Close(context.Context) error {
	s.closes.Add(1)
	s.closeOnce.Do(func() {
		close(s.updates)
		close(s.done)
	})
	return nil
}

func (s *sharedTurnSDKSession) Wait(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type sharedTurnCoreFactory struct {
	sdk *sharedTurnSDKCore
}

func (sharedTurnCoreFactory) Validate(runtime.Config) error            { return nil }
func (sharedTurnCoreFactory) ValidateInitialInput(runtime.Input) error { return nil }
func (f sharedTurnCoreFactory) New(string, runtime.Config) (runtime.Core, error) {
	return agentrelay.NewCore(f.sdk, agentrelay.Options{
		SharedConnection: true,
		Validate:         func(runtime.Input) error { return nil },
		Prepare:          func(runtime.SessionSpec, *agent.OpenOptions) error { return nil },
	}), nil
}

// sharedTurnInterceptCore wraps an agentrelay.Core so tests can inject
// out-of-band wrong-source or old-attachment events directly on the stream
// entering Service.consume while still exercising real agentrelay delivery.
type sharedTurnInterceptCore struct {
	inner    runtime.Core
	mu       sync.Mutex
	sessions []*sharedTurnInterceptSession
}

func (c *sharedTurnInterceptCore) Start(ctx context.Context) (agent.Capabilities, error) {
	return c.inner.Start(ctx)
}
func (c *sharedTurnInterceptCore) Stop(ctx context.Context) error { return c.inner.Stop(ctx) }
func (c *sharedTurnInterceptCore) Wait(ctx context.Context) error { return c.inner.Wait(ctx) }
func (c *sharedTurnInterceptCore) ValidateInitialInput(in runtime.Input) error {
	return c.inner.ValidateInitialInput(in)
}

func (c *sharedTurnInterceptCore) NewSession(addr runtime.Address) runtime.Session {
	s := &sharedTurnInterceptSession{
		Session: c.inner.NewSession(addr),
		merged:  events.NewEventPipe(64),
	}
	innerStream := s.Session.Events()
	go func() {
		for {
			item, err := innerStream.Next(context.Background())
			if err != nil {
				s.merged.End(err)
				return
			}
			if item.Control != nil {
				_ = s.merged.SendLoadControl(context.Background(), *item.Control)
			} else {
				_ = s.merged.Send(context.Background(), item.Event)
			}
		}
	}()
	c.mu.Lock()
	c.sessions = append(c.sessions, s)
	c.mu.Unlock()
	return s
}

type sharedTurnInterceptSession struct {
	runtime.Session
	merged *events.EventPipe
}

func (s *sharedTurnInterceptSession) Events() events.Stream { return s.merged }

type sharedTurnInterceptFactory struct {
	sdk  *sharedTurnSDKCore
	core *sharedTurnInterceptCore
}

func (*sharedTurnInterceptFactory) Validate(runtime.Config) error            { return nil }
func (*sharedTurnInterceptFactory) ValidateInitialInput(runtime.Input) error { return nil }
func (f *sharedTurnInterceptFactory) New(string, runtime.Config) (runtime.Core, error) {
	relay := agentrelay.NewCore(f.sdk, agentrelay.Options{
		SharedConnection: true,
		Validate:         func(runtime.Input) error { return nil },
		Prepare:          func(runtime.SessionSpec, *agent.OpenOptions) error { return nil },
	})
	f.core = &sharedTurnInterceptCore{inner: relay}
	return f.core, nil
}

func newSDKEvent(sessionID string, payload agent.Payload, itemID string) agent.Event {
	return agent.Event{
		EventID:   uuid.NewString(),
		SessionID: sessionID,
		Time:      time.Now().UTC(),
		ItemID:    itemID,
		Payload:   payload,
	}
}

func nextSubEvent(t *testing.T, sub *service.Subscription) events.SessionEvent {
	t.Helper()
	select {
	case ev, ok := <-sub.Events():
		require.True(t, ok, "subscription closed unexpectedly")
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for subscription event")
		return events.SessionEvent{}
	}
}

func assertNoSubEvent(t *testing.T, sub *service.Subscription, wait time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-sub.Events():
		if ok {
			t.Fatalf("unexpected subscription event: type=%s", ev.Type())
		}
		t.Fatal("subscription closed unexpectedly")
	case <-time.After(wait):
	}
}

func waitSessionState(t *testing.T, svc *service.Service, ref resource.SessionRef, want events.SessionState) {
	t.Helper()
	require.Eventually(t, func() bool {
		r, err := svc.GetSession(ref)
		return err == nil && r.Status.State == want
	}, time.Second, time.Millisecond)
}

func TestSharedTurnPropagationThroughAgentRelayAndService(t *testing.T) {
	const (
		sessionID   = "shared-thread-1"
		idleTimeout = 5 * time.Second
	)
	setup := func(t *testing.T, initial agent.SessionState) (*sharedTurnSDKCore, *manualClock, *service.Service, resource.SessionRef, *service.Subscription) {
		t.Helper()
		st, err := massdtest.OpenFileStores(t.TempDir(), false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, st.Close()) })
		clock := newManualClock()
		sdk := newSharedTurnSDKCore(sessionID)
		sdk.initial = initial
		svc := service.NewWithOptions(
			st.Meta,
			st.Events,
			runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": sharedTurnCoreFactory{sdk: sdk}}),
			service.Options{SessionIdleTimeout: idleTimeout, Clock: clock},
		)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, svc.Shutdown(ctx))
		})
		_, err = svc.CreateRuntime(resource.Runtime{
			Metadata: resource.Metadata{Name: "codex"},
			Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{}},
		})
		require.NoError(t, err)
		_, err = svc.StartRuntime(t.Context(), "codex")
		require.NoError(t, err)
		created, err := svc.CreateSession(t.Context(), resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: "shared"},
			Spec:     resource.SessionSpec{RuntimeRef: "codex", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		})
		require.NoError(t, err)
		require.Equal(t, initial, created.Status.State)
		ref := resource.SessionRef{SessionID: created.Status.SessionID}
		sub, err := svc.SubscribeEvents(ref)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sub.Close()) })
		return sdk, clock, svc, ref, sub
	}

	t.Run("open and resume without state notifications", func(t *testing.T) {
		sdk, clock, svc, ref, _ := setup(t, agent.StateIdle)
		require.Equal(t, events.Idle, mustSession(t, svc, ref).Status.State)
		require.Equal(t, 1, clock.Active())
		for _, state := range []agent.SessionState{agent.StateRunning, agent.StateRequiresAction} {
			_, err := svc.CloseSession(t.Context(), ref)
			require.NoError(t, err)
			sdk.initial = state
			resumed, err := svc.ResumeSession(t.Context(), ref)
			require.NoError(t, err)
			require.Equal(t, state, resumed.Status.State)
			require.Equal(t, state, mustSession(t, svc, ref).Status.State)
			require.Zero(t, clock.Active())
			sdk.latest().setStatus(agent.StateUnknown)
			require.Equal(t, events.Unknown, mustSession(t, svc, ref).Status.State)
			sdk.latest().setStatus(state)
			require.Equal(t, state, mustSession(t, svc, ref).Status.State)
		}
		sub, err := svc.SubscribeEvents(ref)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sub.Close()) })
		native := sdk.latest()
		for _, state := range []agent.SessionState{agent.StateIdle, agent.StateUnknown, agent.StateRunning} {
			native.setStatus(state)
			native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{State: state}, ""))
			for {
				event := nextSubEvent(t, sub)
				if coverage, ok := event.Payload().(events.HistoryCoverage); ok {
					require.Equal(t, "delivery_boundary_unverified", coverage.Reason)
					continue
				}
				require.Equal(t, state, event.Payload().(events.StateUpdate).State)
				break
			}
			waitSessionState(t, svc, ref, state)
		}
	})

	t.Run("idle requires a current snapshot during silent reconnect", func(t *testing.T) {
		sdk, _, svc, ref, sub := setup(t, agent.StateIdle)
		_, err := svc.CloseSession(t.Context(), ref)
		require.NoError(t, err)
		resumed, err := svc.ResumeSession(t.Context(), ref)
		require.NoError(t, err)
		require.Equal(t, events.Idle, resumed.Status.State)
		native := sdk.latest()

		// The SDK keeps its stream open during recovery. Returning to the
		// same state may produce no notification at all.
		native.setStatus(agent.StateUnknown)
		require.Equal(t, events.Unknown, mustSession(t, svc, ref).Status.State)
		native.setStatus(agent.StateIdle)
		require.Equal(t, events.Idle, mustSession(t, svc, ref).Status.State)

		// Suppress stale idle without publishing a snapshot ahead of the
		// corresponding event or using it to override a committed busy state.
		native.setStatus(agent.StateRunning)
		require.Equal(t, events.Unknown, mustSession(t, svc, ref).Status.State)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{State: agent.StateRunning}, ""))
		nextSubEvent(t, sub)
		native.setStatus(agent.StateIdle)
		require.Equal(t, events.Running, mustSession(t, svc, ref).Status.State)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{State: agent.StateIdle}, ""))
		nextSubEvent(t, sub)
		waitSessionState(t, svc, ref, events.Idle)
		native.setStatus(agent.StateUnknown)
		require.Equal(t, events.Unknown, mustSession(t, svc, ref).Status.State)
	})

	t.Run("idle expiry rechecks requests before their notification arrives", func(t *testing.T) {
		sdk, clock, svc, ref, sub := setup(t, agent.StateIdle)
		native := sdk.latest()
		checked := make(chan struct{})
		native.mu.Lock()
		native.pending = []agent.Event{newSDKEvent(sessionID, agent.InteractionRequestedPayload{
			Interaction: "pending", Blocking: false,
			Request: agent.InteractionRequest{Kind: agent.InteractionForm, Message: "Question", RequestedSchema: map[string]any{"type": "object"}},
		}, "")}
		native.checked = checked
		native.mu.Unlock()
		clock.Advance(idleTimeout)
		select {
		case <-checked:
		case <-time.After(time.Second):
			t.Fatal("idle expiry skipped the pending request snapshot")
		}
		native.mu.Lock()
		native.pending = nil
		native.mu.Unlock()
		native.emit(newSDKEvent(sessionID, agent.InteractionClosedPayload{Interaction: "pending", Outcome: agent.InteractionAnswered}, ""))
		nextSubEvent(t, sub)
		require.Zero(t, native.closes.Load())
		require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
		clock.Advance(idleTimeout)
		waitSessionState(t, svc, ref, "offline")
	})

	t.Run("all pending child requests interrupt an idle root deadline", func(t *testing.T) {
		sdk, clock, svc, ref, sub := setup(t, agent.StateUnknown)
		native := sdk.latest()
		native.setStatus(agent.StateIdle)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{State: agent.StateIdle}, ""))
		nextSubEvent(t, sub)
		require.Equal(t, 1, clock.Active())
		clock.Advance(idleTimeout - time.Second)
		for _, ref := range []agent.InteractionRef{"one", "two"} {
			request := newSDKEvent(sessionID, agent.InteractionRequestedPayload{
				Interaction: ref, Blocking: ref == "one",
				Request: agent.InteractionRequest{Kind: agent.InteractionForm, Message: "Question", RequestedSchema: map[string]any{"type": "object"}},
			}, "")
			request.Meta = map[string]any{"sourceThreadId": "child", "parentThreadId": sessionID}
			native.emit(request)
			require.Equal(t, string(agent.EventInteractionRequested), nextSubEvent(t, sub).Type())
		}
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{State: agent.StateIdle}, ""))
		nextSubEvent(t, sub)
		native.emit(newSDKEvent(sessionID, agent.InteractionClosedPayload{Interaction: "one", Outcome: agent.InteractionAnswered}, ""))
		nextSubEvent(t, sub)
		require.Zero(t, clock.Active())
		clock.Advance(2 * idleTimeout)
		require.Zero(t, native.closes.Load())
		require.Equal(t, events.Idle, mustSession(t, svc, ref).Status.State)
		native.emit(newSDKEvent(sessionID, agent.InteractionClosedPayload{Interaction: "two", Outcome: agent.InteractionAnswered}, ""))
		nextSubEvent(t, sub)
		require.Equal(t, 1, clock.Active())
		clock.Advance(idleTimeout - time.Second)
		require.Zero(t, native.closes.Load())
		clock.Advance(time.Second)
		waitSessionState(t, svc, ref, "offline")
	})

	t.Run("never submitted external turn Y", func(t *testing.T) {
		sdk, clock, svc, ref, sub := setup(t, agent.StateUnknown)
		native := sdk.latest()

		// Initial idle arms idle timer (deadline D1 = 5s).
		native.setStatus(agent.StateIdle)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateUnknown,
			State:         agent.StateIdle,
		}, ""))
		ev0 := nextSubEvent(t, sub)
		require.Equal(t, string(agent.EventSessionStateUpdate), ev0.Type())
		require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
		waitSessionState(t, svc, ref, events.Idle)

		clock.Advance(4 * time.Second)
		require.Equal(t, 1, clock.Active())

		// External client starts Y: deltas arrive before the root becomes active.
		native.emit(newSDKEvent(sessionID, agent.MessageChunk{
			MessageID: "msg-y", Content: []agent.ContentBlock{events.Text("delta-1")},
		}, uuid.NewString()))
		native.emit(newSDKEvent(sessionID, agent.MessageChunk{
			MessageID: "msg-y", Content: []agent.ContentBlock{events.Text("delta-2")},
		}, uuid.NewString()))

		ev1 := nextSubEvent(t, sub)
		ev2 := nextSubEvent(t, sub)
		require.Equal(t, string(agent.EventAgentMessageChunk), ev1.Type())
		require.Equal(t, "delta-1", ev1.Payload().(events.MessageChunk).Content[0].Text.Text)
		require.Equal(t, string(agent.EventAgentMessageChunk), ev2.Type())
		require.Equal(t, "delta-2", ev2.Payload().(events.MessageChunk).Content[0].Text.Text)
		// Deltas alone do not invalidate the old idle deadline.
		require.Equal(t, 1, clock.Active())

		// The native active status invalidates the old idle deadline D1.
		native.setStatus(agent.StateRunning)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateIdle,
			State:         agent.StateRunning,
		}, ""))
		ev3 := nextSubEvent(t, sub)
		require.Equal(t, string(agent.EventSessionStateUpdate), ev3.Type())
		require.Equal(t, events.Running, ev3.Payload().(events.StateUpdate).State)
		require.Eventually(t, func() bool { return clock.Active() == 0 }, time.Second, time.Millisecond)
		waitSessionState(t, svc, ref, events.Running)

		// Advancing well past old D1 does not close Y.
		clock.Advance(2 * idleTimeout)
		require.Zero(t, native.closes.Load())
		require.Eventually(t, func() bool {
			r, err := svc.GetSession(ref)
			return err == nil && r.Status.State == events.Running
		}, time.Second, time.Millisecond)

		// Y emits its final chunk and complete message before the root reports idle.
		native.emit(newSDKEvent(sessionID, agent.MessageChunk{
			MessageID: "msg-y", Content: []agent.ContentBlock{events.Text("delta-3")},
		}, uuid.NewString()))
		native.emit(newSDKEvent(sessionID, agent.AgentMessage{
			MessageID: "msg-y", Content: []agent.ContentBlock{events.Text("delta-1delta-2delta-3")},
		}, uuid.NewString()))
		native.setStatus(agent.StateIdle)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateRunning,
			State:         agent.StateIdle,
			StopReason:    "completed",
		}, ""))

		ev4 := nextSubEvent(t, sub)
		ev5 := nextSubEvent(t, sub)
		ev6 := nextSubEvent(t, sub)
		require.Equal(t, string(agent.EventAgentMessageChunk), ev4.Type())
		require.Equal(t, "delta-3", ev4.Payload().(events.MessageChunk).Content[0].Text.Text)
		require.Equal(t, string(agent.EventAgentMessage), ev5.Type())
		require.Equal(t, string(agent.EventSessionStateUpdate), ev6.Type())
		require.Equal(t, events.Idle, ev6.Payload().(events.StateUpdate).State)

		// Full idle timeout after Y completes reaps the Session without stopping Runtime.
		require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
		waitSessionState(t, svc, ref, events.Idle)
		clock.Advance(4 * time.Second)
		require.Zero(t, native.closes.Load())
		clock.Advance(time.Second)
		require.Eventually(t, func() bool {
			r, err := svc.GetSession(ref)
			return err == nil && r.Status.State == "offline"
		}, time.Second, time.Millisecond)
		require.EqualValues(t, 1, native.closes.Load())
		require.EqualValues(t, 0, native.sendCount.Load())
		rt, err := svc.GetRuntime("codex")
		require.NoError(t, err)
		require.Equal(t, "running", rt.Status.State)
		t.Logf("events=[%s, %s(delta-1), %s(delta-2), %s(turn-y active), %s(delta-3), %s, %s(turn-y terminal)] sends=%d",
			ev0.Type(), ev1.Type(), ev2.Type(), ev3.Type(), ev4.Type(), ev5.Type(), ev6.Type(), native.sendCount.Load())
	})

	t.Run("after X idle external Y started and late X completion cannot reap Y", func(t *testing.T) {
		sdk, clock, svc, ref, sub := setup(t, agent.StateUnknown)
		native := sdk.latest()
		native.nextSubmission.Store("turn-x")

		// Local prompt X submitted once.
		receipt, err := svc.SendPrompt(t.Context(), ref, runtime.Input{Content: []events.ContentBlock{events.Text("local X")}})
		require.NoError(t, err)
		require.Equal(t, agent.InputApplied, receipt.Result)
		require.EqualValues(t, 1, native.sendCount.Load())

		// X starts, then thread reports idle (X retired-idled, idle timer armed).
		native.setStatus(agent.StateRunning)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateUnknown,
			State:         agent.StateRunning,
		}, ""))
		evXStart := nextSubEvent(t, sub)
		require.Equal(t, events.Running, evXStart.Payload().(events.StateUpdate).State)

		native.setStatus(agent.StateIdle)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateRunning,
			State:         agent.StateIdle,
		}, ""))
		evXIdle := nextSubEvent(t, sub)
		require.Equal(t, events.Idle, evXIdle.Payload().(events.StateUpdate).State)
		require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
		waitSessionState(t, svc, ref, events.Idle)

		// Advance 4s into X's idle deadline.
		clock.Advance(4 * time.Second)

		// External client starts Y: a delta precedes the active status that invalidates X's idle deadline.
		native.emit(newSDKEvent(sessionID, agent.MessageChunk{
			MessageID: "msg-y2", Content: []agent.ContentBlock{events.Text("y-before-start")},
		}, uuid.NewString()))
		evYDelta := nextSubEvent(t, sub)
		require.Equal(t, string(agent.EventAgentMessageChunk), evYDelta.Type())
		require.Equal(t, "y-before-start", evYDelta.Payload().(events.MessageChunk).Content[0].Text.Text)
		require.Equal(t, 1, clock.Active())

		native.setStatus(agent.StateRunning)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateIdle,
			State:         agent.StateRunning,
		}, ""))
		evYStart := nextSubEvent(t, sub)
		require.Equal(t, events.Running, evYStart.Payload().(events.StateUpdate).State)
		require.Eventually(t, func() bool { return clock.Active() == 0 }, time.Second, time.Millisecond)
		waitSessionState(t, svc, ref, events.Running)

		// Past X's original idle deadline -> Y stays live.
		clock.Advance(2 * time.Second)
		require.Zero(t, native.closes.Load())

		// X's late turn/completed arrives while Y is active: foreground remains running, Y cannot be reaped.
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateRunning,
			State:         agent.StateRunning,
			StopReason:    "completed",
		}, ""))
		evXTerminal := nextSubEvent(t, sub)
		require.Equal(t, events.Running, evXTerminal.Payload().(events.StateUpdate).State)
		require.Equal(t, 0, clock.Active())

		clock.Advance(2 * idleTimeout)
		require.Zero(t, native.closes.Load())
		current := mustSession(t, svc, ref)
		require.Equal(t, events.Running, current.Status.State)

		// Y completes -> session becomes idle and is reaped after full idleTimeout.
		native.setStatus(agent.StateIdle)
		native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
			PreviousState: agent.StateRunning,
			State:         agent.StateIdle,
			StopReason:    "completed",
		}, ""))
		evYTerminal := nextSubEvent(t, sub)
		require.Equal(t, events.Idle, evYTerminal.Payload().(events.StateUpdate).State)
		require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
		waitSessionState(t, svc, ref, events.Idle)

		clock.Advance(4 * time.Second)
		require.Zero(t, native.closes.Load())
		clock.Advance(time.Second)
		require.Eventually(t, func() bool {
			r, err := svc.GetSession(ref)
			return err == nil && r.Status.State == "offline"
		}, time.Second, time.Millisecond)
		require.EqualValues(t, 1, native.closes.Load())
		require.EqualValues(t, 1, native.sendCount.Load())
		t.Logf("events=[turn-x active, turn-x inactive, turn-y delta, turn-y active, turn-x terminal(running), turn-y terminal(idle)] sends=%d",
			native.sendCount.Load())
	})
}

func TestSharedTurnWrongSourceAndOldAttachmentIsolation(t *testing.T) {
	const (
		sessionID   = "shared-isolated-1"
		idleTimeout = 5 * time.Second
	)
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	clock := newManualClock()
	sdk := newSharedTurnSDKCore(sessionID)
	factory := &sharedTurnInterceptFactory{sdk: sdk}
	svc := service.NewWithOptions(
		st.Meta,
		st.Events,
		runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": factory}),
		service.Options{SessionIdleTimeout: idleTimeout, Clock: clock},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "codex"},
		Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	_, err = svc.StartRuntime(t.Context(), "codex")
	require.NoError(t, err)
	created, err := svc.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "isolated"},
		Spec:     resource.SessionSpec{RuntimeRef: "codex", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	sub, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })

	att1Native := sdk.latest()
	factory.core.mu.Lock()
	att1Intercept := factory.core.sessions[0]
	factory.core.mu.Unlock()

	// Attachment 1 starts idle -> timer armed.
	att1Native.setStatus(agent.StateIdle)
	att1Native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
		PreviousState: agent.StateUnknown,
		State:         agent.StateIdle,
	}, ""))
	_ = nextSubEvent(t, sub)
	require.Eventually(t, func() bool {
		r, getErr := svc.GetSession(ref)
		return getErr == nil && r.Status.State == events.Idle && clock.Active() == 1
	}, time.Second, time.Millisecond)

	// Inject wrong-source (different run token) and wrong-session events onto Attachment 1's stream.
	wrongSource := events.NewSource()
	wrongRunRunning, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "one", SessionName: "isolated", SessionID: sessionID,
		Time: time.Now().UTC(),
	}, events.StateUpdate{PreviousState: events.Idle, State: events.Running}, wrongSource)
	require.NoError(t, err)
	wrongSessionEvent, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "one", SessionName: "other", SessionID: "other-thread",
		Time: time.Now().UTC(),
	}, events.StateUpdate{PreviousState: events.Idle, State: events.Running}, wrongSource)
	require.NoError(t, err)
	require.NoError(t, att1Intercept.merged.Send(t.Context(), wrongRunRunning))
	require.NoError(t, att1Intercept.merged.Send(t.Context(), wrongSessionEvent))
	require.NoError(t, att1Intercept.merged.Flush(t.Context()))

	assertNoSubEvent(t, sub, 100*time.Millisecond)
	require.Equal(t, events.Idle, mustSession(t, svc, ref).Status.State)
	require.Equal(t, 1, clock.Active(), "wrong-source running must not invalidate idle timer")

	// Close Attachment 1 and explicitly resume -> Attachment 2 with zero implicit sends.
	closed, err := svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)

	resumed, err := svc.ResumeSessionWithOptions(t.Context(), ref, resource.SessionResume{})
	require.NoError(t, err)
	require.Equal(t, ref.SessionID, resumed.Session.Status.SessionID)
	require.Equal(t, sessionID, resumed.Session.Status.NativeID)
	coverage, ok := nextSubEvent(t, sub).Payload().(events.HistoryCoverage)
	require.True(t, ok)
	require.Equal(t, "delivery_boundary_unverified", coverage.Reason)
	att2Native := sdk.latest()
	require.NotSame(t, att1Native, att2Native)
	require.Zero(t, att1Native.sendCount.Load())
	require.Zero(t, att2Native.sendCount.Load(), "resume must never implicitly resend")

	// Attachment 2 observes active external Turn Y.
	att2Native.setStatus(agent.StateRunning)
	att2Native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
		PreviousState: agent.StateIdle,
		State:         agent.StateRunning,
	}, ""))
	evY2Start := nextSubEvent(t, sub)
	require.Equal(t, events.Running, evY2Start.Payload().(events.StateUpdate).State)
	require.Eventually(t, func() bool {
		r, getErr := svc.GetSession(ref)
		return getErr == nil && r.Status.State == events.Running
	}, time.Second, time.Millisecond)

	// Late events from old Attachment 1 cannot reach subscribers, alter state, or arm idle timer.
	staleIdle, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "one", SessionName: "isolated", SessionID: sessionID,
		Time: time.Now().UTC(),
	}, events.StateUpdate{PreviousState: events.Running, State: events.Idle}, wrongSource)
	require.NoError(t, err)
	staleDelta, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "one", SessionName: "isolated", SessionID: sessionID,
		Time: time.Now().UTC(), ItemID: uuid.NewString(),
	}, events.MessageChunk{MessageID: "old-msg", Content: []events.ContentBlock{events.Text("stale")}}, wrongSource)
	require.NoError(t, err)
	_ = att1Intercept.merged.Send(t.Context(), staleDelta)
	_ = att1Intercept.merged.Send(t.Context(), staleIdle)

	assertNoSubEvent(t, sub, 100*time.Millisecond)
	require.Equal(t, 0, clock.Active())
	clock.Advance(2 * idleTimeout)
	require.Zero(t, att2Native.closes.Load())
	require.Equal(t, events.Running, mustSession(t, svc, ref).Status.State)

	// Attachment 2 completes Y -> arms timer -> reaps cleanly after full timeout.
	att2Native.setStatus(agent.StateIdle)
	att2Native.emit(newSDKEvent(sessionID, agent.StateUpdatePayload{
		PreviousState: agent.StateRunning,
		State:         agent.StateIdle,
		StopReason:    "completed",
	}, ""))
	evY2End := nextSubEvent(t, sub)
	require.Equal(t, events.Idle, evY2End.Payload().(events.StateUpdate).State)
	require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
	waitSessionState(t, svc, ref, events.Idle)

	clock.Advance(idleTimeout)
	require.Eventually(t, func() bool {
		r, getErr := svc.GetSession(ref)
		return getErr == nil && r.Status.State == "offline"
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 1, att2Native.closes.Load())

	// Also verify agentrelay rejects a mismatched SDK SessionID directly without forwarding it.
	t.Run("agentrelay rejects mismatched session id", func(t *testing.T) {
		st2, err := massdtest.OpenFileStores(t.TempDir(), false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, st2.Close()) })
		sdk2 := newSharedTurnSDKCore("shared-id-check")
		svc2 := service.NewWithOptions(
			st2.Meta,
			st2.Events,
			runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": sharedTurnCoreFactory{sdk: sdk2}}),
			service.Options{SessionIdleTimeout: idleTimeout, Clock: newManualClock()},
		)
		_, err = svc2.CreateRuntime(resource.Runtime{
			Metadata: resource.Metadata{Name: "codex"},
			Spec:     resource.RuntimeSpec{Type: "codex", Config: runtime.Config{}},
		})
		require.NoError(t, err)
		_, err = svc2.StartRuntime(t.Context(), "codex")
		require.NoError(t, err)
		created2, err := svc2.CreateSession(t.Context(), resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: "mismatch"},
			Spec:     resource.SessionSpec{RuntimeRef: "codex", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		})
		require.NoError(t, err)
		ref2 := resource.SessionRef{SessionID: created2.Status.SessionID}
		sub2, err := svc2.SubscribeEvents(ref2)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sub2.Close()) })

		sdk2.latest().emit(newSDKEvent("wrong-thread-id", agent.MessageChunk{
			MessageID: "spoof", Content: []agent.ContentBlock{events.Text("must not forward")},
		}, uuid.NewString()))
		coverage, ok := nextSubEvent(t, sub2).Payload().(events.HistoryCoverage)
		require.True(t, ok)
		require.Equal(t, "observation_interrupted", coverage.Reason)
		assertNoSubEvent(t, sub2, 150*time.Millisecond)
		require.Eventually(t, func() bool {
			r, getErr := svc2.GetSession(ref2)
			return getErr == nil && r.Status.State == events.Unknown && r.Status.Reason == "session_observation_lost"
		}, time.Second, time.Millisecond)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = svc2.Shutdown(shutdownCtx)
		require.ErrorContains(t, err, "agent event session identity mismatch")
	})
}
