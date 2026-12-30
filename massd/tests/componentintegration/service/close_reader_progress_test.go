package componentintegration_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	massfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type readerProgressDriver struct {
	*overloadDriver
	closing            chan struct{}
	release            chan struct{}
	entered            sync.Once
	pauseAtStop        bool
	factsRead          atomic.Int32
	opening            *readerProgressOpening
	firstAppendStarted <-chan struct{}
}

type readerProgressOpening struct {
	entered, closing chan struct{}
	unblockCleanup   chan struct{}
	closes           atomic.Int32
}

type readerProgressStore struct {
	service.EventStore
	first, second          chan struct{}
	markFirstAppendStarted func()
}

type readerProgressStream struct {
	events.Stream
	factsRead          *atomic.Int32
	firstAppendStarted <-chan struct{}
}

func (stream readerProgressStream) Next(ctx context.Context) (events.StreamItem, error) {
	if stream.factsRead.Load() == 1 {
		select {
		case <-stream.firstAppendStarted:
		case <-ctx.Done():
			return events.StreamItem{}, ctx.Err()
		}
	}
	item, err := stream.Stream.Next(ctx)
	if err == nil && item.Control == nil && item.Event.SessionID == "slow" && item.Event.Persistent() {
		stream.factsRead.Add(1)
	}
	return item, err
}

func (driver *readerProgressDriver) Observe(pipe *events.EventPipe) events.Stream {
	stream := driver.overloadDriver.Observe(pipe)
	return readerProgressStream{stream, &driver.factsRead, driver.firstAppendStarted}
}

func (history *readerProgressStore) Append(id string, batch []events.SessionEvent) (*string, error) {
	if len(batch) != 0 && batch[0].SessionName == "slow" {
		for _, event := range batch {
			message, ok := event.Payload().(events.AgentMessage)
			if !ok {
				continue
			}
			switch message.MessageID {
			case "fact-000":
				history.markFirstAppendStarted()
				<-history.first
			case "fact-001":
				<-history.second
			}
		}
	}
	return history.EventStore.Append(id, batch)
}

func (driver *readerProgressDriver) OpenSession(ctx context.Context, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	if address.SessionName == "opening" && driver.opening != nil {
		close(driver.opening.entered)
		<-ctx.Done()
		return runtime.SessionInfo{SessionID: address.SessionName, Source: events.NewSource()}, nil
	}
	return driver.overloadDriver.OpenSession(ctx, address, spec)
}

func (driver *readerProgressDriver) CloseSession(ctx context.Context, id string) error {
	if id == "opening" && driver.opening != nil {
		if driver.opening.closes.Add(1) == 1 {
			close(driver.opening.closing)
		}
		flushCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-driver.opening.unblockCleanup:
				cancel()
			case <-flushCtx.Done():
			}
		}()
		err := driver.pipe.Session("one", "opening").Flush(flushCtx)
		select {
		case <-driver.opening.unblockCleanup:
			return nil
		default:
			return err
		}
	}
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

func newReaderProgressFixture(t *testing.T, ctx context.Context, pauseAtStop bool, configure ...func(*service.Options)) readerProgressFixture {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false) //nolint:contextcheck // The fixture owns the stores for the lifetime of the test.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	firstAppendStarted := make(chan struct{})
	driver := &readerProgressDriver{
		overloadDriver:     &overloadDriver{pipe: runtimefixture.NewOutputs(1024), source: events.NewSource(), peerSource: events.NewSource(), count: 320},
		closing:            make(chan struct{}),
		release:            make(chan struct{}),
		pauseAtStop:        pauseAtStop,
		firstAppendStarted: firstAppendStarted,
	}
	first, second := make(chan struct{}), make(chan struct{})
	fixture := readerProgressFixture{
		driver:     driver,
		openFirst:  sync.OnceFunc(func() { close(first) }),
		openSecond: sync.OnceFunc(func() { close(second) }),
		allowClose: sync.OnceFunc(func() { close(driver.release) }),
	}
	history := &readerProgressStore{
		EventStore: st.Events, first: first, second: second,
		markFirstAppendStarted: sync.OnceFunc(func() { close(firstAppendStarted) }),
	}
	var opts service.Options
	for _, apply := range configure {
		apply(&opts)
	}
	fixture.service = service.NewWithOptions(st.Meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": liveConfigFactory{driver}}), opts)
	t.Cleanup(func() {
		fixture.openFirst()
		fixture.openSecond()
		fixture.allowClose()
		driver.unknown.Store(false)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		require.NoError(t, fixture.service.Shutdown(cleanup))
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
			slow := resource.SessionRef{Namespace: "one", Name: "slow"}
			fast := resource.SessionRef{Namespace: "one", Name: "fast"}
			input := runtime.Input{Content: []events.ContentBlock{events.Text("probe")}}
			recovering := scenario == "pause after handoff"
			stopping := scenario == "stop before pause" || driver.pauseAtStop
			peerAccepted := 0
			checkPeer := func() {
				t.Helper()
				_, err := svc.SendPrompt(ctx, fast, input)
				require.NoError(t, err)
				peerAccepted++
			}
			if recovering {
				driver.unknown.Store(true)
				_, err := svc.SendPrompt(ctx, slow, input)
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					current, err := svc.GetSession(slow)
					return err == nil && current.Status.Reason == "session_close_failed"
				}, time.Second, time.Millisecond)
				checkPeer()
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
				if driver.pauseAtStop {
					require.Error(t, err)
					fixture.allowClose()
					require.NoError(t, <-result)
					return
				}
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
				checkPeer()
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
				require.Equal(t, "accepted", receipt.Submission)
				require.Eventually(t, func() bool {
					page, err := svc.ListHistoryEvents(fast, store.HistoryQuery{Limit: 400})
					return err == nil && len(page.Events) == 1 && peerAccepted > 0
				}, time.Second, time.Millisecond)
			}
			fixture.checkHistory(t)
		})
	}
}

func TestRuntimeStopWithPausedReader(t *testing.T) {
	for _, scenario := range []string{"pending create", "pending create after queue drains", "no pending create"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			telemetry := newServiceTelemetryFixture(t)
			fixture := newReaderProgressFixture(t, ctx, false, telemetry.configure)
			svc, driver := fixture.service, fixture.driver
			fixture.allowClose()
			slow := resource.SessionRef{Namespace: "one", Name: "slow"}
			opening := resource.SessionRef{Namespace: "one", Name: "opening"}
			broadcast, err := svc.EventBroadcast(slow)
			require.NoError(t, err)
			var published []string
			var publishedCount atomic.Int32
			require.NoError(t, broadcast.AddHandler(&observingHandler{handle: func(event events.SessionEvent) error {
				if event.Persistent() {
					published = append(published, event.EventID)
					publishedCount.Add(1)
				}
				return nil
			}}))
			var created chan error
			if scenario != "no pending create" {
				driver.opening = &readerProgressOpening{entered: make(chan struct{}), closing: make(chan struct{}), unblockCleanup: make(chan struct{})}
				t.Cleanup(func() {
					close(driver.opening.unblockCleanup)
					if t.Failed() {
						fixture.openFirst()
						fixture.openSecond()
						cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
						defer cancel()
						fixture.allowClose()
						driver.unknown.Store(false)
						_, _ = svc.StopRuntime(cleanup, "agent")
						_, _ = svc.CloseSession(cleanup, slow)
					}
				})
				created = make(chan error, 1)
				go func() {
					_, err := svc.CreateSession(ctx, resource.Session{
						Metadata: resource.Metadata{Namespace: opening.Namespace, Name: opening.Name},
						Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
					})
					created <- err
				}()
				select {
				case <-driver.opening.entered:
				case <-ctx.Done():
					t.Fatal("the original create never reached native open")
				}
			}
			driver.unknown.Store(true)
			input := runtime.Input{Content: []events.ContentBlock{events.Text("marked facts")}}
			_, err = svc.SendPrompt(ctx, slow, input)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				current, err := svc.GetSession(slow)
				return err == nil && current.Status.Reason == "session_close_failed" && len(telemetry.spans("mass.session.close")) == 1
			}, time.Second, time.Millisecond, "the original overload close must finish before Stop can retry it")
			closeSpan := telemetry.spans("mass.session.close")[0]
			require.Contains(t, closeSpan.Attributes(), attribute.String("trigger", "overload"))
			require.Contains(t, closeSpan.Attributes(), attribute.String("outcome", "outcome_unknown"))
			require.Eventually(t, func() bool { return driver.factsRead.Load() >= 257 }, time.Second, time.Millisecond)
			_, err = svc.SendPrompt(ctx, resource.SessionRef{Namespace: "one", Name: "fast"}, input)
			require.NoError(t, err)
			driver.unknown.Store(false)
			readAtPause := driver.factsRead.Load()
			require.Less(t, readAtPause, int32(driver.count))
			if scenario == "pending create after queue drains" {
				fixture.openFirst()
				fixture.openSecond()
				require.Eventually(t, func() bool {
					return publishedCount.Load() == readAtPause-1
				}, 30*time.Second, 5*time.Millisecond, "all facts before the retained event must finish before Stop")
			}

			if created == nil {
				fixture.openFirst()
				fixture.openSecond()
				_, err := svc.StopRuntime(ctx, "agent")
				require.NoError(t, err)
				fixture.checkHistory(t)
				return
			}
			type stopResult struct {
				value resource.Runtime
				err   error
			}
			stopped := make(chan stopResult, 1)
			go func() {
				value, err := svc.StopRuntime(ctx, "agent")
				stopped <- stopResult{value, err}
			}()
			select {
			case <-driver.opening.closing:
			case <-ctx.Done():
				t.Fatal("Stop did not cancel native open and reach the original create cleanup")
			}
			if scenario == "pending create" {
				require.Zero(t, driver.stops.Load(), "Driver Stop must wait for opening cleanup")
			}
			fixture.openFirst()
			require.Eventually(t, func() bool {
				return driver.factsRead.Load() > readAtPause || len(stopped) != 0
			}, 5*time.Second, time.Millisecond, "one freed lane slot must let the original reader continue")
			if driver.factsRead.Load() <= readAtPause {
				result := <-stopped
				require.NoError(t, result.err, "Stop returned before the original reader resumed")
				t.Fatalf("Stop returned %q before the original reader resumed", result.value.Status.State)
			}
			fixture.openSecond()
			select {
			case result := <-stopped:
				require.NoError(t, result.err)
				require.Equal(t, "stopped", result.value.Status.State)
			case <-ctx.Done():
				t.Fatal("Stop did not finish after the queue became writable")
			}
			require.ErrorContains(t, <-created, "create_outcome_unconfirmed")
			require.EqualValues(t, 1, driver.opening.closes.Load())
			require.EqualValues(t, 1, driver.stops.Load())
			_, err = svc.GetSession(opening)
			require.ErrorIs(t, err, store.ErrNotFound)
			fixture.checkHistory(t)
			require.Len(t, published, driver.count)
			for index, fact := range driver.sent {
				require.Equal(t, fact.EventID, published[index])
			}
		})
	}
}

func (fixture readerProgressFixture) checkHistory(t *testing.T) {
	t.Helper()
	last := fixture.driver.sent[fixture.driver.count-1]
	page := massfixture.AwaitHistory(t, last.EventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = fixture.service.ListHistoryEvents(resource.SessionRef{Namespace: "one", Name: "slow"}, store.HistoryQuery{Limit: 400})
		return err
	})
	require.Len(t, page.Events, fixture.driver.count)
	current := mustSession(t, fixture.service, resource.SessionRef{Namespace: "one", Name: "slow"})
	for index, fact := range page.Events {
		require.Equal(t, fixture.driver.sent[index].EventID, fact.EventID)
		require.Equal(t, current.Status.SessionID, fact.SessionID)
		require.Equal(t, massfixture.ScopedItemID(current.Status.NativeID, fixture.driver.sent[index].ItemID), fact.ItemID)
		require.Equal(t, fixture.driver.sent[index].Payload(), fact.Payload())
	}
	wantStreams := 2
	if fixture.driver.opening != nil {
		wantStreams++
	}
	require.EqualValues(t, wantStreams, fixture.driver.streamReads.Load())
}

func TestFailedCloseLeavesRetainedDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	fixture := newReaderProgressFixture(t, ctx, false)
	svc, driver := fixture.service, fixture.driver
	slow := resource.SessionRef{Namespace: "one", Name: "slow"}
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
	require.Eventually(t, func() bool { return driver.factsRead.Load() >= 129 }, time.Second, time.Millisecond)
	_, err = svc.SendPrompt(ctx, resource.SessionRef{Namespace: "one", Name: "fast"}, input)
	require.NoError(t, err)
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

func (driver *readerProgressDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return driver.OpenSession(ctx, address, request.Spec)
	}
	return driver.overloadDriver.Open(ctx, address, request)
}
