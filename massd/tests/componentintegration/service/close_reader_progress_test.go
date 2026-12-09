package componentintegration_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

type readerProgressDriver struct {
	*overloadDriver
	closing     chan struct{}
	release     chan struct{}
	entered     sync.Once
	pauseAtStop bool
	factsRead   atomic.Int32
}

type readerProgressStore struct {
	service.EventStore
	first, second chan struct{}
}

type readerProgressStream struct {
	events.Stream
	factsRead *atomic.Int32
}

func (stream readerProgressStream) Next(ctx context.Context) (events.StreamItem, error) {
	item, err := stream.Stream.Next(ctx)
	if err == nil && item.Control == nil && item.Event.SessionID == "slow" && item.Event.Persistent() {
		stream.factsRead.Add(1)
	}
	return item, err
}

func (driver *readerProgressDriver) Events() (events.Stream, error) {
	stream, err := driver.overloadDriver.Events()
	return readerProgressStream{stream, &driver.factsRead}, err
}

func (history *readerProgressStore) Append(id string, batch []events.SessionEvent) (*string, error) {
	if id == "slow" {
		for _, event := range batch {
			switch event.ItemID {
			case "fact-000":
				<-history.first
			case "fact-001":
				<-history.second
			}
		}
	}
	return history.EventStore.Append(id, batch)
}

func (driver *readerProgressDriver) CloseSession(ctx context.Context, id string) error {
	if id == "slow" && !driver.unknown.Load() && !driver.pauseAtStop {
		if err := driver.waitForRelease(ctx); err != nil {
			return err
		}
	}
	return driver.overloadDriver.CloseSession(ctx, id)
}

func (driver *readerProgressDriver) Stop(ctx context.Context) error {
	if driver.pauseAtStop {
		if err := driver.waitForRelease(ctx); err != nil {
			return err
		}
		if err := driver.pipe.Flush(ctx); err != nil {
			return err
		}
	}
	return driver.overloadDriver.Stop(ctx)
}

func (driver *readerProgressDriver) waitForRelease(ctx context.Context) error {
	driver.entered.Do(func() { close(driver.closing) })
	select {
	case <-driver.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type readerProgressFixture struct {
	service                           *service.Service
	driver                            *readerProgressDriver
	openFirst, openSecond, allowClose func()
}

func newReaderProgressFixture(t *testing.T, ctx context.Context, pauseAtStop bool) readerProgressFixture {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	driver := &readerProgressDriver{
		overloadDriver: &overloadDriver{pipe: events.NewEventPipe(1024), source: events.NewSource(), peerSource: events.NewSource(), count: 320},
		closing:        make(chan struct{}), release: make(chan struct{}), pauseAtStop: pauseAtStop,
	}
	first, second := make(chan struct{}), make(chan struct{})
	fixture := readerProgressFixture{
		driver:     driver,
		openFirst:  sync.OnceFunc(func() { close(first) }),
		openSecond: sync.OnceFunc(func() { close(second) }),
		allowClose: sync.OnceFunc(func() { close(driver.release) }),
	}
	history := &readerProgressStore{st.Events, first, second}
	fixture.service = service.NewWithOptions(st.Meta, history, runtime.NewRegistry(map[string]runtime.Factory{"fixture": liveConfigFactory{driver}}), service.Options{})
	t.Cleanup(func() {
		fixture.openFirst()
		fixture.openSecond()
		fixture.allowClose()
		driver.unknown.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		require.NoError(t, fixture.service.Shutdown(ctx))
	})
	_, err = fixture.service.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = fixture.service.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	for _, id := range []string{"slow", "fast"} {
		_, err = fixture.service.CreateSession(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: id}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
		require.NoError(t, err)
	}
	return fixture
}

func TestCloseReaderProgress(t *testing.T) {
	for _, scenario := range []string{"close before pause", "stop before pause", "pause during driver stop", "pause after handoff"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			fixture := newReaderProgressFixture(t, ctx, scenario == "pause during driver stop")
			svc, driver := fixture.service, fixture.driver
			slow := resource.SessionRef{SessionID: "slow"}
			fast := resource.SessionRef{SessionID: "fast"}
			input := runtime.Input{Content: []events.ContentBlock{events.Text("probe")}}
			recovering := scenario == "pause after handoff"
			stopping := scenario == "stop before pause" || driver.pauseAtStop
			peerAccepted := 0
			waitForPeerPause := func() {
				t.Helper()
				var paused error
				require.Eventually(t, func() bool {
					_, paused = svc.SendPrompt(ctx, fast, input)
					if paused == nil {
						peerAccepted++
					}
					return paused != nil
				}, time.Second, 5*time.Millisecond, "the shared reader cannot deliver this probe yet")
				var public *runtime.OperationError
				require.ErrorAs(t, paused, &public)
				require.Equal(t, "session_resume_required", public.Reason)
			}
			if recovering {
				driver.unknown.Store(true)
				_, err := svc.SendPrompt(ctx, slow, input)
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					current, err := svc.GetSession(slow)
					return err == nil && current.Status.Reason == "session_close_failed"
				}, time.Second, time.Millisecond)
				waitForPeerPause()
				driver.unknown.Store(false)
			}
			wait, abandon := context.WithCancel(ctx)
			defer abandon()
			result := make(chan error, 1)
			go func() {
				var err error
				if stopping {
					_, err = svc.StopRuntime(wait, "agent")
				} else {
					_, err = svc.CloseSession(wait, slow)
				}
				result <- err
			}()
			if recovering {
				fixture.openFirst()
			}
			select {
			case <-driver.closing:
			case <-ctx.Done():
				t.Fatal("close owner did not reach the original driver")
			}
			if !recovering {
				_, err := driver.SendPrompt(ctx, "slow", input)
				require.NoError(t, err)
			}
			fixture.allowClose()
			short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			err := driver.pipe.Flush(short)
			stop()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			abandon()
			if stopping {
				require.ErrorContains(t, <-result, "runtime_stop_wait_abandoned")
				short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
				reconciled := make(chan error, 1)
				go func() { reconciled <- svc.ReconcileDelivery(short, "agent") }()
				select {
				case err := <-reconciled:
					stop()
					require.ErrorIs(t, err, context.DeadlineExceeded)
				case <-time.After(time.Second):
					stop()
					t.Fatal("delivery reconciliation waited for Stop past its deadline")
				}
			} else {
				require.ErrorContains(t, <-result, "lifecycle_wait_abandoned")
				waitForPeerPause()
			}
			fixture.openFirst()
			fixture.openSecond()
			require.Eventually(t, func() bool {
				current, err := svc.GetSession(slow)
				return err == nil && current.Status.State == "offline"
			}, 45*time.Second, 5*time.Millisecond, "the original close owner must finish after storage resumes")
			if stopping {
				stopped, err := svc.StopRuntime(ctx, "agent")
				require.NoError(t, err)
				require.Equal(t, "stopped", stopped.Status.State)
			} else {
				receipt, err := svc.SendPrompt(ctx, fast, input)
				require.NoError(t, err)
				require.EqualValues(t, "accepted", receipt.Submission)
				require.Eventually(t, func() bool {
					page, err := svc.ListHistoryEvents(fast, store.HistoryQuery{Limit: 400})
					return err == nil && len(page.Events) == peerAccepted+1
				}, time.Second, time.Millisecond)
			}
			fixture.checkHistory(t)
		})
	}
}

func (fixture readerProgressFixture) checkHistory(t *testing.T) {
	t.Helper()
	page, err := fixture.service.ListHistoryEvents(resource.SessionRef{SessionID: "slow"}, store.HistoryQuery{Limit: 400})
	require.NoError(t, err)
	require.Len(t, page.Events, fixture.driver.count)
	for index, fact := range page.Events {
		require.Equal(t, fixture.driver.sent[index].EventID, fact.EventID)
		require.Equal(t, fixture.driver.sent[index].SessionID, fact.SessionID)
		require.Equal(t, fixture.driver.sent[index].ItemID, fact.ItemID)
		require.Equal(t, fixture.driver.sent[index].Payload(), fact.Payload())
	}
	require.EqualValues(t, 1, fixture.driver.streamReads.Load())
}

func TestFailedCloseLeavesRetainedDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	fixture := newReaderProgressFixture(t, ctx, false)
	svc, driver := fixture.service, fixture.driver
	slow := resource.SessionRef{SessionID: "slow"}
	result := make(chan error, 1)
	go func() {
		_, err := svc.CloseSession(ctx, slow)
		result <- err
	}()
	select {
	case <-driver.closing:
	case <-ctx.Done():
		t.Fatal("close owner did not reach the original driver")
	}
	input := runtime.Input{Content: []events.ContentBlock{events.Text("probe")}}
	_, err := driver.SendPrompt(ctx, "slow", input)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := svc.SendPrompt(ctx, resource.SessionRef{SessionID: "fast"}, input)
		return err != nil
	}, time.Second, 5*time.Millisecond)
	driver.unknown.Store(true)
	fixture.allowClose()
	require.ErrorContains(t, <-result, "session_close_failed")
	short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	err = svc.ReconcileDelivery(short, "agent")
	stop()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	readAtPause := int(driver.factsRead.Load())
	require.Greater(t, readAtPause, 1)
	lastQueued := driver.sent[readAtPause-2].EventID
	drained := make(chan struct{})
	broadcast, err := svc.EventBroadcast(slow)
	require.NoError(t, err)
	require.NoError(t, broadcast.AddHandler(&observingHandler{handle: func(event events.SessionEvent) error {
		if event.EventID == lastQueued {
			close(drained)
		}
		return nil
	}}))
	fixture.openFirst()
	fixture.openSecond()
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatal("the queued prefix did not drain")
	}
	require.EqualValues(t, readAtPause, driver.factsRead.Load(), "neither the failed close nor the canceled reconciliation still owns a handoff")
	current, err := svc.GetSession(slow)
	require.NoError(t, err)
	require.EqualValues(t, "closing", current.Status.State)
	driver.unknown.Store(false)
	current, err = svc.CloseSession(ctx, slow)
	require.NoError(t, err)
	require.EqualValues(t, "offline", current.Status.State)
	fixture.checkHistory(t)
}
