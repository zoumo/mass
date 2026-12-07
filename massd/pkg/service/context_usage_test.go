package service_test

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

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

const contextUsageSessionID = "context-usage-session"

type contextUsageDriver struct {
	runtime.Driver
	pipe *events.EventPipe

	mu          sync.Mutex
	source      events.Source
	openCalls   atomic.Int32
	resumeCalls atomic.Int32
	loadCalls   atomic.Int32
}

func (d *contextUsageDriver) Events() (events.Stream, error) { return d.pipe, nil }
func (d *contextUsageDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *contextUsageDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.DriverSession, error) {
	d.openCalls.Add(1)
	return d.attach(contextUsageSessionID), nil
}

func (d *contextUsageDriver) attach(sessionID string) runtime.DriverSession {
	source := events.NewSource()
	d.mu.Lock()
	d.source = source
	d.mu.Unlock()
	return runtime.DriverSession{SessionID: sessionID, Source: source}
}

func (d *contextUsageDriver) ResumeSession(_ context.Context, sessionID string, _ runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	d.resumeCalls.Add(1)
	return d.attach(sessionID), nil
}

func (d *contextUsageDriver) LoadSession(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	d.loadCalls.Add(1)
	return errors.New("load is not supported")
}

func (d *contextUsageDriver) CancelHistoryLoad(context.Context, string, string) error {
	return errors.New("load is not supported")
}

func (d *contextUsageDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{Result: agent.InputNotApplied}, nil
}

func (d *contextUsageDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *contextUsageDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, nil
}

func (d *contextUsageDriver) CloseSession(context.Context, string) error { return nil }
func (d *contextUsageDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

func (d *contextUsageDriver) currentSource() events.Source {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.source
}

type contextUsageFactory struct{ driver *contextUsageDriver }

func (f contextUsageFactory) Validate(runtime.Config) error { return nil }
func (f contextUsageFactory) New(string, runtime.Config) (runtime.Driver, error) {
	return f.driver, nil
}

func openContextUsageBackend(t *testing.T, dir, name string) (backend.Store, *file.Store) {
	t.Helper()
	meta, err := backend.Open(dir, metastore.Config{Backend: name}, false)
	require.NoError(t, err)
	history, err := file.Open(dir, false)
	if err != nil {
		require.NoError(t, meta.Close())
		require.NoError(t, err)
	}
	return meta, history
}

func newContextUsageService(t *testing.T, meta metastore.MetaStore, history service.EventStore) (*service.Service, *contextUsageDriver, resource.SessionRef) {
	t.Helper()
	driver := &contextUsageDriver{pipe: events.NewEventPipe(32)}
	registry := runtime.NewRegistry(map[string]runtime.Factory{"fixture": contextUsageFactory{driver: driver}})
	svc := service.NewWithOptions(meta, history, registry, service.Options{})
	_, err := svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	session, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: session.Status.SessionID}
	require.NoError(t, driver.send(t, ref, events.StateUpdate{State: new(events.Idle)}, driver.currentSource()))
	require.Eventually(t, func() bool {
		current, readErr := svc.GetSession(ref)
		return readErr == nil && current.Status.State == events.Idle
	}, 3*time.Second, 5*time.Millisecond)
	return svc, driver, ref
}

func (d *contextUsageDriver) send(t *testing.T, ref resource.SessionRef, payload events.Payload, source events.Source) error {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		EventID:     newUUID(t),
		ItemID:      newUUID(t),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   ref.SessionID,
		Time:        time.Now().UTC(),
	}, payload, source)
	if err != nil {
		return err
	}
	return d.pipe.Send(context.Background(), event)
}

func (d *contextUsageDriver) sendEvent(t *testing.T, event events.SessionEvent) error {
	t.Helper()
	return d.pipe.Send(context.Background(), event)
}

func newUUID(t *testing.T) string {
	t.Helper()
	return mustUUID(t)
}

func mustUUID(t *testing.T) string {
	t.Helper()
	return uuid.NewString()
}

func availableContext(used int64, at time.Time) *agent.ContextUsagePayload {
	return &agent.ContextUsagePayload{
		State:      agent.ContextUsageAvailable,
		ObservedAt: at,
		UsedTokens: &used,
	}
}

func testPtr[T any](v T) *T {
	return &v
}

func usagePayload(context *agent.ContextUsagePayload, turn *agent.TurnUsagePayload, totals *agent.TotalsPayload) events.UsageUpdate {
	return events.UsageUpdate{Context: context, Turn: turn, Totals: totals}
}

func waitContextUsage(t *testing.T, svc *service.Service, ref resource.SessionRef, check func(resource.ContextUsage) bool) resource.Session {
	t.Helper()
	var current resource.Session
	require.Eventually(t, func() bool {
		next, err := svc.GetSession(ref)
		if err != nil || next.Status.ContextUsage == nil {
			return false
		}
		if !check(*next.Status.ContextUsage) {
			return false
		}
		current = next
		return true
	}, 3*time.Second, 5*time.Millisecond)
	return current
}

func readUsageEvent(t *testing.T, sub *events.Subscription, eventID string) events.SessionEvent {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event := <-sub.Events():
			if event.EventID == eventID {
				return event
			}
		case <-timer.C:
			require.FailNow(t, "usage event was not published", eventID)
		}
	}
}

func shutdownContextUsage(t *testing.T, svc *service.Service, strict bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := svc.Shutdown(ctx)
	if strict {
		require.NoError(t, err)
	}
}

func contextEvent(t *testing.T, payload events.Payload, source events.Source, replay *events.ReplaySource) events.SessionEvent {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		EventID:     newUUID(t),
		ItemID:      newUUID(t),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   contextUsageSessionID,
		Time:        time.Now().UTC(),
		Replay:      replay,
	}, payload, source)
	require.NoError(t, err)
	return event
}

func TestContextUsageProjectionAcrossBothBackends(t *testing.T) {
	for _, name := range []string{"file", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), name)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			svc, driver, ref := newContextUsageService(t, meta, history)
			defer shutdownContextUsage(t, svc, true)

			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			source := driver.currentSource()
			at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			mixed := usagePayload(availableContext(120, at), &agent.TurnUsagePayload{
				TurnID: "turn-1", TotalTokens: 40, Coverage: agent.UsageCoverageMain,
			}, &agent.TotalsPayload{
				Scope: agent.UsageScopeSession, Coverage: agent.UsageCoverageMain, TotalTokens: testPtr(int64(900)),
				Cost: &agent.UsageCost{Amount: "0.03", Currency: "USD"},
			})
			mixedEvent := contextEvent(t, mixed, source, nil)
			require.NoError(t, driver.sendEvent(t, mixedEvent))
			published, ok := readUsageEvent(t, sub, mixedEvent.EventID).Payload().(events.UsageUpdate)
			require.True(t, ok)
			require.Equal(t, int64(120), *published.Context.UsedTokens)
			require.Equal(t, int64(40), published.Turn.TotalTokens)
			require.Equal(t, int64(900), *published.Totals.TotalTokens)
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.State == resource.ContextUsageAvailable && usage.Freshness == resource.ContextUsageFresh &&
					usage.UsedTokens != nil && *usage.UsedTokens == 120 && usage.ObservedAt.Equal(at)
			})

			turnOnly := contextEvent(t, usagePayload(nil, &agent.TurnUsagePayload{
				TurnID: "turn-2", TotalTokens: 77, Coverage: agent.UsageCoverageTree,
			}, nil), source, nil)
			require.NoError(t, driver.sendEvent(t, turnOnly))
			readUsageEvent(t, sub, turnOnly.EventID)
			totalsOnly := contextEvent(t, usagePayload(nil, nil, &agent.TotalsPayload{
				Scope: agent.UsageScopeAttachment, Coverage: agent.UsageCoverageNative,
				Cost: &agent.UsageCost{Amount: "0.25", Currency: "USD"},
			}), source, nil)
			require.NoError(t, driver.sendEvent(t, totalsOnly))
			readUsageEvent(t, sub, totalsOnly.EventID)
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)

			broadcast, err := svc.EventBroadcast(ref)
			require.NoError(t, err)
			injected := contextEvent(t, usagePayload(availableContext(400, at.Add(time.Second)), nil, nil), events.Source{}, nil)
			require.NoError(t, broadcast.Publish(injected))
			readUsageEvent(t, sub, injected.EventID)
			current, err = svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)

			message := contextEvent(t, events.UserMessage{MessageID: "message-1", Content: []events.ContentBlock{events.Text("hello")}}, source, nil)
			require.NoError(t, driver.sendEvent(t, message))
			readUsageEvent(t, sub, message.EventID)
			page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.Len(t, page.Events, 1)
			require.IsType(t, events.UserMessage{}, page.Events[0].Payload())
			for _, event := range page.Events {
				require.NotEqual(t, string(agent.EventSessionUsageUpdate), event.Type())
			}

			opens, resumes, loads := driver.openCalls.Load(), driver.resumeCalls.Load(), driver.loadCalls.Load()
			for range 3 {
				_, err = svc.GetSession(ref)
				require.NoError(t, err)
			}
			require.Equal(t, opens, driver.openCalls.Load())
			require.Equal(t, resumes, driver.resumeCalls.Load())
			require.Equal(t, loads, driver.loadCalls.Load())
		})
	}
}

func TestContextUsageFreshnessAcrossCloseResumeAndOldSource(t *testing.T) {
	for _, name := range []string{"file", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), name)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			svc, driver, ref := newContextUsageService(t, meta, history)
			defer shutdownContextUsage(t, svc, true)
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()

			firstSource := driver.currentSource()
			firstAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			first := contextEvent(t, usagePayload(availableContext(120, firstAt), nil, nil), firstSource, nil)
			require.NoError(t, driver.sendEvent(t, first))
			readUsageEvent(t, sub, first.EventID)
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 120
			})

			closed, err := svc.CloseSession(context.Background(), ref)
			require.NoError(t, err)
			require.Equal(t, resource.ContextUsageStale, closed.Status.ContextUsage.Freshness)
			require.Equal(t, int64(120), *closed.Status.ContextUsage.UsedTokens)

			_, err = svc.ResumeSession(context.Background(), ref)
			require.NoError(t, err)
			stale, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, resource.ContextUsageStale, stale.Status.ContextUsage.Freshness)
			require.Equal(t, int64(120), *stale.Status.ContextUsage.UsedTokens)
			require.True(t, stale.Status.ContextUsage.ObservedAt.Equal(firstAt))

			secondSource := driver.currentSource()
			require.False(t, firstSource.SameRun(secondSource))
			secondAt := firstAt.Add(time.Minute)
			second := contextEvent(t, usagePayload(availableContext(120, secondAt), nil, nil), secondSource, nil)
			require.NoError(t, driver.sendEvent(t, second))
			readUsageEvent(t, sub, second.EventID)
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 120 &&
					usage.ObservedAt.Equal(secondAt)
			})

			late := contextEvent(t, usagePayload(availableContext(999, secondAt.Add(time.Minute)), nil, nil), firstSource, nil)
			require.NoError(t, driver.sendEvent(t, late))
			readUsageEvent(t, sub, late.EventID)
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, resource.ContextUsageFresh, current.Status.ContextUsage.Freshness)
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)
			require.True(t, current.Status.ContextUsage.ObservedAt.Equal(secondAt))
		})
	}
}

func TestContextUsageUnknownEOFAndRestartAcrossBothBackends(t *testing.T) {
	for _, name := range []string{"file", "sqlite"} {
		t.Run(name+"/unknown", func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), name)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			svc, driver, ref := newContextUsageService(t, meta, history)
			defer shutdownContextUsage(t, svc, true)
			at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			require.NoError(t, driver.send(t, ref, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool { return usage.UsedTokens != nil })
			require.NoError(t, driver.send(t, ref, usagePayload(&agent.ContextUsagePayload{
				State: agent.ContextUsageUnknown, ObservedAt: at.Add(time.Minute),
			}, nil, nil), driver.currentSource()))
			current := waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.State == resource.ContextUsageUnknown && usage.Freshness == resource.ContextUsageFresh
			})
			require.Nil(t, current.Status.ContextUsage.UsedTokens)
			require.Nil(t, current.Status.ContextUsage.WindowTokens)
			require.Nil(t, current.Status.ContextUsage.UsedPercent)
			require.Nil(t, current.Status.ContextUsage.Model)
		})

		t.Run(name+"/eof", func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), name)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			svc, driver, ref := newContextUsageService(t, meta, history)
			defer shutdownContextUsage(t, svc, false)
			at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			require.NoError(t, driver.send(t, ref, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh
			})
			driver.pipe.End(nil)
			current := waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageStale
			})
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)
			require.True(t, current.Status.ContextUsage.ObservedAt.Equal(at))
		})

		t.Run(name+"/restart", func(t *testing.T) {
			dir := t.TempDir()
			meta, history := openContextUsageBackend(t, dir, name)
			svc, driver, ref := newContextUsageService(t, meta, history)
			at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			require.NoError(t, driver.send(t, ref, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh
			})
			shutdownContextUsage(t, svc, true)
			require.NoError(t, history.Close())
			require.NoError(t, meta.Close())

			meta, history = openContextUsageBackend(t, dir, name)
			svc = service.NewWithOptions(meta, history, runtime.NewRegistry(map[string]runtime.Factory{}), service.Options{})
			defer shutdownContextUsage(t, svc, true)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			require.NoError(t, svc.Prepare(context.Background()))
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, resource.ContextUsageStale, current.Status.ContextUsage.Freshness)
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)
			require.True(t, current.Status.ContextUsage.ObservedAt.Equal(at))
		})
	}
}

type conflictingMetaStore struct {
	metastore.MetaStore
	once atomic.Bool
}

func (s *conflictingMetaStore) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.ContextUsage != nil && s.once.CompareAndSwap(false, true) {
		current, err := s.MetaStore.GetSession(resource.SessionRef{SessionID: r.Status.SessionID})
		if err != nil {
			return resource.Session{}, err
		}
		current.Status.Reason = "competing-update"
		if _, err := s.MetaStore.UpdateSession(current); err != nil {
			return resource.Session{}, err
		}
	}
	return s.MetaStore.UpdateSession(r)
}

func TestContextUsageConflictRevalidatesBothBackends(t *testing.T) {
	for _, name := range []string{"file", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), name)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			wrapped := &conflictingMetaStore{MetaStore: meta}
			svc, driver, ref := newContextUsageService(t, wrapped, history)
			defer shutdownContextUsage(t, svc, true)
			at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			require.NoError(t, driver.send(t, ref, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
			current := waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh
			})
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)
			require.Equal(t, "competing-update", current.Status.Reason)
		})
	}
}

type blockingMetaStore struct {
	metastore.MetaStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingMetaStore) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.ContextUsage != nil {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.MetaStore.UpdateSession(r)
}

func TestContextUsageSlowProjectionDoesNotBlockBroadcast(t *testing.T) {
	meta, history := openContextUsageBackend(t, t.TempDir(), "file")
	defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
	blocked := &blockingMetaStore{MetaStore: meta, entered: make(chan struct{}), release: make(chan struct{})}
	svc, driver, ref := newContextUsageService(t, blocked, history)
	defer shutdownContextUsage(t, svc, true)
	sub, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer sub.Close()
	source := driver.currentSource()
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	first := contextEvent(t, usagePayload(availableContext(120, at), nil, nil), source, nil)
	require.NoError(t, driver.sendEvent(t, first))
	select {
	case <-blocked.entered:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "projection did not enter the blocked MetaStore update")
	}
	second := contextEvent(t, usagePayload(availableContext(240, at.Add(time.Minute)), nil, nil), source, nil)
	require.NoError(t, driver.sendEvent(t, second))
	readUsageEvent(t, sub, second.EventID)
	close(blocked.release)
	waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
		return usage.UsedTokens != nil && *usage.UsedTokens == 240
	})
}
