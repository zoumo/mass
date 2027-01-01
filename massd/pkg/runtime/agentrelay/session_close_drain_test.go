package agentrelay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestCloseRetainsNativeCloseInitiatedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait func(context.Context) (context.Context, func())
	}{
		{
			name: "close-flush-timeout",
			wait: func(parent context.Context) (context.Context, func()) {
				return context.WithTimeout(parent, 20*time.Millisecond)
			},
		},
		{
			name: "close-flush-canceled",
			wait: func(parent context.Context) (context.Context, func()) {
				ctx, cancel := context.WithCancel(parent)
				cancel()
				return ctx, func() {}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native := &closeStageReceiver{receiving: make(chan struct{}), release: make(chan struct{})}
			provider := &lifecycleProvider{}
			core := NewCore(provider, Options{})
			core.started = true
			pipe := events.NewEventPipe(2)
			target := heldSession(core, native)
			target.pipe = pipe

			var err error
			target.relay, err = Start(t.Context(), Config{
				Session: native, Address: target.address, ExpectedEOF: target.closing.Load, Sink: pipe.Send,
			})
			require.NoError(t, err)
			t.Cleanup(func() {
				target.relay.Close()
				<-target.relay.Done()
			})
			select {
			case <-native.receiving:
			case <-time.After(time.Second):
				t.Fatal("relay did not reach receive gate")
			}
			close(native.release)
			<-target.relay.Done()

			// Enqueue and deliver one item without acknowledging its routing via a second Next.
			fact, err := events.NewEvent(events.EventBase{
				EventID: "9f4d48e0-8c33-4f2c-bfac-343b6d2a2cd3", Namespace: "one", SessionName: "test", SessionID: "native", Time: time.Now(),
			}, events.SessionError{Reason: "fixture", Message: "held event"}, target.source)
			require.NoError(t, err)
			require.NoError(t, pipe.Send(t.Context(), fact))
			_, err = pipe.Next(t.Context())
			require.NoError(t, err)
			require.False(t, target.NativeCloseInitiated())

			attemptCtx, cancel := tc.wait(t.Context())
			defer cancel()
			err = target.Close(attemptCtx)
			require.ErrorIs(t, err, attemptCtx.Err())
			require.NotErrorIs(t, err, runtime.ErrResourcesReleased)
			require.True(t, target.NativeCloseInitiated())
			require.Equal(t, 1, native.closes)
			require.True(t, target.owned)

			ackCtx, stopAck := context.WithCancel(t.Context())
			stopAck()
			_, err = pipe.Next(ackCtx)
			require.ErrorIs(t, err, context.Canceled)

			require.NoError(t, target.Close(t.Context()))
			require.Equal(t, 1, native.closes)
			require.False(t, target.owned)
			require.NoError(t, core.Stop(t.Context()))
		})
	}
}

func TestPreCloseFailuresDoNotReportNativeCloseInitiated(t *testing.T) {
	t.Run("before-open-completes", func(t *testing.T) {
		core := NewCore(&lifecycleProvider{}, Options{})
		core.started = true
		session := core.NewSession(runtime.Address{Namespace: "one", SessionName: "pending"}).(*Session)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, session.Close(ctx), context.Canceled)
		require.False(t, session.NativeCloseInitiated())
	})

	t.Run("native-close-error", func(t *testing.T) {
		realErr := errors.New("native close refused")
		native := &closeResultSession{err: &agent.Error{Code: agent.ErrorUnavailable, Reason: "close_refused", Cause: realErr}}
		core := NewCore(&lifecycleProvider{}, Options{})
		core.started = true
		session := heldSession(core, native)

		err := session.Close(t.Context())
		require.ErrorIs(t, err, realErr)
		require.False(t, session.NativeCloseInitiated())
	})
}
