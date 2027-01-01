package service

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type absentDeliverySession struct{ metastore.MetaStore }

func (absentDeliverySession) GetSession(resource.SessionRef) (resource.Session, error) {
	return resource.Session{}, errors.New("test lane has no persisted Session")
}

func TestDeliveryAccountingAfterDequeue(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "business only"
		if mixed {
			name = "native refills available slot"
		}
		t.Run(name, func(t *testing.T) {
			svc := &Service{meta: absentDeliverySession{}}
			binding := &sessionBinding{readerDone: make(chan struct{})}
			binding.releasing.Store(true)
			source := events.NewSource()
			session := resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "original"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent"},
				Status:   resource.SessionStatus{SessionID: "00000000-0000-4000-8000-000000000001", NativeID: "thread-original"},
			}
			binding.sessionID = session.Status.SessionID
			l := &lane{binding: binding, source: source, session: session, queue: newDeliveryQueue(laneRetentionCapacity)}
			run := &runBinding{lanes: map[string]*lane{session.Status.SessionID: l}}
			newEvent := func(native bool) events.SessionEvent {
				base := events.EventBase{
					EventID: uuid.NewString(), Namespace: session.Metadata.Namespace,
					SessionName: session.Metadata.Name, SessionID: session.Status.NativeID, Time: time.Now(),
				}
				var payload events.Payload = events.SessionError{Reason: "fixture", Message: "business"}
				if native {
					base.Native = &agent.NativeEvent{AgentType: "codex", Raw: json.RawMessage(`{"fixture":null}`)}
					payload = events.NativeEventPayload{Reason: agent.NativeEventConsumed}
				}
				e, err := events.NewEvent(base, payload, source)
				require.NoError(t, err)
				return e
			}
			var want []string
			for range queueCapacity {
				e := newEvent(false)
				l.queue.push(svc.admitDeliveryLocked(l, events.StreamItem{Event: e}))
				want = append(want, e.EventID)
			}

			// Hold the worker after taking the head and before processing it.
			svc.mu.Lock()
			head, ok := l.queue.take()
			svc.mu.Unlock()
			require.True(t, ok)
			pipe := events.NewEventPipe(2)
			if mixed {
				native := newEvent(true)
				require.NoError(t, pipe.Send(t.Context(), native))
				want = append(want, native.EventID)
			}
			tail := newEvent(false)
			want = append(want, tail.EventID)
			require.NoError(t, pipe.Send(t.Context(), tail))
			pipe.End(nil)
			go svc.consume(t.Context(), run, binding, pipe)
			t.Cleanup(func() {
				svc.mu.Lock()
				if retained := binding.blocked; retained != nil {
					retained.resumeLocked()
				}
				svc.mu.Unlock()
				awaitBatch(t, binding.readerDone)
			})
			require.Eventually(t, func() bool {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				return binding.blocked != nil || len(l.queue.items) >= queueCapacity && (l.overloaded || !mixed)
			}, time.Second, time.Millisecond)

			svc.mu.Lock()
			overloaded, closing := l.overloaded, l.closing
			retained := binding.blocked
			svc.mu.Unlock()
			require.False(t, overloaded, "processing the head already freed one business slot")
			require.False(t, closing)
			got := []string{head.item.Event.EventID}
			svc.resumeDeliveryOnDequeue(run, l, head, false)
			if mixed {
				require.NotNil(t, retained, "the native observation consumed the free queue slot")
				require.True(t, retained.backpressure)
				require.Equal(t, tail.EventID, retained.entry.item.Event.EventID)
				select {
				case <-binding.readerDone:
					t.Fatal("the reader advanced while the queue was full")
				default:
				}
				next, ok := l.queue.take()
				require.True(t, ok)
				got = append(got, next.item.Event.EventID)
				svc.resumeDeliveryOnDequeue(run, l, next, false)
			} else {
				require.Nil(t, retained)
			}
			awaitBatch(t, binding.readerDone)

			l.queue.close()
			for {
				entry, ok := l.queue.take()
				if !ok {
					break
				}
				got = append(got, entry.item.Event.EventID)
			}
			require.Equal(t, want, got)
			queued, business := l.queue.depth()
			require.Zero(t, queued)
			require.Zero(t, business)
		})
	}
}
