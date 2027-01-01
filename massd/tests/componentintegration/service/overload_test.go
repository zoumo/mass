package componentintegration_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type overloadDriver struct {
	pipe               *runtimefixture.Outputs
	source, peerSource events.Source
	sent               []events.SessionEvent
	count              int
	closed             atomic.Int32
	unknown            atomic.Bool
	resumes            atomic.Int32
	streamReads        atomic.Int32

	delayedEnd *delayedEndStream
	stops      atomic.Int32
}

type delayedEndStream struct {
	*events.EventPipe
	observed chan struct{}
	deliver  chan struct{}
}

func (stream *delayedEndStream) Next(ctx context.Context) (events.StreamItem, error) {
	item, err := stream.EventPipe.Next(ctx)
	if err != nil && !errors.Is(err, io.EOF) {
		close(stream.observed)
		<-stream.deliver
	}
	return item, err
}

func retainedCloseFixture(t *testing.T) (*service.Service, *overloadDriver, func()) {
	t.Helper()
	return retainedCloseFixtureWithStream(t, nil)
}

func retainedCloseFixtureWithStream(t *testing.T, delayedEnd *delayedEndStream) (*service.Service, *overloadDriver, func()) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	driver := &overloadDriver{pipe: runtimefixture.NewOutputs(128), source: events.NewSource(), peerSource: events.NewSource(), count: 320}
	if delayedEnd != nil {
		driver.delayedEnd = delayedEnd
	}
	svc := service.NewWithOptions(st.Meta, &overloadStore{EventStore: st.Events, gate: gate}, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": overloadFactory{driver}}), service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
	t.Cleanup(func() {
		release()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if delayedEnd != nil {
			close(delayedEnd.deliver)
		}
		err := svc.Shutdown(ctx)
		wantState := "stopped"
		if delayedEnd == nil {
			assert.NoError(t, err)
		} else {
			wantState = "stopping"
			assert.ErrorContains(t, err, "original stream failed")
		}
		if delayedEnd == nil {
			assert.EqualValues(t, 1, driver.stops.Load())
		} else {
			assert.Zero(t, driver.stops.Load())
		}
		current, err := svc.GetRuntime("agent")
		if assert.NoError(t, err) {
			assert.Equal(t, wantState, current.Status.State)
		}
		assert.NoError(t, st.Close())
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	for _, name := range []string{"slow", "fast"} {
		_, err = svc.CreateSession(t.Context(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: name}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
		require.NoError(t, err)
	}
	ref := resource.SessionRef{Namespace: "one", Name: "slow"}
	_, err = svc.SendPrompt(t.Context(), ref, runtime.Input{Content: []events.ContentBlock{events.Text("marked facts")}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(ref)
		return err == nil && current.Status.State == "closing" && current.Status.Reason == "session_close_failed"
	}, 10*time.Second, 5*time.Millisecond)
	return svc, driver, release
}

// A drained delivery lane does not wait for SQLite projection.
func awaitOverloadHistory(t *testing.T, svc *service.Service, ref resource.SessionRef, count int) store.HistoryPage {
	t.Helper()
	var page store.HistoryPage
	require.Eventually(t, func() bool {
		var err error
		page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: count + 1})
		return err == nil && len(page.Events) == count
	}, 5*time.Second, 10*time.Millisecond)
	return page
}

func TestOverloadCloseResumesRetainedDelivery(t *testing.T) {
	svc, driver, release := retainedCloseFixture(t)
	slow := resource.SessionRef{Namespace: "one", Name: "slow"}
	original, err := svc.GetSession(slow)
	require.NoError(t, err)
	release()
	require.Eventually(t, func() bool {
		page, err := svc.ListHistoryEvents(slow, store.HistoryQuery{Limit: 10})
		return err == nil && len(page.Events) != 0
	}, time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	closed, err := svc.CloseSession(ctx, slow)
	require.NoError(t, err)
	require.EqualValues(t, "offline", closed.Status.State)
	again, err := svc.CloseSession(ctx, slow)
	require.NoError(t, err)
	require.EqualValues(t, "offline", again.Status.State)
	require.EqualValues(t, 2, driver.closed.Load(), "one timed-out attempt and one settled close")
	page := awaitOverloadHistory(t, svc, slow, driver.count)
	for index, fact := range page.Events {
		require.Equal(t, driver.sent[index].EventID, fact.EventID)
		require.Equal(t, fixture.ScopedItemID("slow", fmt.Sprintf("fact-%03d", index)), fact.ItemID)
		require.Equal(t, driver.sent[index].Payload(), fact.Payload())
	}
	resumed, err := svc.ResumeSession(ctx, slow)
	require.NoError(t, err)
	require.EqualValues(t, 1, driver.resumes.Load())
	require.Equal(t, original.Metadata.UID, resumed.Metadata.UID)
	require.Equal(t, original.Status.SessionID, resumed.Status.SessionID)
	fast := resource.SessionRef{Namespace: "one", Name: "fast"}
	_, err = svc.SendPrompt(ctx, fast, runtime.Input{Content: []events.ContentBlock{events.Text("healthy probe")}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		page, err := svc.ListHistoryEvents(fast, store.HistoryQuery{})
		return err == nil && len(page.Events) == 1
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 3, driver.streamReads.Load())
}

func TestOverloadTotalRetentionExhaustionRetainsOriginalDelivery(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	defer st.Close()
	gate := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(gate) })
	d := &overloadDriver{pipe: runtimefixture.NewOutputs(128), source: events.NewSource(), peerSource: events.NewSource(), count: 320}
	d.unknown.Store(true)
	svc := service.NewWithOptions(
		st.Meta, &overloadStore{EventStore: st.Events, gate: gate}, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": overloadFactory{d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	defer func() {
		release.Do(func() { close(gate) })
		d.unknown.Store(false)
		assert.NoError(t, svc.Shutdown(ctx))
	}()
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	for _, id := range []string{"slow", "fast"} {
		_, err = svc.CreateSession(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: id}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
		require.NoError(t, err)
	}
	slow := resource.SessionRef{Namespace: "one", Name: "slow"}
	fast := resource.SessionRef{Namespace: "one", Name: "fast"}
	b, err := svc.EventBroadcast(slow)
	require.NoError(t, err)
	headroom := make(chan struct{})
	drained := make(chan struct{})
	var delivered atomic.Int32
	require.NoError(t, b.AddHandler(&observingHandler{handle: func(e events.SessionEvent) error {
		if e.Persistent() {
			switch int(delivered.Add(1)) {
			case d.count / 2:
				close(headroom)
			case d.count:
				close(drained)
			}
		}
		return nil
	}}))
	input := runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}
	_, err = svc.SendPrompt(ctx, slow, input)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
		defer stop()
		return errors.Is(svc.ReconcileDelivery(short, "agent"), context.DeadlineExceeded)
	}, time.Second, 10*time.Millisecond, "finite closing reserve must retain an overflow rather than silently drop or grow")
	_, err = svc.SendPrompt(ctx, fast, input)
	require.NoError(t, err)
	awaitOverloadHistory(t, svc, fast, 1)
	release.Do(func() { close(gate) })
	// Drain enough of the queued events to accommodate the retained delivery
	// and the remaining stream tail when the reader resumes.
	select {
	case <-headroom:
	case <-ctx.Done():
		t.Fatalf("only %d events committed before resuming delivery: %v", delivered.Load(), ctx.Err())
	}
	require.NoError(t, svc.ReconcileDelivery(ctx, "agent"))
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatalf("only %d of %d events committed after resuming delivery: %v", delivered.Load(), d.count, ctx.Err())
	}
	page := awaitOverloadHistory(t, svc, slow, d.count)
	for i, e := range page.Events {
		require.Equal(t, d.sent[i].EventID, e.EventID)
		require.Equal(t, fixture.ScopedItemID("slow", fmt.Sprintf("fact-%03d", i)), e.ItemID)
		require.Equal(t, d.sent[i].Payload(), e.Payload())
	}
	d.unknown.Store(false)
	_, err = svc.CloseSession(ctx, slow)
	require.NoError(t, err)
	require.NoError(t, svc.Shutdown(ctx))
}

func (d *overloadDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *overloadDriver) Observe(pipe *events.EventPipe) events.Stream {
	d.streamReads.Add(1)
	if d.delayedEnd != nil {
		return &delayedEndStream{EventPipe: pipe, observed: d.delayedEnd.observed, deliver: d.delayedEnd.deliver}
	}
	return pipe
}

func (d *overloadDriver) ResumeSession(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	if id != "slow" || address.SessionName != id {
		return runtime.SessionInfo{}, errors.New("unexpected resume target")
	}
	d.resumes.Add(1)
	d.source = events.NewSource()
	return d.OpenSession(ctx, address, spec)
}

func (d *overloadDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *overloadDriver) OpenSession(ctx context.Context, a runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	source := d.source
	if a.SessionName == "fast" {
		source = d.peerSource
	}
	idle := events.Idle
	e, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   a.Namespace,
		SessionName: a.SessionName,
		SessionID:   a.SessionName,
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: idle}, source)
	if err != nil {
		return runtime.SessionInfo{}, err
	}
	if err := d.pipe.Send(ctx, e); err != nil {
		return runtime.SessionInfo{}, err
	}
	native := runtime.SessionInfo{SessionID: a.SessionName, Source: source}
	return native, nil
}

func (d *overloadDriver) CloseSession(ctx context.Context, id string) error {
	if id == "slow" {
		d.closed.Add(1)
		if d.unknown.Load() {
			return runtime.Unavailable("release unknown")
		}
	}
	err := d.pipe.Session("one", id).Flush(ctx)
	if err == nil && id == "slow" && d.delayedEnd != nil {
		d.pipe.Session("one", id).End(errors.New("original stream failed"))
	}
	return err
}

func (*overloadDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *overloadDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	d.stops.Add(1)
	return nil
}

func (d *overloadDriver) SendPrompt(ctx context.Context, id string, _ runtime.Input) (runtime.InputReceipt, error) {
	n := 1
	if id == "slow" {
		n = d.count
	}
	source := d.source
	if id == "fast" {
		source = d.peerSource
	}
	for i := range n {
		text := fmt.Sprintf("fact-%03d", i)
		e, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: id, SessionID: id, ItemID: text, Time: time.Now()}, events.AgentMessage{MessageID: text, Content: []events.ContentBlock{events.Text(text)}}, source)
		if err != nil {
			return runtime.InputReceipt{}, err
		}
		if id == "slow" {
			d.sent = append(d.sent, e)
		}
		if err := d.pipe.Send(ctx, e); err != nil {
			return runtime.InputReceipt{}, err
		}
	}
	return runtime.InputReceipt{Submission: "accepted", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

type overloadFactory struct{ d *overloadDriver }

func TestOverloadCloseSettlementFences(t *testing.T) {
	t.Run("peer closes before slow storage resumes", func(t *testing.T) {
		svc, driver, release := retainedCloseFixture(t)
		slow := resource.SessionRef{Namespace: "one", Name: "slow"}
		driver.pipe.Session("one", "fast").End(nil)
		require.Eventually(t, func() bool {
			fast, err := svc.GetSession(resource.SessionRef{Namespace: "one", Name: "fast"})
			return err == nil && fast.Status.Reason == "session_observation_lost"
		}, time.Second, time.Millisecond)
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		fast := resource.SessionRef{Namespace: "one", Name: "fast"}
		closed, err := svc.CloseSession(short, fast)
		require.NoError(t, err)
		require.EqualValues(t, "offline", closed.Status.State)
		stopped := make(chan error, 1)
		ctx, cancelStop := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancelStop()
		go func() {
			_, err := svc.StopRuntime(ctx, "agent")
			stopped <- err
		}()
		require.Eventually(t, func() bool {
			current, err := svc.GetRuntime("agent")
			return err == nil && current.Status.State == "stopping"
		}, time.Second, time.Millisecond)
		shortRetry, cancelRetry := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancelRetry()
		_, err = svc.CloseSession(shortRetry, slow)
		require.ErrorContains(t, err, "lifecycle_wait_abandoned")
		release()
		require.NoError(t, <-stopped)
		current, err := svc.GetSession(slow)
		require.NoError(t, err)
		require.EqualValues(t, "offline", current.Status.State)
		_ = awaitOverloadHistory(t, svc, slow, driver.count)
	})
	t.Run("broken stream remains unsettled", func(t *testing.T) {
		if os.Getenv("MASS_TEST_UNSETTLED_STREAM_CHILD") != "1" {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.v", "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$")
			child.Env = append(os.Environ(), "MASS_TEST_UNSETTLED_STREAM_CHILD=1")
			output, err := child.CombinedOutput()
			require.NoError(t, err, "%s", output)
			require.Contains(t, string(output), "--- PASS: "+t.Name())
			return
		}
		end := &delayedEndStream{observed: make(chan struct{}), deliver: make(chan struct{})}
		svc, driver, release := retainedCloseFixtureWithStream(t, end)
		release()
		slow := resource.SessionRef{Namespace: "one", Name: "slow"}
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		result := make(chan error, 1)
		go func() { _, err := svc.CloseSession(ctx, slow); result <- err }()
		select {
		case <-end.observed:
		case <-ctx.Done():
			t.Fatal("last routed fact was never acknowledged")
		}
		end.deliver <- struct{}{}
		require.ErrorContains(t, <-result, "session_close_failed")
		current, err := svc.GetSession(slow)
		require.NoError(t, err)
		require.EqualValues(t, "closing", current.Status.State)
		require.Equal(t, "session_close_failed", current.Status.Reason)
		page := awaitOverloadHistory(t, svc, slow, driver.count+1)
		for index, fact := range page.Events[:driver.count] {
			require.Equal(t, driver.sent[index].EventID, fact.EventID)
		}
		require.Equal(t, "observation_interrupted", page.Events[driver.count].Payload().(events.HistoryCoverage).Reason)
	})
}

func (f overloadFactory) Validate(runtime.Config) error { return nil }

func (overloadFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f overloadFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.d), nil
}

type overloadStore struct {
	service.EventStore
	gate        chan struct{}
	once        sync.Once
	unavailable atomic.Bool
	failed      chan struct{}
	failOnce    sync.Once
}

func (g *overloadStore) Append(id string, e []events.SessionEvent) (*string, error) {
	if len(e) != 0 && e[0].SessionName == "slow" && !e[0].Private() {
		g.once.Do(func() { <-g.gate })
		if g.unavailable.Load() {
			g.failOnce.Do(func() { close(g.failed) })
			return nil, errors.New("persistent storage unavailable")
		}
	}
	return g.EventStore.Append(id, e)
}

func TestOverloadIsolatesPeerBeforeStorageRelease(t *testing.T) {
	for _, mode := range []string{"storage", "required", "unavailable"} {
		required := mode == "required"
		for _, unknown := range []bool{false, true} {
			t.Run(fmt.Sprint(mode, "/releaseUnknown=", unknown), func(t *testing.T) {
				st, err := massdtest.OpenFileStores(t.TempDir(), false)
				require.NoError(t, err)
				defer st.Close()
				gate := make(chan struct{})
				var release sync.Once
				defer release.Do(func() { close(gate) })
				d := &overloadDriver{pipe: runtimefixture.NewOutputs(128), source: events.NewSource(), peerSource: events.NewSource(), count: 160}
				d.unknown.Store(unknown)
				var history service.EventStore = st.Events
				faultStore := &overloadStore{EventStore: st.Events, gate: gate, failed: make(chan struct{})}
				faultStore.unavailable.Store(mode == "unavailable")
				if !required {
					history = faultStore
				}
				svc := service.NewWithOptions(
					st.Meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": overloadFactory{d}}),
					service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
				)
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()
				defer func() {
					release.Do(func() { close(gate) })
					d.unknown.Store(false)
					settle, stop := context.WithTimeout(context.Background(), time.Second)
					defer stop()
					_ = svc.ReconcileDelivery(settle, "agent")
					if required {
						assert.Error(t, svc.Shutdown(settle))
					} else {
						assert.NoError(t, svc.Shutdown(settle))
					}
				}()
				_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
				require.NoError(t, err)
				_, err = svc.StartRuntime(ctx, "agent")
				require.NoError(t, err)
				for _, id := range []string{"slow", "fast"} {
					_, err = svc.CreateSession(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: id}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
					require.NoError(t, err)
				}
				slow := resource.SessionRef{Namespace: "one", Name: "slow"}
				fast := resource.SessionRef{Namespace: "one", Name: "fast"}
				b, e := svc.EventBroadcast(slow)
				require.NoError(t, e)
				drained := make(chan struct{})
				var delivered atomic.Int32
				var diagnosed atomic.Bool
				require.NoError(t, b.AddHandler(&observingHandler{handle: func(e events.SessionEvent) error {
					if e.Persistent() && int(delivered.Add(1)) == d.count {
						close(drained)
					}
					if failure, ok := e.Payload().(events.SessionError); ok && failure.Reason == "session_delivery_overloaded" {
						diagnosed.Store(true)
					}
					return nil
				}}))
				if required {
					var once sync.Once
					require.NoError(t, b.AddHandler(&observingHandler{required: true, handle: func(e events.SessionEvent) error {
						if e.Persistent() {
							once.Do(func() { <-gate })
							return errors.New("required failure after partial publish")
						}
						return nil
					}}))
				}
				h, e := transport.New(svc, withServiceTestWriteTimeout(transport.Options{Token: "fixture"}))
				require.NoError(t, e)
				defer h.Shutdown()
				server := httptest.NewServer(h)
				defer server.Close()
				c := newServiceTestClient(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", "fixture")
				defer c.Close()
				input := runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}
				err = fixture.DiscardResult(c.SendPromptV7(ctx, slow, input.WithID(), nil))
				require.NoError(t, err)
				require.Eventually(t, func() bool { r, e := svc.GetSession(slow); return e == nil && r.Status.State == "closing" }, time.Second, time.Millisecond, "saturation must fail only the slow Session")
				err = fixture.DiscardResult(c.SendPromptV7(ctx, slow, input.WithID(), nil))
				var public *runtime.OperationError
				require.ErrorAs(t, err, &public)
				switch public.Code {
				case "resource_exhausted":
					require.Contains(t, err.Error(), "session_delivery_overloaded")
				case "conflict":
					require.Equal(t, "session_resume_required", public.Reason)
				default:
					require.FailNow(t, "unexpected overloaded Session admission error", "%v", err)
				}
				require.Eventually(t, func() bool { return d.closed.Load() > 0 }, time.Second, time.Millisecond, "owned native close starts without waiting for blocked storage")
				err = fixture.DiscardResult(c.SendPromptV7(ctx, fast, input.WithID(), nil))
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					p, e := svc.ListHistoryEvents(fast, store.HistoryQuery{})
					return e == nil && len(p.Events) == 1
				}, time.Second, time.Millisecond, "healthy peer completes AFTER saturation and BEFORE gate release")
				release.Do(func() { close(gate) })
				if mode == "unavailable" {
					select {
					case <-faultStore.failed:
					case <-ctx.Done():
						t.Fatal("missing storage failure")
					}
					page, e := svc.ListHistoryEvents(slow, store.HistoryQuery{})
					require.NoError(t, e)
					require.Empty(t, page.Events, "persistent fault is not successful drain")
					short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
					_, e = svc.CloseSession(short, slow)
					stop()
					require.Error(t, e, "unknown release or persistent commit must stay unsettled")
					r, e := svc.GetSession(slow)
					require.NoError(t, e)
					require.EqualValues(t, "closing", r.Status.State)
					faultStore.unavailable.Store(false)
					require.Eventually(t, func() bool { return svc.ReconcileHistory(ctx, slow) == nil }, time.Second, 10*time.Millisecond)
				}
				// Publication follows the WAL commit for each event.
				select {
				case <-drained:
				case <-ctx.Done():
					t.Fatalf("only %d of %d events committed after releasing the gate: %v", delivered.Load(), d.count, ctx.Err())
				}
				page := awaitOverloadHistory(t, svc, slow, d.count)
				for i, e := range page.Events {
					require.Equal(t, fixture.ScopedItemID("slow", fmt.Sprintf("fact-%03d", i)), e.ItemID)
					require.Equal(t, d.sent[i].EventID, e.EventID)
					require.Equal(t, d.sent[i].Payload(), e.Payload())
				}
				if unknown {
					r, e := svc.GetSession(slow)
					require.NoError(t, e)
					require.EqualValues(t, "closing", r.Status.State)
					d.unknown.Store(false)
				}
				_, err = svc.CloseSession(ctx, slow)
				if required {
					require.ErrorContains(t, err, "session_close_failed")
				} else {
					require.NoError(t, err)
				}
				require.EqualValues(t, d.count, delivered.Load(), "partial required publication never replays already committed facts")
				require.True(t, diagnosed.Load(), "the local overload failure is published after storage settles")
				if !unknown {
					require.EqualValues(t, 1, d.closed.Load(), "confirmed native release is not repeated during settlement")
				}
				if required {
					require.Error(t, svc.Shutdown(ctx))
				} else {
					require.NoError(t, svc.Shutdown(ctx))
				}
			})
		}
	}
}

func (d *overloadDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
