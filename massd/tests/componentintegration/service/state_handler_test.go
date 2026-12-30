package componentintegration_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type gatedStateMeta struct {
	metastore.MetaStore
	entered chan struct{}
	release chan struct{}
	armed   atomic.Bool
	reads   chan resource.Session
	writes  chan error
}

func openStateSession(t *testing.T, meta metastore.MetaStore, history service.EventStore) (*service.Service, *fixture.WorkDriver, resource.Session) {
	t.Helper()
	driver := &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16)}
	svc := service.NewWithOptions(
		meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": fixture.WorkFactory{Driver: driver}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(context.Background())) })
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	session, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
	})
	require.NoError(t, err)
	return svc, driver, session
}

func (m *gatedStateMeta) GetSession(ref resource.SessionRef) (resource.Session, error) {
	r, err := m.MetaStore.GetSession(ref)
	if err == nil && m.reads != nil {
		m.reads <- r
	}
	return r, err
}

func (m *gatedStateMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == events.Running && m.armed.CompareAndSwap(true, false) {
		close(m.entered)
		<-m.release
		written, err := m.MetaStore.UpdateSession(r)
		if m.writes != nil {
			m.writes <- err
		}
		return written, err
	}
	return m.MetaStore.UpdateSession(r)
}

func TestStateWritesDoNotBlockRealtimeOrOverwriteLifecycle(t *testing.T) {
	for _, kind := range []string{"sqlite", "file"} {
		t.Run(kind, func(t *testing.T) {
			meta, err := backend.Open(t.TempDir(), metastore.Config{Backend: kind}, false)
			require.NoError(t, err)
			defer meta.Close()
			history, err := eventfile.Open(t.TempDir(), false)
			require.NoError(t, err)
			defer history.Close()
			gate := &gatedStateMeta{MetaStore: meta, entered: make(chan struct{}), release: make(chan struct{})}
			var released atomic.Bool
			release := func() {
				if released.CompareAndSwap(false, true) {
					close(gate.release)
				}
			}
			defer release()
			driver := &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16), Entered: make(chan context.Context, 1), Release: make(chan struct{})}
			svc := service.NewWithOptions(
				gate, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": fixture.WorkFactory{Driver: driver}}),
				service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
			)
			defer func() { release(); require.NoError(t, svc.Shutdown(context.Background())) }()
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(context.Background(), "agent")
			require.NoError(t, err)
			r, err := svc.CreateSession(context.Background(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: r.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			state := events.Running
			e, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: r.Status.NativeID, Time: time.Now()}, events.StateUpdate{State: state}, driver.Source)
			require.NoError(t, err)
			gate.armed.Store(true)
			require.NoError(t, driver.Pipe.Send(context.Background(), e))
			select {
			case <-gate.entered:
			case <-time.After(time.Second):
				t.Fatal("state write not started")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			got, err := nextSubscription(sub, ctx)
			require.NoError(t, err, "slow metadata must not block notification")
			require.Equal(t, e.EventID, got.EventID)
			b, err := svc.EventBroadcast(ref)
			require.NoError(t, err)
			slow, err := b.Subscribe()
			require.NoError(t, err)
			// A slow subscriber and a blocked projection must not delay a healthy observer.
			for range 140 {
				require.NoError(t, driver.Pipe.Send(ctx, e))
				_, err := nextSubscription(sub, ctx)
				require.NoError(t, err)
			}
			require.ErrorIs(t, slow.Err(), events.ErrSlowSubscriber)
			// A real conditional write races the queued stale snapshot.
			current, err := meta.GetSession(ref)
			require.NoError(t, err)
			current.Spec.Cwd = "/concurrent"
			current.Status.State = "closing"
			saved, err := meta.UpdateSession(current)
			require.NoError(t, err)
			// A blocked write cannot be claimed released. Other owned handlers
			// still close, and the failed worker remains eligible for cleanup retry.
			require.Error(t, b.Close())
			_, open := <-sub.Events()
			require.False(t, open)
			release()
			require.NoError(t, b.Close())
			current, err = meta.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, saved, current, "shutdown must preserve closing/spec")
		})
	}
}

// The first real write either fails against a read-only authority or commits
// before returning an uncertain outcome. Both must leave subsequent work live.
type failingStateMeta struct {
	metastore.MetaStore
	readonly  metastore.MetaStore
	uncertain bool
	attempts  atomic.Int32
	completed chan events.SessionState
}

func (m *failingStateMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == events.Running {
		m.attempts.Add(1)
		if !m.uncertain {
			return m.readonly.UpdateSession(r)
		}
		saved, err := m.MetaStore.UpdateSession(r)
		if err != nil {
			return saved, err
		}
		return saved, errors.New("outcome_unknown: injected after real commit")
	}
	saved, err := m.MetaStore.UpdateSession(r)
	if err == nil && r.Status.State == events.Idle {
		m.completed <- r.Status.State
	}
	return saved, err
}

func TestFailedStateObservationContinuesWithoutReplayOrControl(t *testing.T) {
	for _, kind := range []string{"sqlite", "file"} {
		for _, uncertain := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/uncertain=%v", kind, uncertain), func(t *testing.T) {
				dir := t.TempDir()
				meta, err := backend.Open(dir, metastore.Config{Backend: kind}, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, meta.Close()) })
				ro, err := backend.Open(dir, metastore.Config{Backend: kind}, true)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, ro.Close()) })
				history, err := eventfile.Open(t.TempDir(), false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, history.Close()) })
				observed := &failingStateMeta{MetaStore: meta, readonly: ro, uncertain: uncertain, completed: make(chan events.SessionState, 4)}
				svc, driver, r := openStateSession(t, observed, history)
				ref := resource.SessionRef{SessionID: r.Status.SessionID}
				b, err := svc.EventBroadcast(ref)
				require.NoError(t, err)
				sub, err := b.Subscribe()
				require.NoError(t, err)
				for _, state := range []events.SessionState{events.Running, events.Idle} {
					e, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: "original", Time: time.Now()}, events.StateUpdate{State: state}, driver.Source)
					require.NoError(t, err)
					require.NoError(t, driver.Pipe.Send(t.Context(), e))
					require.Equal(t, state, (<-sub.Events()).Payload().(events.StateUpdate).State)
				}
				select {
				case state := <-observed.completed:
					require.Equal(t, events.Idle, state)
				case <-time.After(time.Second):
					t.Fatal("failed observation stopped later state write")
				}
				require.EqualValues(t, 1, observed.attempts.Load(), "uncertain/failed writes must not be replayed")
				current, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.Equal(t, events.Idle, current.Status.State)
				require.Zero(t, driver.Calls.Load(), "state projection must not submit input")
			})
		}
	}
}

func TestActiveStateConflictRechecksLatestIdentityVersionAndTerminalState(t *testing.T) {
	for _, kind := range []string{"sqlite", "file"} {
		for _, change := range []string{"spec", "closing", "offline", "identity"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				meta, err := backend.Open(t.TempDir(), metastore.Config{Backend: kind}, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, meta.Close()) })
				gate := &gatedStateMeta{MetaStore: meta, entered: make(chan struct{}), release: make(chan struct{}), reads: make(chan resource.Session, 16), writes: make(chan error, 1)}
				history, err := eventfile.Open(t.TempDir(), false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, history.Close()) })
				svc, driver, r := openStateSession(t, gate, history)
				var released atomic.Bool
				release := func() {
					if released.CompareAndSwap(false, true) {
						close(gate.release)
					}
				}
				defer release()
				ref := resource.SessionRef{SessionID: r.Status.SessionID}
				b, err := svc.EventBroadcast(ref)
				require.NoError(t, err)
				<-gate.reads // Broadcast identity resolution.
				gate.armed.Store(true)
				state := events.Running
				e, err := events.NewEvent(events.EventBase{EventID: "01234567-89ab-4cde-8fab-0123456789ab", Namespace: "one", SessionName: "demo", SessionID: "original", Time: time.Now()}, events.StateUpdate{State: state}, driver.Source)
				require.NoError(t, err)
				require.NoError(t, driver.Pipe.Send(t.Context(), e))
				select {
				case <-gate.entered:
				case <-time.After(time.Second):
					t.Fatal("state write not entered")
				}
				<-gate.reads // Original stale snapshot.
				if change == "identity" {
					original := r
					require.NoError(t, meta.DeleteSession(ref, r.Metadata.ResourceVersion))
					r.Metadata = resource.Metadata{Namespace: "one", Name: "demo"}
					r.Status.SessionID = uuid.NewString()
					r, err = meta.CreateSession(r)
					require.NotEqual(t, ref.SessionID, r.Metadata.UID)
					replacement := r
					t.Cleanup(func() {
						require.NoError(t, meta.DeleteSession(resource.SessionRef{SessionID: replacement.Status.SessionID}, replacement.Metadata.ResourceVersion))
						original.Metadata = resource.Metadata{Namespace: original.Metadata.Namespace, Name: original.Metadata.Name}
						_, err := meta.CreateSession(original)
						require.NoError(t, err)
					})
				} else {
					r.Spec.Cwd = "/new-spec"
					if change != "spec" {
						r.Status.State = events.SessionState(change)
					}
					r, err = meta.UpdateSession(r)
				}
				require.NoError(t, err)
				release()
				if change == "identity" {
					select {
					case err := <-gate.writes:
						require.EqualError(t, err, "session identities are immutable")
					case <-time.After(time.Second):
						t.Fatal("stale state write did not settle")
					}
					_, err = meta.GetSession(ref)
					require.ErrorIs(t, err, store.ErrNotFound)
					ref = resource.SessionRef{SessionID: r.Status.SessionID}
				} else {
					select {
					case reread := <-gate.reads:
						require.Equal(t, r.Metadata.ResourceVersion, reread.Metadata.ResourceVersion)
					case <-time.After(time.Second):
						t.Fatal("conditional conflict did not re-read")
					}
				}
				if change == "spec" {
					require.Eventually(t, func() bool {
						current, err := meta.GetSession(ref)
						return err == nil && current.Status.State == events.Running
					}, time.Second, time.Millisecond)
				}
				require.NoError(t, b.Close())
				current, err := meta.GetSession(ref)
				require.NoError(t, err)
				if change == "spec" {
					r.Status.State = events.Running
					r.Metadata.ResourceVersion = current.Metadata.ResourceVersion
				}
				require.Equal(t, r, current)
			})
		}
	}
}

func TestStateProjectionBurstPreservesRealtimeAndHistory(t *testing.T) {
	for _, kind := range []string{"sqlite", "file"} {
		t.Run(kind, func(t *testing.T) {
			meta, err := backend.Open(t.TempDir(), metastore.Config{Backend: kind}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, meta.Close()) })
			history, err := eventfile.Open(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, history.Close()) })
			gate := &gatedStateMeta{MetaStore: meta, entered: make(chan struct{}), release: make(chan struct{})}
			svc, driver, session := openStateSession(t, gate, history)
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sub.Close()) })
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var messages []events.SessionEvent
			send := func(item string, payload events.Payload) {
				t.Helper()
				event, err := events.NewEvent(events.EventBase{
					EventID: uuid.NewString(), Namespace: session.Metadata.Namespace, SessionName: session.Metadata.Name,
					SessionID: session.Status.NativeID, Time: time.Now(), ItemID: item,
				}, payload, driver.Source)
				require.NoError(t, err)
				require.NoError(t, driver.Pipe.Send(ctx, event))
				got, err := nextSubscription(sub, ctx)
				require.NoError(t, err)
				require.Equal(t, event.EventID, got.EventID)
				if state, ok := payload.(events.StateUpdate); ok {
					require.Equal(t, state.State, got.Payload().(events.StateUpdate).State)
					return
				}
				require.Equal(t, payload, got.Payload())
				messages = append(messages, event)
			}

			gate.armed.Store(true)
			send("", events.StateUpdate{State: events.Running})
			select {
			case <-gate.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// Exceed the former 128 pending observations while draining every notification.
			for i := range 4 {
				for range 35 {
					send("", events.StateUpdate{State: events.Running})
				}
				id := fmt.Sprintf("message-%d", i)
				send(id, events.AgentMessage{MessageID: id, Content: []events.ContentBlock{events.Text(id)}})
			}
			send("", events.StateUpdate{State: events.Idle})
			page := awaitOverloadHistory(t, svc, ref, len(messages))
			for i, message := range messages {
				require.Equal(t, message.EventID, page.Events[i].EventID)
				require.Equal(t, message.Payload(), page.Events[i].Payload())
			}

			release()
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				idle, err := svc.ListSessions(resource.SessionQuery{State: events.Idle, Limit: 1})
				require.NoError(c, err)
				require.Len(c, idle.Items, 1)
				require.Equal(c, session.Metadata.UID, idle.Items[0].Metadata.UID)
				require.Equal(c, events.Idle, idle.Items[0].Status.State)
			}, time.Second, time.Millisecond)
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.Idle, current.Status.State)
			running, err := svc.ListSessions(resource.SessionQuery{State: events.Running, Limit: 1})
			require.NoError(t, err)
			require.Empty(t, running.Items)
		})
	}
}
