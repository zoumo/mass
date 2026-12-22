package service

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func newContextCaptureLane(source events.Source) *lane {
	return &lane{
		session: resource.Session{
			Metadata: resource.Metadata{UID: "uid-1", Namespace: "one", Name: "demo"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent"},
			Status:   resource.SessionStatus{SessionID: "native-1"},
		},
		source: source,
	}
}

func contextCaptureEvent(t *testing.T, source events.Source, replay *events.ReplaySource) events.SessionEvent {
	t.Helper()
	used := int64(42)
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   "native-1",
		Time:        time.Now().UTC(),
		Replay:      replay,
	}, events.UsageUpdate{Context: &agent.ContextUsagePayload{
		State:      agent.ContextUsageAvailable,
		ObservedAt: time.Now().UTC(),
		UsedTokens: &used,
	}}, source)
	require.NoError(t, err)
	return event
}

func TestCaptureContextUsageRejectsReplayAndForeignSource(t *testing.T) {
	source := events.NewSource()
	l := newContextCaptureLane(source)
	svc := &Service{
		contextBindings:    map[string]contextBinding{},
		contextProjections: make(chan struct{}, 1),
	}
	svc.bindContextLocked(&runBinding{}, l)

	svc.captureContextUsageLocked(l, contextCaptureEvent(t, source, &events.ReplaySource{LoadID: "load-1"}))
	require.Empty(t, svc.contextProjections)

	foreign := events.NewSource()
	svc.captureContextUsageLocked(l, contextCaptureEvent(t, foreign, nil))
	require.Empty(t, svc.contextProjections)

	svc.captureContextUsageLocked(l, contextCaptureEvent(t, source, nil))
	require.Len(t, svc.contextProjections, 1)
	observation := svc.pendingUsage["native-1"]
	require.Equal(t, "native-1", observation.sessionID)
	require.Equal(t, source, observation.source)
	require.Equal(t, uint64(1), observation.sequence)
}

type fenceMetaStore struct {
	metastore.MetaStore
	session resource.Session
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	updates atomic.Int32
}

func (s *fenceMetaStore) GetSession(resource.SessionRef) (resource.Session, error) {
	return s.session, nil
}

func (s *fenceMetaStore) UpdateSession(r resource.Session) (resource.Session, error) {
	s.updates.Add(1)
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return r, nil
}

func newFenceService(t *testing.T) (*Service, *lane, *fenceMetaStore, contextObservation) {
	t.Helper()
	source := events.NewSource()
	l := newContextCaptureLane(source)
	meta := &fenceMetaStore{
		session: l.session,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	svc := &Service{meta: meta, contextBindings: map[string]contextBinding{}}
	svc.bindContextLocked(&runBinding{}, l)
	used := int64(120)
	observation := contextObservation{
		uid:          l.session.Metadata.UID,
		namespace:    l.session.Metadata.Namespace,
		sessionName:  l.session.Metadata.Name,
		sessionID:    l.session.Status.SessionID,
		runtimeName:  l.session.Spec.RuntimeRef,
		source:       source,
		bindingOrder: l.contextBindingOrder,
		sequence:     1,
		context: &resource.ContextUsage{
			State:      resource.ContextUsageAvailable,
			ObservedAt: time.Now().UTC(),
			UsedTokens: &used,
		},
	}
	return svc, l, meta, observation
}

func TestContextReattachmentWaitsForInflightCommit(t *testing.T) {
	svc, l, meta, observation := newFenceService(t)
	committed := make(chan struct{})
	go func() {
		svc.projectContextUsage(observation)
		close(committed)
	}()
	select {
	case <-meta.entered:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "projection did not enter the fenced write")
	}

	cleared := make(chan struct{})
	go func() {
		svc.clearContextBinding(l.session.Status.SessionID, l.session.Metadata.UID, l.session.Spec.RuntimeRef, l.source, l.contextBindingOrder)
		close(cleared)
	}()
	select {
	case <-cleared:
		require.FailNow(t, "unbind crossed the in-flight commit")
	case <-time.After(100 * time.Millisecond):
	}
	close(meta.release)
	select {
	case <-cleared:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "unbind did not finish after the commit fence released")
	}
	<-committed
	require.Equal(t, int32(1), meta.updates.Load())
	_, bound := svc.contextBindings[l.session.Status.SessionID]
	require.False(t, bound)
	svc.projectContextUsage(observation)
	require.Equal(t, int32(1), meta.updates.Load(), "old observation wrote after unbind")
}

func TestContextRebindWaitsForInflightCommit(t *testing.T) {
	svc, l, meta, observation := newFenceService(t)
	committed := make(chan struct{})
	go func() {
		svc.projectContextUsage(observation)
		close(committed)
	}()
	select {
	case <-meta.entered:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "projection did not enter the fenced write")
	}

	replacement := newContextCaptureLane(events.NewSource())
	rebound := make(chan struct{})
	go func() {
		svc.bindContextLocked(&runBinding{}, replacement)
		close(rebound)
	}()
	select {
	case <-rebound:
		require.FailNow(t, "rebind crossed the in-flight commit")
	case <-time.After(100 * time.Millisecond):
	}
	close(meta.release)
	select {
	case <-rebound:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "rebind did not finish after the commit fence released")
	}
	<-committed
	require.Equal(t, l.contextBindingOrder+1, replacement.contextBindingOrder)
	binding := svc.contextBindings[l.session.Status.SessionID]
	require.Equal(t, replacement.contextBindingOrder, binding.order)
	require.True(t, binding.source.SameRun(replacement.source))
	require.Nil(t, binding.snapshot)
	svc.projectContextUsage(observation)
	require.Equal(t, int32(1), meta.updates.Load(), "old observation wrote after rebind")
}

func TestSameContextUsageIdentity(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	used, zero := int64(120), int64(0)
	model := "synthetic-model"
	base := func() *resource.ContextUsage {
		return &resource.ContextUsage{
			State:        resource.ContextUsageAvailable,
			Freshness:    resource.ContextUsageFresh,
			ObservedAt:   at,
			UsedTokens:   &used,
			WindowTokens: new(int64(1000)),
			UsedPercent:  new(float64(12)),
			Model:        &model,
		}
	}
	require.True(t, sameContextUsage(base(), base()))
	stale := base()
	stale.Freshness = resource.ContextUsageStale
	require.True(t, sameContextUsage(base(), stale))

	differentTime := base()
	differentTime.ObservedAt = at.Add(time.Nanosecond)
	require.False(t, sameContextUsage(base(), differentTime))

	zeroRead := base()
	zeroRead.UsedTokens = &zero
	require.False(t, sameContextUsage(base(), zeroRead))

	absentRead := base()
	absentRead.UsedTokens = nil
	require.False(t, sameContextUsage(base(), absentRead))
}

type usageReadBarrier struct {
	metastore.MetaStore
	entered, release chan struct{}
}

func (m *usageReadBarrier) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.SessionID == "other" {
		close(m.entered)
		<-m.release
	}
	return m.MetaStore.GetSession(ref)
}

func TestUsagePendingAtSessionProcessExit(t *testing.T) {
	svc, run, owner, native := exitFixture(t, &exitFixtureDriver{})
	backing := svc.meta
	blocker := &usageReadBarrier{MetaStore: backing, entered: make(chan struct{}), release: make(chan struct{})}
	svc.meta = blocker
	t.Cleanup(func() { close(blocker.release) })
	other := newContextCaptureLane(events.NewSource())
	other.session.Status.SessionID = "other"
	capture := func(l *lane) {
		e, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), SessionID: l.session.Status.SessionID, Namespace: l.session.Metadata.Namespace, SessionName: l.session.Metadata.Name, Time: time.Now().UTC()},
			events.UsageUpdate{Totals: &agent.TotalsPayload{Scope: agent.UsageScopeSession, Coverage: agent.UsageCoverageNative, TotalTokens: new(int64(123))}}, l.source)
		require.NoError(t, err)
		svc.mu.Lock()
		defer svc.mu.Unlock()
		svc.bindContextLocked(run, l)
		svc.captureContextUsageLocked(l, e)
	}
	capture(other)
	select {
	case <-blocker.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("projection did not block on other Session")
	}
	capture(owner)
	ref := resource.SessionRef{SessionID: native.SessionID}
	saved, err := backing.GetSession(ref)
	require.NoError(t, err)
	require.Nil(t, saved.Status.TokenUsage, "the final usage must still be uncommitted")
	svc.releaseExitedSession(t.Context(), run, owner, native.SessionID, native.Source)
	saved, err = backing.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, "offline", string(saved.Status.State), "actual process-exit settlement must succeed")
	require.Equal(t, &resource.TokenUsage{TotalTokens: 123}, saved.Status.TokenUsage, "successful process-exit settlement must drain accepted usage")
}
