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
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

const contextUsageSessionID = "context-usage-session"

type contextUsageDriver struct {
	pipe *runtimefixture.Outputs

	mu          sync.Mutex
	source      events.Source
	openCalls   atomic.Int32
	resumeCalls atomic.Int32
	loadCalls   atomic.Int32
}

func (d *contextUsageDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *contextUsageDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *contextUsageDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.openCalls.Add(1)
	return d.attach(contextUsageSessionID), nil
}

func (d *contextUsageDriver) attach(sessionID string) runtime.SessionInfo {
	source := events.NewSource()
	d.mu.Lock()
	d.source = source
	d.mu.Unlock()
	return runtime.SessionInfo{SessionID: sessionID, Source: source}
}

func (d *contextUsageDriver) ResumeSession(_ context.Context, sessionID string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.resumeCalls.Add(1)
	return d.attach(sessionID), nil
}

func (d *contextUsageDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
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

func (contextUsageFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f contextUsageFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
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
	driver := &contextUsageDriver{pipe: runtimefixture.NewOutputs(32)}
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": contextUsageFactory{driver: driver}})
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
	require.NoError(t, driver.send(t, events.StateUpdate{State: events.Idle}, driver.currentSource()))
	require.Eventually(t, func() bool {
		current, readErr := svc.GetSession(ref)
		return readErr == nil && current.Status.State == events.Idle
	}, 3*time.Second, 5*time.Millisecond)
	return svc, driver, ref
}

func (d *contextUsageDriver) send(t *testing.T, payload events.Payload, source events.Source) error {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		EventID:     newUUID(t),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   contextUsageSessionID,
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

func usagePayload(usage *agent.ContextUsagePayload, turn *agent.TurnUsagePayload, totals *agent.TotalsPayload) events.UsageUpdate {
	return events.UsageUpdate{Context: usage, Turn: turn, Totals: totals}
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
	var itemID string
	if _, ok := payload.(events.UserMessage); ok {
		itemID = newUUID(t)
	}
	event, err := events.NewEvent(events.EventBase{
		EventID:     newUUID(t),
		ItemID:      itemID,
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
				Scope: agent.UsageScopeSession, Coverage: agent.UsageCoverageMain, TotalTokens: new(int64(900)),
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
			injected.SessionID = ref.SessionID
			require.NoError(t, broadcast.Publish(injected))
			readUsageEvent(t, sub, injected.EventID)
			current, err = svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)

			message := contextEvent(t, events.UserMessage{MessageID: "message-1", Content: []events.ContentBlock{events.Text("hello")}}, source, nil)
			require.NoError(t, driver.sendEvent(t, message))
			readUsageEvent(t, sub, message.EventID)
			page := fixture.AwaitHistory(t, message.EventID, func(page *store.HistoryPage) error {
				var err error
				*page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
				return err
			})
			require.Len(t, page.Events, 1)
			messageRow, ok := page.Events[0].Payload().(agent.DialogueUser)
			require.True(t, ok)
			require.Equal(t, []events.ContentBlock{events.Text("hello")}, messageRow.Content)
			require.Equal(t, ref.SessionID, page.Events[0].SessionID)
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
			require.NoError(t, driver.pipe.Flush(t.Context()))
			require.Empty(t, sub.Events())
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
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool { return usage.UsedTokens != nil })
			require.NoError(t, driver.send(t, usagePayload(&agent.ContextUsagePayload{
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
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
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
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, at), nil, nil), driver.currentSource()))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh
			})
			shutdownContextUsage(t, svc, true)
			require.NoError(t, history.Close())
			require.NoError(t, meta.Close())

			meta, history = openContextUsageBackend(t, dir, name)
			svc = service.NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{}), service.Options{})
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
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, at), tokenTurn("once", 100), nil), driver.currentSource()))
			current := waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh
			})
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)
			require.Equal(t, "competing-update", current.Status.Reason)
			require.Equal(t, int64(100), current.Status.TokenUsage.TotalTokens)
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
	prompted := make(chan error, 1)
	go func() {
		_, err := svc.SendPrompt(context.Background(), ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
		prompted <- err
	}()
	select {
	case err := <-prompted:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "slow projection blocked SendPrompt")
	}
	second := contextEvent(t, usagePayload(availableContext(240, at.Add(time.Minute)), nil, nil), source, nil)
	require.NoError(t, driver.sendEvent(t, second))
	readUsageEvent(t, sub, second.EventID)
	for range 160 {
		turn := contextEvent(t, usagePayload(nil, tokenTurn(newUUID(t), 1), nil), source, nil)
		require.NoError(t, driver.sendEvent(t, turn))
		readUsageEvent(t, sub, turn.EventID)
	}
	close(blocked.release)
	waitTokens(t, svc, ref, 160)
	waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
		return usage.UsedTokens != nil && *usage.UsedTokens == 240
	})
}

type blockedSnapshotMetaStore struct {
	metastore.MetaStore

	blockGet  atomic.Bool
	blockList atomic.Bool
	getIn     chan struct{}
	getOut    chan struct{}
	listIn    chan struct{}
	listOut   chan struct{}
}

func newBlockedSnapshotMetaStore(meta metastore.MetaStore) *blockedSnapshotMetaStore {
	return &blockedSnapshotMetaStore{
		MetaStore: meta,
		getIn:     make(chan struct{}),
		getOut:    make(chan struct{}),
		listIn:    make(chan struct{}),
		listOut:   make(chan struct{}),
	}
}

func (s *blockedSnapshotMetaStore) GetSession(ref resource.SessionRef) (resource.Session, error) {
	r, err := s.MetaStore.GetSession(ref)
	if err == nil && s.blockGet.CompareAndSwap(true, false) {
		close(s.getIn)
		<-s.getOut
	}
	return r, err
}

func (s *blockedSnapshotMetaStore) ListSessions(q resource.SessionQuery) (resource.SessionPage, error) {
	page, err := s.MetaStore.ListSessions(q)
	if err == nil && s.blockList.CompareAndSwap(true, false) {
		close(s.listIn)
		<-s.listOut
	}
	return page, err
}

func TestContextUsageReadDoesNotAdoptOldSnapshotAfterRebind(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, mode := range []string{"get", "list"} {
			t.Run(backendName+"/"+mode, func(t *testing.T) {
				meta, history := openContextUsageBackend(t, t.TempDir(), backendName)
				defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
				blocked := newBlockedSnapshotMetaStore(meta)
				svc, driver, ref := newContextUsageService(t, blocked, history)
				defer shutdownContextUsage(t, svc, true)

				oldAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				oldSource := driver.currentSource()
				require.NoError(t, driver.send(t, usagePayload(availableContext(120, oldAt), nil, nil), oldSource))
				waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
					return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 120
				})

				type readResult struct {
					session resource.Session
					page    resource.SessionPage
					err     error
				}
				read := make(chan readResult, 1)
				if mode == "get" {
					blocked.blockGet.Store(true)
					go func() {
						session, err := svc.GetSession(ref)
						read <- readResult{session: session, err: err}
					}()
					select {
					case <-blocked.getIn:
					case <-time.After(3 * time.Second):
						require.FailNow(t, "GetSession did not pause after reading the old snapshot")
					}
				} else {
					blocked.blockList.Store(true)
					go func() {
						page, err := svc.ListSessions(resource.SessionQuery{})
						read <- readResult{page: page, err: err}
					}()
					select {
					case <-blocked.listIn:
					case <-time.After(3 * time.Second):
						require.FailNow(t, "ListSessions did not pause after reading the old snapshot")
					}
				}

				_, err := svc.CloseSession(context.Background(), ref)
				require.NoError(t, err)
				_, err = svc.ResumeSession(context.Background(), ref)
				require.NoError(t, err)
				newSource := driver.currentSource()
				require.False(t, oldSource.SameRun(newSource))

				newAt := oldAt.Add(time.Minute)
				require.NoError(t, driver.send(t, usagePayload(availableContext(240, newAt), nil, nil), newSource))
				waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
					return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 240
				})

				if mode == "get" {
					close(blocked.getOut)
				} else {
					close(blocked.listOut)
				}
				result := <-read
				require.NoError(t, result.err)
				var stale resource.Session
				if mode == "get" {
					stale = result.session
				} else {
					require.Len(t, result.page.Items, 1)
					stale = result.page.Items[0]
				}
				require.Equal(t, resource.ContextUsageStale, stale.Status.ContextUsage.Freshness)
				require.Equal(t, int64(120), *stale.Status.ContextUsage.UsedTokens)
				require.True(t, stale.Status.ContextUsage.ObservedAt.Equal(oldAt))
			})
		}
	}
}

type uncertainCommitMetaStore struct {
	metastore.MetaStore
	armed     atomic.Bool
	committed chan struct{}
}

func (s *uncertainCommitMetaStore) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.ContextUsage != nil && s.armed.CompareAndSwap(true, false) {
		if _, err := s.MetaStore.UpdateSession(r); err != nil {
			return resource.Session{}, err
		}
		if s.committed != nil {
			s.committed <- struct{}{}
		}
		return resource.Session{}, errors.New("synthetic uncertain context usage commit")
	}
	return s.MetaStore.UpdateSession(r)
}

func TestContextUsageUncertainWriteDoesNotProveFreshness(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), backendName)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			uncertain := &uncertainCommitMetaStore{MetaStore: meta}
			svc, driver, ref := newContextUsageService(t, uncertain, history)
			defer shutdownContextUsage(t, svc, true)

			source := driver.currentSource()
			firstAt := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, firstAt), nil, nil), source))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 120
			})

			uncertain.armed.Store(true)
			secondAt := firstAt.Add(time.Minute)
			require.NoError(t, driver.send(t, usagePayload(availableContext(240, secondAt), nil, nil), source))
			require.Eventually(t, func() bool {
				current, err := svc.GetSession(ref)
				return err == nil && current.Status.ContextUsage != nil &&
					current.Status.ContextUsage.UsedTokens != nil && *current.Status.ContextUsage.UsedTokens == 240
			}, 3*time.Second, 5*time.Millisecond)
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, resource.ContextUsageStale, current.Status.ContextUsage.Freshness)

			thirdAt := secondAt.Add(time.Minute)
			require.NoError(t, driver.send(t, usagePayload(availableContext(360, thirdAt), nil, nil), source))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 360
			})
		})
	}
}

func TestContextUsageIdenticalUncertainWriteKeepsObservableFreshness(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), backendName)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			uncertain := &uncertainCommitMetaStore{MetaStore: meta, committed: make(chan struct{}, 1)}
			svc, driver, ref := newContextUsageService(t, uncertain, history)
			defer shutdownContextUsage(t, svc, true)

			source := driver.currentSource()
			at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, at), nil, nil), source))
			waitContextUsage(t, svc, ref, func(usage resource.ContextUsage) bool {
				return usage.Freshness == resource.ContextUsageFresh && usage.UsedTokens != nil && *usage.UsedTokens == 120
			})

			uncertain.armed.Store(true)
			require.NoError(t, driver.send(t, usagePayload(availableContext(120, at), nil, nil), source))
			select {
			case <-uncertain.committed:
			case <-time.After(3 * time.Second):
				require.FailNow(t, "identical uncertain write did not commit")
			}
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, resource.ContextUsageFresh, current.Status.ContextUsage.Freshness)
			require.Equal(t, int64(120), *current.Status.ContextUsage.UsedTokens)
			require.True(t, current.Status.ContextUsage.ObservedAt.Equal(at))
		})
	}
}

func (d *contextUsageDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
