package componentintegration_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type ticket06FailingPublication struct {
	mu   sync.Mutex
	seen []string
	ids  []string
}

func (*ticket06FailingPublication) Required() bool { return true }
func (*ticket06FailingPublication) Close() error   { return nil }
func (h *ticket06FailingPublication) Handle(e events.SessionEvent) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	message, ok := e.Payload().(events.AgentMessage)
	h.ids = append(h.ids, e.EventID)
	if !ok {
		return nil
	}
	h.seen = append(h.seen, message.MessageID)
	if message.MessageID == "failed" {
		return errors.New("required delivery failed")
	}
	return nil
}

// Both consumers attach before the Driver proves the resume. The idle update
// follows the terminal control in the same lane and bounds the observation.
func TestLoadPublishesOnlyHistoryFactsAndLiveEvents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		records int
	}{{"empty", 0}, {"one fact", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, st.Close()) })
			svc, d := ticket06FaultService(t, st.Meta, st.Events)
			receipt, b := acceptFaultLoad(t, svc, d)
			ctx := ticket06FaultContext(t)
			ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
			broadcast, err := svc.EventBroadcast(ref)
			require.NoError(t, err)
			required := &ticket06FailingPublication{}
			require.NoError(t, broadcast.AddHandler(required))
			sub, err := broadcast.Subscribe()
			require.NoError(t, err)
			defer sub.Close()

			require.NoError(t, d.marker(ctx, b, "started"))
			if tc.records != 0 {
				require.NoError(t, d.emit(ctx, b, "saved", events.AgentMessage{MessageID: "saved", Content: []events.ContentBlock{events.Text("retained")}}, true))
			}
			require.NoError(t, d.marker(ctx, b, "native_completed"))
			history := ticket06FaultHistory(t, svc, ref, tc.records)
			var ids []string
			for index := 0; index <= tc.records; index++ {
				select {
				case event := <-sub.Events():
					ids = append(ids, event.EventID)
					if index < tc.records {
						require.Equal(t, history[index].EventID, event.EventID)
						require.Equal(t, "agent.message", event.Type())
						require.NotNil(t, event.Replay)
						require.Equal(t, receipt.LoadID, event.Replay.LoadID)
						require.Equal(t, "saved", event.Replay.NativeRecordID)
					} else {
						require.Equal(t, "session.state_update", event.Type())
						require.Nil(t, event.Replay)
					}
				case <-ctx.Done():
					t.Fatal("timed out waiting for public history and live state")
				}
			}
			required.mu.Lock()
			seen := append([]string(nil), required.ids...)
			required.mu.Unlock()
			require.Equal(t, ids, seen)
			r, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.True(t, r.Status.HistoryLoad.NativeResumed)
			require.True(t, r.Status.HistoryLoad.NativeCompleted)
			require.True(t, r.Status.HistoryLoad.DeliveryCompleted)
			require.Equal(t, "completed", r.Status.HistoryLoad.Phase)
		})
	}
}

func TestTicket06FailedPublicationCannotBeOvertaken(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	_, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.Eventually(t, func() bool { r, e := svc.GetSession(ref); return e == nil && r.Status.HistoryLoad.NativeResumed }, time.Second, time.Millisecond)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	handler := &ticket06FailingPublication{}
	require.NoError(t, broadcast.AddHandler(handler))
	for _, id := range []string{"failed", "later"} {
		require.NoError(t, d.emit(ticket06FaultContext(t), b, id, events.AgentMessage{MessageID: id, Content: []events.ContentBlock{events.Text(id)}}, true))
	}
	ticket06FaultHistory(t, svc, ref, 2)
	require.Eventually(t, func() bool { r, e := svc.GetSession(ref); return e == nil && r.Status.HistoryLoad.CleanupCompleted }, time.Second, time.Millisecond)
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "failed", r.Status.HistoryLoad.Phase)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
	_, err = svc.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("must remain fenced")}})
	require.Error(t, err)
	handler.mu.Lock()
	defer handler.mu.Unlock()
	require.Equal(t, []string{"failed"}, handler.seen, "later facts stay durable but cannot overtake a failed required publish")
}

func TestTicket06UnexpectedDriverEOFIsNotHistoryCompletion(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	_, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved", events.AgentMessage{MessageID: "saved", Content: []events.ContentBlock{events.Text("partial")}}, true))
	ticket06FaultHistory(t, svc, ref, 1)
	d.pipe.End(nil)
	require.Eventually(t, func() bool { r, e := svc.GetSession(ref); return e == nil && r.Status.HistoryLoad.Phase == "failed" }, time.Second, time.Millisecond)
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, r.Status.HistoryLoad.NativeCompleted)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
}

// The write took effect, but its acknowledgement was lost. Readback, not a
// second create or native import, must resolve the durable acceptance boundary.
type ticket06UnknownCreate struct {
	metastore.MetaStore
	calls int
}

func (m *ticket06UnknownCreate) CreateSession(r resource.Session) (resource.Session, error) {
	m.calls++
	saved, err := m.MetaStore.CreateSession(r)
	if err != nil {
		return saved, err
	}
	return resource.Session{}, errors.New("metadata acknowledgement lost")
}

func TestTicket06AcceptanceResolvesUnknownMetadataByReadback(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	meta := &ticket06UnknownCreate{MetaStore: st.Meta}
	d := &ticket06FaultDriver{pipe: runtimefixture.NewOutputs(16), bindings: map[string]*ticket06FaultBinding{}, loading: make(chan *ticket06FaultBinding, 1)}
	svc := service.NewWithOptions(
		meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fault-peer": ticket06FaultFactory{d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = svc.Shutdown(c)
		d.pipe.End(nil)
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fault-peer", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ticket06FaultContext(t), "agent")
	require.NoError(t, err)
	receipt, err := svc.LoadSession(ticket06FaultContext(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: "/remote", SessionID: "native-import"})
	require.NoError(t, err)
	require.Equal(t, 1, meta.calls)
	require.NotEmpty(t, receipt.LoadID)
	select {
	case b := <-d.loading:
		require.Equal(t, receipt.LoadID, b.loadID)
	case <-ticket06FaultContext(t).Done():
		t.Fatal("resolved acceptance never produced native load")
	}
}

type ticket06AppendFailure struct {
	service.EventStore
	failed atomic.Bool
}

func (h *ticket06AppendFailure) Append(id string, records []events.SessionEvent) (*string, error) {
	if len(records) != 0 && records[0].Replay != nil && records[0].SessionName == "imported" && !h.failed.Swap(true) {
		return nil, errors.New("original append unavailable")
	}
	return h.EventStore.Append(id, records)
}

type holdFailedHistoryStatus struct {
	metastore.MetaStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *holdFailedHistoryStatus) UpdateSession(r resource.Session) (resource.Session, error) {
	saved, err := m.MetaStore.UpdateSession(r)
	if err == nil && r.Status.HistoryLoad != nil && r.Status.HistoryLoad.Phase == "failed" {
		m.once.Do(func() {
			close(m.entered)
			<-m.release
		})
	}
	return saved, err
}

func TestTicket06AppendFailureRequiresExplicitOriginalUUIDSettlement(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, &ticket06AppendFailure{EventStore: st.Events})
	_, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved", events.AgentMessage{MessageID: "saved", Content: []events.ContentBlock{events.Text("original fact")}}, true))
	require.Eventually(t, func() bool { r, e := svc.GetSession(ref); return e == nil && r.Status.HistoryLoad.Phase == "failed" }, time.Second, time.Millisecond)
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, r.Status.HistoryLoad.CleanupCompleted, "an unresolved append remains owned")
	require.NoError(t, svc.ReconcileHistory(ticket06FaultContext(t), ref))
	page := ticket06FaultHistory(t, svc, ref, 1)
	require.Equal(t, events.Text("original fact"), page[0].Payload().(events.AgentMessage).Content[0])
	require.Eventually(t, func() bool {
		current, e := svc.GetSession(ref)
		return e == nil && current.Status.HistoryLoad.CleanupCompleted && current.Status.HistoryLoad.LastCommittedEventID == page[0].EventID
	}, time.Second, time.Millisecond)
	r, err = svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "failed", r.Status.HistoryLoad.Phase)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
}

func TestTicket06AppendFailureExposesCommitBeforeFailedStatus(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	hold := &holdFailedHistoryStatus{
		MetaStore: st.Meta,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	svc, d := ticket06FaultService(t, hold, &ticket06AppendFailure{EventStore: st.Events})
	_, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved", events.AgentMessage{MessageID: "saved", Content: []events.ContentBlock{events.Text("original fact")}}, true))

	select {
	case <-hold.entered:
	case <-ticket06FaultContext(t).Done():
		t.Fatal("history failure status was not written")
	}
	ctx := ticket06FaultContext(t)
	reconciled := make(chan error, 1)
	go func() { reconciled <- svc.ReconcileHistory(ctx, ref) }()
	select {
	case err := <-reconciled:
		t.Fatalf("reconciliation ran before the failed status write returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(hold.release)
	select {
	case err := <-reconciled:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("explicit reconciliation did not settle")
	}
}

type rejectLoadCompletion struct{ metastore.MetaStore }

func (m rejectLoadCompletion) UpdateSession(r resource.Session) (resource.Session, error) {
	if h := r.Status.HistoryLoad; h != nil && h.Phase == "completed" {
		return resource.Session{}, errors.New("completion write rejected")
	}
	return m.MetaStore.UpdateSession(r)
}

func TestLoadCompletionWriteFailureKeepsInputFenced(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, driver := ticket06FaultService(t, rejectLoadCompletion{st.Meta}, st.Events)
	_, b := ticket06FaultLoad(t, svc, driver)
	ctx := ticket06FaultContext(t)
	require.NoError(t, driver.marker(ctx, b, "native_completed"))
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.Eventually(t, func() bool {
		r, err := svc.GetSession(ref)
		return err == nil && r.Status.HistoryLoad.CleanupCompleted
	}, time.Second, time.Millisecond)
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "failed", r.Status.HistoryLoad.Phase)
	require.True(t, r.Status.HistoryLoad.NativeCompleted)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
	_, err = svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("must remain fenced")}})
	require.Error(t, err)
}

func TestCompletedLoadLivePublishFailureDoesNotSilenceLaterFacts(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	_, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.marker(ticket06FaultContext(t), b, "native_completed"))
	// Completion resets state to unknown; the peer emits idle after its terminal
	// marker. Observe that idle before registering the handler so its empty
	// ItemID cannot race into the two live-message publication assertions.
	require.Eventually(t, func() bool {
		r, e := svc.GetSession(ref)
		return e == nil && r.Status.HistoryLoad.Phase == "completed" && r.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	handler := &ticket06FailingPublication{}
	require.NoError(t, broadcast.AddHandler(handler))
	for _, id := range []string{"failed", "later"} {
		require.NoError(t, d.emit(ticket06FaultContext(t), b, id, events.AgentMessage{MessageID: id, Content: []events.ContentBlock{events.Text(id)}}, false))
	}
	page := ticket06FaultHistory(t, svc, ref, 2)
	require.NotEqual(t, page[0].EventID, page[1].EventID)
	require.Equal(t, []string{"failed", "later"}, []string{page[0].Payload().(events.AgentMessage).MessageID, page[1].Payload().(events.AgentMessage).MessageID})
	require.Eventually(t, func() bool { handler.mu.Lock(); defer handler.mu.Unlock(); return len(handler.seen) == 2 }, time.Second, time.Millisecond, "live required publish error must not permanently suppress later delivery")
	handler.mu.Lock()
	require.Equal(t, []string{"failed", "later"}, handler.seen)
	require.Equal(t, []string{page[0].EventID, page[1].EventID}, handler.ids, "required publication and history preserve original UUIDs")
	handler.mu.Unlock()
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "completed", r.Status.HistoryLoad.Phase)
}
