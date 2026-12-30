package componentintegration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

func TestNativeDeliveryBackpressure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		queued         int
		subscribe      bool
		mixed          bool
		businessPrefix bool
		closeEarly     bool
	}{
		{name: "zero", subscribe: true},
		{name: "128", queued: 128, subscribe: true},
		{name: "129", queued: 129, subscribe: true},
		{name: "129 unobserved", queued: 129},
		{name: "129 after business prefix", queued: 129, subscribe: true, businessPrefix: true},
		{name: "384 mixed", queued: 384, subscribe: true, mixed: true},
		{name: "384 mixed closing", queued: 384, subscribe: true, mixed: true, closeEarly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, st.Close()) })
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			entered := make(chan struct{})
			history := &nativeBackpressureHistory{EventStore: st.Events, entered: entered, gate: gate}
			driver := &overloadDriver{pipe: runtimefixture.NewOutputs(512), source: events.NewSource()}
			svc := service.NewWithOptions(st.Meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": overloadFactory{driver}}), service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			t.Cleanup(func() {
				release()
				cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
				defer stop()
				assert.NoError(t, svc.Shutdown(cleanup))
			})
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(ctx, "agent")
			require.NoError(t, err)
			created, err := svc.CreateSession(ctx, resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "slow"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			require.Eventually(t, func() bool {
				session, err := svc.GetSession(ref)
				return err == nil && session.Status.State == events.Idle
			}, time.Second, time.Millisecond)

			var sub *service.Subscription
			// Keep the fixture's subscriber current independently of scheduler speed.
			credits := make(chan struct{}, 32)
			if tc.subscribe {
				b, err := svc.EventBroadcast(ref)
				require.NoError(t, err)
				require.NoError(t, b.AddHandler(&observingHandler{handle: func(e events.SessionEvent) error {
					select {
					case credits <- struct{}{}:
						return nil
					case <-ctx.Done():
						return nil
					}
				}}))
				sub, err = svc.SubscribeEvents(ref)
				require.NoError(t, err)
				defer sub.Close()
			}

			pipe := driver.pipe.Session("one", "slow")
			var expected, facts []events.SessionEvent
			for i := 0; i <= tc.queued; i++ {
				base := events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: "slow", SessionID: "slow", Time: time.Now()}
				base.Native = &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(fmt.Sprintf(`{"index":%d}`, i))}
				var payload events.Payload = events.NativeEventPayload{Reason: agent.NativeEventConsumed}
				if i == 0 || tc.businessPrefix && i <= 128 || tc.mixed && (i == 64 || i == 129 || i == tc.queued) {
					base.ItemID = fmt.Sprintf("fact-%d", i)
					payload = events.AgentMessage{MessageID: base.ItemID, Content: []events.ContentBlock{events.Text(base.ItemID)}}
				}
				e, err := events.NewEvent(base, payload, driver.source)
				require.NoError(t, err)
				expected = append(expected, e)
				if e.Persistent() {
					facts = append(facts, e)
				}
				require.NoError(t, pipe.Send(ctx, e))
				if i == 0 {
					select {
					case <-entered:
					case <-ctx.Done():
						t.Fatal("first history append never entered the gate")
					}
				}
			}

			if tc.queued <= 128 {
				require.NoError(t, pipe.Flush(ctx))
			} else {
				probe, stop := context.WithTimeout(ctx, 100*time.Millisecond)
				err := pipe.Flush(probe)
				stop()
				require.ErrorIs(t, err, context.DeadlineExceeded, "routing advanced past 128 queued entries during the blocked WAL append")
			}
			require.Zero(t, driver.closed.Load(), "standalone observations triggered native Close")
			_, err = svc.Cancel(ctx, ref)
			require.NoError(t, err, "backpressure must leave native Cancel available")

			if tc.closeEarly {
				closeCtx, stop := context.WithCancel(ctx)
				closeResult := make(chan error, 1)
				go func() {
					_, err := svc.CloseSession(closeCtx, ref)
					closeResult <- err
				}()
				require.Eventually(t, func() bool {
					session, err := svc.GetSession(ref)
					return err == nil && session.Status.State == "closing"
				}, time.Second, time.Millisecond)
				stop()
				require.ErrorContains(t, <-closeResult, "lifecycle_wait_abandoned")
			}

			release()
			if sub != nil {
				for _, want := range expected {
					select {
					case got, ok := <-sub.Events():
						require.True(t, ok, "subscription ended early: %v", sub.Err())
						require.Equal(t, want.EventID, got.EventID)
						require.Equal(t, want.Native, got.Native)
						<-credits
					case <-ctx.Done():
						t.Fatalf("waiting for event %s: %v", want.EventID, ctx.Err())
					}
				}
			}
			require.NoError(t, pipe.Flush(ctx))
			if !tc.closeEarly {
				require.Zero(t, driver.closed.Load())
			}
			closed, err := svc.CloseSession(ctx, ref)
			require.NoError(t, err)
			require.EqualValues(t, "offline", closed.Status.State)
			require.EqualValues(t, 1, driver.closed.Load())
			if sub != nil {
				require.Empty(t, sub.Events(), "unexpected duplicate or diagnostic")
				require.NoError(t, sub.Err())
			}
			_, tail, err := st.Events.CommittedBounds(ref.SessionID, "")
			require.NoError(t, err)
			require.EqualValues(t, len(facts), tail)
			for i, want := range facts {
				got, err := st.Events.ReadCommitted(ref.SessionID, uint64(i+1))
				require.NoError(t, err)
				require.Equal(t, want.EventID, got.EventID)
				require.Equal(t, want.Payload(), got.Payload())
				require.Nil(t, got.Native)
			}
		})
	}
}

type nativeBackpressureHistory struct {
	service.EventStore
	once    sync.Once
	entered chan struct{}
	gate    <-chan struct{}
}

func (h *nativeBackpressureHistory) Append(id string, batch []events.SessionEvent) (*string, error) {
	h.once.Do(func() {
		close(h.entered)
		<-h.gate
	})
	return h.EventStore.Append(id, batch)
}
