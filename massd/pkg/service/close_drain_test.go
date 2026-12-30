package service

import (
	"context"
	"errors"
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
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type drainTestProvider struct {
	agent.Core
	session        *drainTestNativeSession
	openEntered    chan struct{}
	openRelease    chan struct{}
	openOnce       sync.Once
	replayProvider bool
}

func (p *drainTestProvider) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (p *drainTestProvider) Stop(context.Context) error { return nil }
func (p *drainTestProvider) Wait(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (p *drainTestProvider) Open(ctx context.Context, _ agent.OpenOptions) (agent.Session, error) {
	if p.openEntered != nil {
		p.openOnce.Do(func() { close(p.openEntered) })
	}
	if p.openRelease != nil {
		select {
		case <-p.openRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return p.session, nil
}

func (p *drainTestProvider) ResumeWithReplay(ctx context.Context, _ agent.ResumeOptions) (agent.ReplaySession, error) {
	_, err := p.Open(ctx, agent.OpenOptions{})
	if err != nil {
		return nil, err
	}
	return p.session, nil
}

type drainTestNativeSession struct {
	agent.Session
	id             string
	events         chan agent.Event
	closed         chan struct{}
	eofGate        chan struct{}
	closeOnce      sync.Once
	closes         atomic.Int32
	closeErr       atomic.Pointer[error]
	waitGate       chan struct{}
	waitReturned   atomic.Bool
	keepStreamOpen atomic.Bool
}

func newDrainTestNativeSession(id string) *drainTestNativeSession {
	return &drainTestNativeSession{
		id:       id,
		events:   make(chan agent.Event, 4),
		closed:   make(chan struct{}),
		eofGate:  make(chan struct{}),
		waitGate: make(chan struct{}),
	}
}

func (s *drainTestNativeSession) ID() string { return s.id }
func (s *drainTestNativeSession) ReplaySource() agent.HistorySource {
	return agent.HistorySource{SessionID: s.id, Scope: agent.HistoryMainSession}
}
func (*drainTestNativeSession) Capabilities() agent.Capabilities     { return agent.Capabilities{} }
func (*drainTestNativeSession) EffectiveTools() agent.EffectiveTools { return agent.EffectiveTools{} }
func (s *drainTestNativeSession) Events() (agent.EventStream, error) { return s, nil }

func (s *drainTestNativeSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case ev := <-s.events:
		return ev, nil
	default:
	}
	if s.keepStreamOpen.Load() {
		select {
		case ev := <-s.events:
			return ev, nil
		case <-s.eofGate:
			return agent.Event{}, io.EOF
		case <-ctx.Done():
			return agent.Event{}, ctx.Err()
		}
	}
	select {
	case ev := <-s.events:
		return ev, nil
	case <-s.closed:
		return agent.Event{}, io.EOF
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func (s *drainTestNativeSession) Close(context.Context) error {
	s.closes.Add(1)
	if errPtr := s.closeErr.Load(); errPtr != nil && *errPtr != nil {
		return *errPtr
	}
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func (s *drainTestNativeSession) Wait(ctx context.Context) error {
	defer s.waitReturned.Store(true)
	if s.keepStreamOpen.Load() {
		select {
		case <-s.waitGate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-s.closed:
		return nil
	case <-s.waitGate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type ackBlockingStream struct {
	events.Stream
	gateReady chan struct{}
	ackGate   chan struct{}
	calls     atomic.Int32
}

func (s *ackBlockingStream) Next(ctx context.Context) (events.StreamItem, error) {
	if s.calls.Add(1) == 2 {
		close(s.gateReady)
		select {
		case <-s.ackGate:
		case <-ctx.Done():
			return events.StreamItem{}, ctx.Err()
		}
	}
	return s.Stream.Next(ctx)
}

type ackBlockingSession struct {
	runtime.Session
	stream *ackBlockingStream
}

func (s *ackBlockingSession) Events() events.Stream {
	if s.stream.Stream == nil {
		s.stream.Stream = s.Session.Events()
	}
	return s.stream
}

type ackBlockingCore struct {
	runtime.Core
	session *ackBlockingSession
}

func (c *ackBlockingCore) NewSession(address runtime.Address) runtime.Session {
	inner := c.Core.NewSession(address)
	if c.session != nil {
		c.session.Session = inner
		return c.session
	}
	return inner
}

type ackBlockingFactory struct {
	core runtime.Core
}

func (f ackBlockingFactory) Validate(runtime.Config) error { return nil }

func (ackBlockingFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f ackBlockingFactory) New(string, runtime.Config) (runtime.Core, error) { return f.core, nil }

func newDrainService(t *testing.T, core runtime.Core, expectCleanShutdown bool) (*Service, context.Context) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	svc := NewWithOptions(
		st.Meta, st.Events,
		runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"agent": ackBlockingFactory{core: core}}),
		Options{SessionIdleTimeout: DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := svc.Shutdown(ctx)
		if expectCleanShutdown {
			require.NoError(t, err)
		}
		require.NoError(t, st.Close())
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "agent", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	_, err = svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	return svc, t.Context()
}

func TestReleaseRetainsReleasingWhenFlushTimesOutOrCancelsAfterNativeClose(t *testing.T) {
	for _, tc := range []struct {
		name   string
		load   bool
		cancel bool
	}{
		{name: "close-flush-timeout"},
		{name: "close-flush-canceled", cancel: true},
		{name: "cancel-load-flush-timeout", load: true},
		{name: "cancel-load-flush-canceled", load: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "11111111-1111-4111-8111-111111111111"
			native := newDrainTestNativeSession(id)
			provider := &drainTestProvider{session: native, replayProvider: tc.load}
			relayCore := agentrelay.NewCore(provider, agentrelay.Options{
				Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil },
			})
			gateReady := make(chan struct{})
			ackGate := make(chan struct{})
			unblockAck := sync.OnceFunc(func() { close(ackGate) })
			defer unblockAck()

			wrappedCore := &ackBlockingCore{
				Core: relayCore,
				session: &ackBlockingSession{
					stream: &ackBlockingStream{gateReady: gateReady, ackGate: ackGate},
				},
			}
			svc, ctx := newDrainService(t, wrappedCore, true)
			var ref resource.SessionRef

			if tc.load {
				native.events <- agent.Event{
					EventID:   uuid.NewString(),
					SessionID: id,
					Time:      time.Now(),
					Payload:   agent.ReplayCompletedPayload{Verification: "replay boundary"},
				}
				loaded, err := svc.LoadSession(ctx, resource.SessionLoad{
					Metadata:   resource.Metadata{Namespace: "one", Name: "demo"},
					RuntimeRef: "agent", SessionID: id, Cwd: t.TempDir(),
				})
				require.NoError(t, err)
				ref.SessionID = loaded.Session.Status.SessionID
			} else {
				created, err := svc.CreateSession(ctx, resource.Session{
					Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				require.Equal(t, id, created.Status.NativeID)
				ref.SessionID = created.Status.SessionID
				native.events <- agent.Event{
					EventID:   uuid.NewString(),
					SessionID: id,
					Time:      time.Now(),
					ItemID:    "msg-1",
					Payload: agent.AgentMessage{
						MessageID: "msg-1",
						Content:   []agent.ContentBlock{{Text: &agent.ContentBlockText{Text: "hello"}}},
					},
				}
			}

			// Wait until Service.consume delivered item 1 (started control for load, or msg-1 for close)
			// and is blocked right before calling Next() to acknowledge its routing.
			select {
			case <-gateReady:
			case <-time.After(2 * time.Second):
				t.Fatal("consume did not reach route ack gate")
			}

			svc.mu.Lock()
			run := svc.runs["agent"]
			l := run.lanes[ref.SessionID]
			svc.mu.Unlock()

			if tc.load {
				l.load.mu.Lock()
				l.load.cleanupStarted = true
				l.load.mu.Unlock()
				<-l.load.done
				// Prevent auto-completion while ackGate blocks routing.
				l.load.mu.Lock()
				l.load.status.Phase = "canceled"
				l.load.status.Error = &runtime.OperationError{Code: "failed_precondition", Reason: "history_load_canceled", Message: "History load canceled"}
				l.load.mu.Unlock()
			}

			var attemptCtx context.Context
			var cancelAttempt context.CancelFunc
			if tc.cancel {
				attemptCtx, cancelAttempt = context.WithCancel(ctx)
				go func() {
					<-native.closed
					cancelAttempt()
				}()
			} else {
				attemptCtx, cancelAttempt = context.WithTimeout(ctx, 40*time.Millisecond)
			}
			defer cancelAttempt()

			var firstErr error
			if tc.load {
				firstErr = svc.cancelBoundHistoryLoad(attemptCtx, run, l)
			} else {
				_, firstErr = svc.closeResolvedSession(attemptCtx, l.session, nil, nil, nil, closeOnly)
			}
			require.Error(t, firstErr)
			require.EqualValues(t, 1, native.closes.Load(), "native release must succeed before Flush timeout/cancel")
			require.True(t, l.binding.releasing.Load(), "releasing must stay true after native close started")
			require.Eventually(t, native.waitReturned.Load, 2*time.Second, time.Millisecond, "native Wait terminal exit must arrive")

			// Unblock route acknowledgment so io.EOF is delivered to streamEnded.
			unblockAck()
			select {
			case <-l.binding.readerDone:
			case <-time.After(2 * time.Second):
				t.Fatal("readerDone did not close after unblocking ack")
			}

			svc.mu.Lock()
			laneErr := l.err
			streamErr := l.binding.streamErr
			processExited := l.processExited
			svc.mu.Unlock()
			require.NoError(t, laneErr, "normal EOF after native close must not trigger session_stream_unexpected_eof")
			require.NoError(t, streamErr)
			require.False(t, processExited, "normal Wait after native close must not trigger unexpected exit")

			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.NotEqual(t, sessionObservationLost, current.Status.Reason)

			// Retry completion without re-releasing the native session.
			if tc.load {
				require.NoError(t, svc.cancelBoundHistoryLoad(ctx, run, l))
				require.NoError(t, svc.drainLane(ctx, l))
				l.load.mu.Lock()
				l.load.status.CleanupCompleted = true
				l.load.cleanupStatusErr = svc.writeLoad(l)
				close(l.load.cleanupDone)
				l.load.mu.Unlock()
				closed, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
			} else {
				closed, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
				require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
			}
			require.EqualValues(t, 1, native.closes.Load(), "retry must not re-release native session")
		})
	}
}

func TestReleasePreCloseFailureSurfacesErrorAndPreservesUnexpectedExitDetection(t *testing.T) {
	for _, load := range []bool{false, true} {
		name := "close"
		if load {
			name = "cancel-load"
		}
		t.Run(name, func(t *testing.T) {
			const id = "22222222-2222-4222-8222-222222222222"
			native := newDrainTestNativeSession(id)
			native.keepStreamOpen.Store(true)
			closeErr := errors.New("real native close failure")
			var wrappedErr error = &agent.Error{Code: agent.ErrorUnavailable, Reason: "close_refused", Cause: closeErr}
			native.closeErr.Store(&wrappedErr)

			provider := &drainTestProvider{session: native, replayProvider: load}
			relayCore := agentrelay.NewCore(provider, agentrelay.Options{
				Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil },
			})
			var gateReady, ackGate chan struct{}
			var unblockAck func()
			var core runtime.Core = relayCore
			if load {
				gateReady = make(chan struct{})
				ackGate = make(chan struct{})
				unblockAck = sync.OnceFunc(func() { close(ackGate) })
				defer unblockAck()
				core = &ackBlockingCore{
					Core: relayCore,
					session: &ackBlockingSession{
						stream: &ackBlockingStream{gateReady: gateReady, ackGate: ackGate},
					},
				}
			}
			svc, ctx := newDrainService(t, core, false)
			var ref resource.SessionRef

			if load {
				native.events <- agent.Event{
					EventID:   uuid.NewString(),
					SessionID: id,
					Time:      time.Now(),
					Payload:   agent.ReplayCompletedPayload{Verification: "replay boundary"},
				}
				loaded, err := svc.LoadSession(ctx, resource.SessionLoad{
					Metadata:   resource.Metadata{Namespace: "one", Name: "demo"},
					RuntimeRef: "agent", SessionID: id, Cwd: t.TempDir(),
				})
				require.NoError(t, err)
				ref.SessionID = loaded.Session.Status.SessionID
				select {
				case <-gateReady:
				case <-time.After(2 * time.Second):
					t.Fatal("consume did not reach route ack gate")
				}
			} else {
				created, err := svc.CreateSession(ctx, resource.Session{
					Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				ref.SessionID = created.Status.SessionID
			}

			svc.mu.Lock()
			run := svc.runs["agent"]
			l := run.lanes[ref.SessionID]
			svc.mu.Unlock()

			if load {
				l.load.mu.Lock()
				l.load.cleanupStarted = true
				l.load.mu.Unlock()
				<-l.load.done
			}

			err := l.binding.release(ctx, load)
			require.ErrorIs(t, err, closeErr)
			require.NotErrorIs(t, err, runtime.ErrNativeCloseInitiated)
			require.False(t, l.binding.releasing.Load(), "pre-close failure must reset releasing to false")

			// Now simulate unexpected EOF and terminal exit while live.
			native.closeErr.Store(nil)
			close(native.eofGate)
			close(native.waitGate)
			if unblockAck != nil {
				unblockAck()
			}

			require.Eventually(t, func() bool {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				return l.err != nil
			}, 2*time.Second, time.Millisecond)
			svc.mu.Lock()
			laneErr := l.err
			svc.mu.Unlock()
			var opErr *runtime.OperationError
			require.ErrorAs(t, laneErr, &opErr)
			require.Equal(t, "session_stream_unexpected_eof", opErr.Reason)

			if load {
				l.load.mu.Lock()
				l.load.status.Phase = "failed"
				l.load.status.CleanupCompleted = true
				l.load.cleanupStatusErr = svc.writeLoad(l)
				close(l.load.cleanupDone)
				l.load.mu.Unlock()
				require.Eventually(t, func() bool {
					current, getErr := svc.GetSession(ref)
					return getErr == nil && current.Status.HistoryLoad != nil && current.Status.HistoryLoad.Phase == "failed" && current.Status.HistoryLoad.CleanupCompleted
				}, 2*time.Second, time.Millisecond)
			} else {
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					return l.processExited
				}, 2*time.Second, time.Millisecond, "unexpected exit after pre-close failure must trigger releaseExitedSession")
				require.Eventually(t, func() bool {
					current, getErr := svc.GetSession(ref)
					return getErr == nil && current.Status.State == "closing" && current.Status.Reason == sessionCloseFailed
				}, 2*time.Second, time.Millisecond)
			}
		})
	}

	for _, load := range []bool{false, true} {
		name := "pre-open-timeout-close"
		if load {
			name = "pre-open-timeout-cancel-load"
		}
		t.Run(name, func(t *testing.T) {
			const id = "33333333-3333-4333-8333-333333333333"
			native := newDrainTestNativeSession(id)
			provider := &drainTestProvider{
				session:        native,
				openEntered:    make(chan struct{}),
				openRelease:    make(chan struct{}),
				replayProvider: load,
			}
			unblockOpen := sync.OnceFunc(func() { close(provider.openRelease) })
			defer unblockOpen()
			relayCore := agentrelay.NewCore(provider, agentrelay.Options{
				Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil },
			})
			_, ctx := newDrainService(t, relayCore, true)
			session := relayCore.NewSession(runtime.Address{Namespace: "one", SessionName: "pending"})
			binding := &sessionBinding{Session: session, readerDone: make(chan struct{})}
			openDone := make(chan struct{})
			go func() {
				defer close(openDone)
				_, _ = session.Open(ctx, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: t.TempDir()}})
			}()
			<-provider.openEntered

			timeoutCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			defer cancel()
			err := binding.release(timeoutCtx, load)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, runtime.ErrNativeCloseInitiated)
			require.False(t, binding.releasing.Load(), "ctx.Err() before native close must reset releasing")

			unblockOpen()
			<-openDone
			require.NoError(t, binding.Close(ctx))
		})
	}
}

func (*drainTestNativeSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
