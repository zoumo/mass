package componentintegration_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

// This peer controls the public Driver stream, not Service delivery internals.
// A page is produced only when the test explicitly admits it; native cleanup
// uncertainty is independent of the history-read terminal marker.
type ticket06FaultBinding struct {
	id, loadID string
	address    runtime.Address
	source     events.Source
	terminal   bool
	readDone   bool
	closed     bool
}

type ticket06FaultDriver struct {
	mu             sync.Mutex
	pipe           *runtimefixture.Outputs
	bindings       map[string]*ticket06FaultBinding
	loading        chan *ticket06FaultBinding
	cleanupUnknown bool
}

func (d *ticket06FaultDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*ticket06FaultDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *ticket06FaultDriver) Replay(_ context.Context, id string, a runtime.Address, _ runtime.SessionSpec, loadID string) error {
	b := &ticket06FaultBinding{id: id, loadID: loadID, address: a, source: events.NewSource()}
	d.mu.Lock()
	d.bindings[id] = b
	d.mu.Unlock()
	d.loading <- b
	return nil
}

func (d *ticket06FaultDriver) OpenSession(ctx context.Context, a runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	b := &ticket06FaultBinding{id: a.SessionName, address: a, source: events.NewSource()}
	d.mu.Lock()
	d.bindings[b.id] = b
	d.mu.Unlock()
	if err := d.state(ctx, b, events.Idle); err != nil {
		return runtime.SessionInfo{}, err
	}
	return runtime.SessionInfo{SessionID: b.id, Source: b.source}, nil
}

func (d *ticket06FaultDriver) ResumeSession(ctx context.Context, id string, a runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	b := &ticket06FaultBinding{id: id, address: a, source: events.NewSource()}
	d.mu.Lock()
	d.bindings[id] = b
	d.mu.Unlock()
	if err := d.state(ctx, b, events.Idle); err != nil {
		return runtime.SessionInfo{}, err
	}
	return runtime.SessionInfo{SessionID: id, Source: b.source}, nil
}

func (d *ticket06FaultDriver) emit(ctx context.Context, b *ticket06FaultBinding, item string, p events.Payload, replay bool) error {
	base := events.EventBase{EventID: uuid.NewString(), Namespace: b.address.Namespace, SessionName: b.address.SessionName, SessionID: b.id, ItemID: item, Time: time.Now().UTC()}
	if replay {
		base.Replay = &events.ReplaySource{LoadID: b.loadID, NativeRecordID: item, NativeParentID: "saved-turn"}
	}
	e, err := events.NewEvent(base, p, b.source)
	if err != nil {
		return err
	}
	return d.pipe.Send(ctx, e)
}

func (d *ticket06FaultDriver) marker(ctx context.Context, b *ticket06FaultBinding, phase string) error {
	p := events.LoadControl{Namespace: b.address.Namespace, SessionName: b.address.SessionName, SessionID: b.id, Source: b.source, LoadID: b.loadID, Phase: phase}
	if phase == "started" || phase == "native_completed" {
		p.ResumedSession = &events.ResumedSession{SessionID: b.id, EffectiveTools: agent.EffectiveTools{Elicitation: true}}
	}
	if phase == "native_completed" {
		d.mu.Lock()
		b.terminal = true
		b.readDone = true
		d.mu.Unlock()
	}
	if err := d.pipe.SendLoadControl(ctx, p); err != nil {
		return err
	}
	if phase == "native_completed" {
		return d.state(ctx, b, events.Idle)
	}
	return nil
}

// This peer returns idle once a load reaches its native terminal and after each
// prompt so lifecycle and delivery behavior can be observed independently.
func (d *ticket06FaultDriver) state(ctx context.Context, b *ticket06FaultBinding, state events.SessionState) error {
	e, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   b.address.Namespace,
		SessionName: b.address.SessionName,
		SessionID:   b.id,
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: state}, b.source)
	if err != nil {
		return err
	}
	return d.pipe.Send(ctx, e)
}

func (d *ticket06FaultDriver) CancelHistoryLoad(ctx context.Context, id, loadID string) error {
	d.mu.Lock()
	b := d.bindings[id]
	if b == nil || b.loadID != loadID {
		d.mu.Unlock()
		return runtime.FailedPrecondition("wrong original load")
	}
	terminal := b.terminal
	b.terminal = true
	unknown := d.cleanupUnknown
	if !unknown {
		b.closed = true
	}
	d.mu.Unlock()
	if !terminal {
		if err := d.marker(ctx, b, "canceled"); err != nil {
			return err
		}
	}
	if unknown {
		return runtime.Unavailable("owned recovery release unknown")
	}
	return d.pipe.Flush(ctx)
}

func (d *ticket06FaultDriver) CloseSession(ctx context.Context, id string) error {
	d.mu.Lock()
	b := d.bindings[id]
	if b != nil && b.loadID != "" && !b.closed && !b.readDone {
		d.mu.Unlock()
		return runtime.ErrWorkUnsettled
	}
	if b != nil {
		b.closed = true
	}
	d.mu.Unlock()
	return d.pipe.Flush(ctx)
}

func (*ticket06FaultDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{}, runtime.FailedPrecondition("ordinary cancel cannot settle a history read")
}

func (d *ticket06FaultDriver) SendPrompt(ctx context.Context, id string, _ runtime.Input) (runtime.InputReceipt, error) {
	d.mu.Lock()
	b := d.bindings[id]
	closed := b == nil || b.closed
	d.mu.Unlock()
	if closed {
		return runtime.InputReceipt{}, runtime.FailedPrecondition("native connection closed")
	}
	if err := d.emit(ctx, b, uuid.NewString(), events.AgentMessage{MessageID: uuid.NewString(), Content: []events.ContentBlock{events.Text("healthy live work")}}, false); err != nil {
		return runtime.InputReceipt{}, err
	}
	if err := d.state(ctx, b, events.Idle); err != nil {
		return runtime.InputReceipt{}, err
	}
	return runtime.InputReceipt{Submission: "live-turn", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}
func (d *ticket06FaultDriver) Stop(context.Context) error { d.pipe.End(nil); return nil }

type ticket06FaultFactory struct{ d *ticket06FaultDriver }

func (ticket06FaultFactory) Validate(runtime.Config) error { return nil }

func (ticket06FaultFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f ticket06FaultFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.d), nil
}

func ticket06FaultContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func ticket06FaultService(t *testing.T, meta metastore.MetaStore, history service.EventStore, configure ...func(*service.Options)) (*service.Service, *ticket06FaultDriver) {
	t.Helper()
	svc, d := ticket06FaultOwner(t, meta, history, configure...)
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fault-peer", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ticket06FaultContext(t), "agent")
	require.NoError(t, err)
	return svc, d
}

func ticket06FaultOwner(t *testing.T, meta metastore.MetaStore, history service.EventStore, configure ...func(*service.Options)) (*service.Service, *ticket06FaultDriver) {
	t.Helper()
	d := &ticket06FaultDriver{pipe: runtimefixture.NewOutputs(16), bindings: map[string]*ticket06FaultBinding{}, loading: make(chan *ticket06FaultBinding, 1)}
	options := service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout}
	for _, apply := range configure {
		apply(&options)
	}
	svc := service.NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fault-peer": ticket06FaultFactory{d}}), options)
	t.Cleanup(func() {
		// No OS resource is created by this peer. Even a red ownership assertion
		// must end its public stream before Store teardown.
		d.mu.Lock()
		for _, b := range d.bindings {
			b.closed = true
		}
		d.cleanupUnknown = false
		d.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
		d.pipe.End(nil)
	})
	return svc, d
}

func TestTicket06CompletedLoadCancelCannotTouchLiveWork(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	receipt, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved-first", events.UserMessage{MessageID: "saved-first", Content: []events.ContentBlock{events.Text("retained first page")}}, true))
	require.NoError(t, d.marker(ticket06FaultContext(t), b, "native_completed"))
	require.Eventually(t, func() bool {
		r, e := svc.GetSession(ref)
		return e == nil && r.Status.HistoryLoad.Phase == "completed" && r.Status.HistoryLoad.DeliveryCompleted
	}, 3*time.Second, 10*time.Millisecond)
	_, err = svc.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("first live input")}})
	require.NoError(t, err)
	ticket06FaultHistory(t, svc, ref, 2)
	for _, loadID := range []string{"stale-other-load", receipt.LoadID} {
		_, err = svc.CancelHistoryLoad(ticket06FaultContext(t), ref, loadID)
		require.Error(t, err, "a stale or completed load cannot cancel the live connection")
	}
	_, err = svc.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("second live input")}})
	require.NoError(t, err, "rejected load cancellation must leave subsequent live work usable")
	records := ticket06FaultHistory(t, svc, ref, 3)
	require.Equal(t, events.Text("healthy live work"), records[2].Payload().(events.AgentMessage).Content[0])
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "completed", r.Status.HistoryLoad.Phase)
	require.True(t, r.Status.HistoryLoad.DeliveryCompleted)
}

type completionAckMeta struct {
	metastore.MetaStore
	gate *ticket06DrainGate
}

func (m *completionAckMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	saved, err := m.MetaStore.UpdateSession(r)
	if err == nil && saved.Status.HistoryLoad != nil && saved.Status.HistoryLoad.DeliveryCompleted && saved.Status.State == events.Unknown {
		m.gate.wait()
	}
	return saved, err
}

func TestCompletedLoadAcceptsWorkWhenCompletionWriteSettles(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	gate := &ticket06DrainGate{entered: make(chan struct{}), release: make(chan struct{})}
	svc, driver := ticket06FaultService(t, &completionAckMeta{MetaStore: st.Meta, gate: gate}, st.Events)
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	_, binding := ticket06FaultLoad(t, svc, driver)
	ctx := ticket06FaultContext(t)
	require.NoError(t, driver.marker(ctx, binding, "native_completed"))
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("completion write did not reach the acknowledgement gate")
	}
	ref := resource.SessionRef{Namespace: binding.address.Namespace, Name: binding.address.SessionName}
	session, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.True(t, session.Status.HistoryLoad.DeliveryCompleted)
	require.Equal(t, &agent.Capabilities{}, session.Status.Capabilities)
	require.Equal(t, &agent.EffectiveTools{Elicitation: true}, session.Status.EffectiveTools)

	done := make(chan error, 1)
	go func() {
		_, err := svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("first live input")}})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("prompt finished before the completion write settled: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("prompt did not finish after the completion write settled")
	}
}

func TestTicket06FreshServiceRetainsUnresolvedLoadFence(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	d.mu.Lock()
	d.cleanupUnknown = true
	d.mu.Unlock()
	receipt, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved-first", events.UserMessage{MessageID: "saved-first", Content: []events.ContentBlock{events.Text("retained first page")}}, true))
	before := ticket06FaultHistory(t, svc, ref, 1)
	_, err = svc.CancelHistoryLoad(ticket06FaultContext(t), ref, receipt.LoadID)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		r, e := svc.GetSession(ref)
		return e == nil && r.Status.HistoryLoad.Phase == "canceled" && !r.Status.HistoryLoad.CleanupCompleted
	}, 3*time.Second, 10*time.Millisecond)
	// Construct a new owner from durable resources, with no original in-memory
	// load lane. Unknown ownership must not be replaced by a new runtime.
	fresh, _ := ticket06FaultOwner(t, st.Meta, st.Events)
	_, err = fresh.StartRuntime(ticket06FaultContext(t), "agent")
	require.Error(t, err, "fresh Service must retain the unresolved original runtime responsibility")
	r, err := fresh.GetSession(ref)
	require.NoError(t, err)
	require.NotNil(t, r.Status.HistoryLoad)
	require.Equal(t, receipt.LoadID, r.Status.HistoryLoad.LoadID)
	require.Equal(t, "canceled", r.Status.HistoryLoad.Phase)
	require.False(t, r.Status.HistoryLoad.CleanupCompleted)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
	after := ticket06FaultHistory(t, fresh, ref, 1)
	require.Equal(t, before[0].EventID, after[0].EventID)
	_, err = fresh.ResumeSession(ticket06FaultContext(t), ref)
	require.Error(t, err, "fresh Service must not resume an incomplete import with unresolved cleanup")
	_, err = fresh.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("must remain fenced after restart")}})
	require.Error(t, err)
	_, err = fresh.LoadSession(ticket06FaultContext(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "replacement"}, RuntimeRef: "agent", Cwd: "/remote", SessionID: b.id})
	require.Error(t, err, "restart cannot replace the original global native ID reservation")
	r, err = fresh.GetSession(ref)
	require.NoError(t, err)
	require.NotNil(t, r.Status.HistoryLoad)
	require.Equal(t, receipt.LoadID, r.Status.HistoryLoad.LoadID)
	require.False(t, r.Status.HistoryLoad.CleanupCompleted)
}

func ticket06FaultLoad(t *testing.T, svc *service.Service, d *ticket06FaultDriver) (resource.SessionLoadAccepted, *ticket06FaultBinding) {
	t.Helper()
	receipt, b := acceptFaultLoad(t, svc, d)
	require.NoError(t, d.marker(ticket06FaultContext(t), b, "started"))
	return receipt, b
}

func acceptFaultLoad(t *testing.T, svc *service.Service, d *ticket06FaultDriver) (resource.SessionLoadAccepted, *ticket06FaultBinding) {
	t.Helper()
	receipt, err := svc.LoadSession(ticket06FaultContext(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: "/remote", SessionID: "native-import"})
	require.NoError(t, err)
	select {
	case b := <-d.loading:
		return receipt, b
	case <-ticket06FaultContext(t).Done():
		t.Fatal("accepted load did not reach native paging seam")
		return receipt, nil
	}
}

func ticket06FaultHistory(t *testing.T, svc *service.Service, ref resource.SessionRef, n int) []events.SessionEvent {
	t.Helper()
	var records []events.SessionEvent
	require.Eventually(t, func() bool {
		page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
		records = page.Events
		return err == nil && len(records) == n
	}, 3*time.Second, 10*time.Millisecond)
	return records
}

func TestTicket06StopDuringPagingRetainsUnknownCleanup(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	d.mu.Lock()
	d.cleanupUnknown = true
	d.mu.Unlock()
	receipt, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved-first", events.UserMessage{MessageID: "saved-first", Content: []events.ContentBlock{events.Text("retained first page")}}, true))
	ticket06FaultHistory(t, svc, ref, 1)
	_, err = svc.StopRuntime(ticket06FaultContext(t), "agent")
	require.Error(t, err, "unknown owned recovery release cannot report stopped")
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, receipt.LoadID, r.Status.HistoryLoad.LoadID)
	require.Contains(t, []string{"canceled", "failed"}, r.Status.HistoryLoad.Phase, "stop must cancel the original history read, not ordinary live work")
	require.False(t, r.Status.HistoryLoad.CleanupCompleted)
	require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
	ticket06FaultHistory(t, svc, ref, 1)
}

func TestTicket06CancelPagingRetainsPartialHistoryAndHealthyPeer(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, d := ticket06FaultService(t, st.Meta, st.Events)
	receipt, b := ticket06FaultLoad(t, svc, d)
	ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
	require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved-first", events.UserMessage{MessageID: "saved-first", Content: []events.ContentBlock{events.Text("retained first page")}}, true))
	before := ticket06FaultHistory(t, svc, ref, 1)
	_, err = svc.CancelHistoryLoad(ticket06FaultContext(t), ref, receipt.LoadID)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		r, e := svc.GetSession(ref)
		return e == nil && r.Status.HistoryLoad.Phase == "canceled" && r.Status.HistoryLoad.CleanupCompleted
	}, 3*time.Second, 10*time.Millisecond)
	after := ticket06FaultHistory(t, svc, ref, 1)
	require.Equal(t, before[0].EventID, after[0].EventID)
	require.Equal(t, events.Text("retained first page"), after[0].Payload().(agent.DialogueUser).Content[0])
	_, err = svc.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("not a complete import")}})
	require.Error(t, err)
	_, err = svc.CreateSession(ticket06FaultContext(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "healthy"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
	require.NoError(t, err)
	peer := resource.SessionRef{Namespace: "one", Name: "healthy"}
	_, err = svc.SendPrompt(ticket06FaultContext(t), peer, runtime.Input{Content: []events.ContentBlock{events.Text("continue healthy peer")}})
	require.NoError(t, err)
	records := ticket06FaultHistory(t, svc, peer, 1)
	require.Equal(t, events.Text("healthy live work"), records[0].Payload().(events.AgentMessage).Content[0])
}

type ticket06DrainGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *ticket06DrainGate) wait() {
	g.once.Do(func() { close(g.entered) })
	<-g.release
}

type ticket06GatedHistory struct {
	service.EventStore
	gate *ticket06DrainGate
}

func (h *ticket06GatedHistory) Append(id string, records []events.SessionEvent) (*string, error) {
	if len(records) > 0 && records[0].Replay != nil && records[0].Replay.NativeRecordID == "saved-second" {
		h.gate.wait()
	}
	return h.EventStore.Append(id, records)
}

type ticket06GatedPublication struct{ gate *ticket06DrainGate }

func (*ticket06GatedPublication) Required() bool { return true }
func (*ticket06GatedPublication) Close() error   { return nil }
func (h *ticket06GatedPublication) Handle(e events.SessionEvent) error {
	if e.Replay != nil && e.Replay.NativeRecordID == "saved-second" {
		h.gate.wait()
		return errors.New("required publication unavailable after partial delivery")
	}
	return nil
}

func TestTicket06CancelDuringLocalDrainPreservesAdmittedHistory(t *testing.T) {
	for _, boundary := range []string{"append", "required-publish"} {
		t.Run(boundary, func(t *testing.T) {
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, st.Close()) })
			gate := &ticket06DrainGate{entered: make(chan struct{}), release: make(chan struct{})}
			var history service.EventStore = st.Events
			if boundary == "append" {
				history = &ticket06GatedHistory{EventStore: st.Events, gate: gate}
			}
			svc, d := ticket06FaultService(t, st.Meta, history)
			// Release before Service cleanup, including on a failed assertion.
			var once sync.Once
			release := func() { once.Do(func() { close(gate.release) }) }
			t.Cleanup(release)
			receipt, b := ticket06FaultLoad(t, svc, d)
			ref := resource.SessionRef{Namespace: b.address.Namespace, Name: b.address.SessionName}
			if boundary == "required-publish" {
				broadcast, e := svc.EventBroadcast(ref)
				require.NoError(t, e)
				require.NoError(t, broadcast.AddHandler(&ticket06GatedPublication{gate}))
			}
			require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved-first", events.UserMessage{MessageID: "saved-first", Content: []events.ContentBlock{events.Text("first saved input")}}, true))
			first := ticket06FaultHistory(t, svc, ref, 1)
			require.NoError(t, d.emit(ticket06FaultContext(t), b, "saved-second", events.AgentMessage{MessageID: "saved-second", Content: []events.ContentBlock{events.Text("second admitted fact")}}, true))
			select {
			case <-gate.entered:
			case <-ticket06FaultContext(t).Done():
				t.Fatal("local settlement did not reach controlled fault boundary")
			}
			require.NoError(t, d.marker(ticket06FaultContext(t), b, "native_completed"))
			require.NoError(t, d.pipe.Flush(ticket06FaultContext(t)), "native read terminal has reached Service, not local completion")
			r, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.True(t, r.Status.HistoryLoad.NativeCompleted)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			_, err = svc.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("await local delivery")}})
			require.Error(t, err)
			_, err = svc.CancelHistoryLoad(ticket06FaultContext(t), ref, receipt.LoadID)
			require.NoError(t, err, "cancel remains valid after native completion but before local settlement")
			_, err = svc.SendPrompt(ticket06FaultContext(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("must remain fenced")}})
			require.Error(t, err)
			release()
			require.Eventually(t, func() bool {
				current, e := svc.GetSession(ref)
				return e == nil && current.Status.HistoryLoad.CleanupCompleted
			}, 3*time.Second, 10*time.Millisecond)
			records := ticket06FaultHistory(t, svc, ref, 2)
			require.Equal(t, first[0].EventID, records[0].EventID)
			require.Equal(t, events.Text("second admitted fact"), records[1].Payload().(events.AgentMessage).Content[0])
			require.Equal(t, receipt.LoadID, records[1].Replay.LoadID)
			r, err = svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, "canceled", r.Status.HistoryLoad.Phase)
			require.False(t, r.Status.HistoryLoad.DeliveryCompleted)
			require.NotNil(t, r.Status.HistoryLoad.Error)
			require.Equal(t, "history_load_canceled", r.Status.HistoryLoad.Error.Reason, "later required-publish error must not replace the original cancellation")
		})
	}
}

func (d *ticket06FaultDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
