package service

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type dialogueOverloadFactory struct {
	processTestFactory
	submissions *atomic.Int32
}

type dialogueOverloadDriver struct {
	*pendingCloseDriver
	source events.Source
}

func (driver *dialogueOverloadDriver) Open(_ context.Context, address runtime.Address, _ runtime.OpenRequest) (runtime.SessionInfo, error) {
	driver.source = events.NewSource()
	return runtime.SessionInfo{SessionID: address.SessionName, Source: driver.source}, nil
}

func (factory dialogueOverloadFactory) New(string, runtime.Config) (runtime.Core, error) {
	return dialogueOverloadCore{Core: runtimefixture.New(factory.driver), submissions: factory.submissions}, nil
}

type dialogueOverloadCore struct {
	runtime.Core
	submissions *atomic.Int32
}

func (core dialogueOverloadCore) NewSession(address runtime.Address) runtime.Session {
	return dialogueSubmitter{Session: core.Core.NewSession(address), sent: func(agent.UserSubmitRequest) { core.submissions.Add(1) }}
}

func TestDialogueProjectionSharesDeliveryBudget(t *testing.T) {
	entered, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	driver := &dialogueOverloadDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
	var submissions atomic.Int32
	factory := dialogueOverloadFactory{processTestFactory{driver: driver}, &submissions}
	dir := t.TempDir()
	var first string
	svc, _ := newProcessServiceWithFactory(t, dir, factory, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			if batch[0].EventID == first {
				close(entered)
				<-gate
			}
			return history.Append(id, batch)
		}}
	}, nil)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	create := func(name string) (resource.Session, events.Source, *Subscription) {
		t.Helper()
		session, err := svc.CreateSession(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		})
		require.NoError(t, err)
		sub, err := svc.SubscribeEvents(resource.SessionRef{SessionID: session.Status.SessionID})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Close() })
		return session, driver.source, sub
	}
	slow, slowSource, sub := create("native")
	healthy, healthySource, healthySub := create("healthy")
	slowRef := resource.SessionRef{SessionID: slow.Status.SessionID}
	svc.mu.Lock()
	active := svc.runs["agent"].lanes[slowRef.SessionID]
	svc.mu.Unlock()
	begin := acceptedExitFact(t, slow.Status.NativeID, slow.Metadata.Name, slowSource)
	first = begin.EventID
	require.NoError(t, driver.pipe.Send(ctx, begin))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("initial append not reached")
	}
	want := []string{begin.EventID}
	for range 127 {
		event := acceptedExitFact(t, slow.Status.NativeID, slow.Metadata.Name, slowSource)
		require.NoError(t, driver.pipe.Send(ctx, event))
		want = append(want, event.EventID)
	}
	require.NoError(t, driver.pipe.Flush(ctx))

	accepted := 0
	for idx := range 129 {
		input := runtime.Input{InputID: fmt.Sprintf("input-%d", idx), Content: []events.ContentBlock{events.Text("queued question")}}
		receipt, err := svc.SendPrompt(ctx, slowRef, input)
		if err != nil {
			var rejected *runtime.OperationError
			require.ErrorAs(t, err, &rejected)
			require.Equal(t, "resource_exhausted", rejected.Code)
			require.Equal(t, "session_delivery_backpressure", rejected.Reason)
			require.Equal(t, input.InputID, receipt.InputID)
			require.NotNil(t, receipt.Acceptance.Sent)
			require.False(t, *receipt.Acceptance.Sent)
			_, found, readErr := svc.findInput(slow, input.InputID)
			require.NoError(t, readErr)
			require.False(t, found)
			continue
		}
		require.Equal(t, agent.InputApplied, receipt.Result)
		entry, found, err := svc.findInput(slow, input.InputID)
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, entry.Submitted)
		want = append(want, entry.Submitted.EventID)
		accepted++
	}
	t.Logf("accepted %d of 129 submissions behind 127 business events", accepted)
	tail := acceptedExitFact(t, slow.Status.NativeID, slow.Metadata.Name, slowSource)
	want = append(want, tail.EventID)
	require.NoError(t, driver.pipe.Send(ctx, tail))
	require.Eventually(t, func() bool {
		_, business := active.queue.depth()
		return business > queueCapacity
	}, time.Second, time.Millisecond, "final business event must reach overload admission")
	healthyFact := acceptedExitFact(t, healthy.Status.NativeID, healthy.Metadata.Name, healthySource)
	require.NoError(t, driver.pipe.Send(ctx, healthyFact))
	select {
	case event := <-healthySub.Events():
		require.Equal(t, healthyFact.EventID, event.EventID)
	case <-time.After(time.Second):
		t.Error("healthy Session could not publish before slow storage was released")
	}
	observed := make(chan []events.SessionEvent, 1)
	go func() {
		var got []events.SessionEvent
		for event := range sub.Events() {
			got = append(got, event)
		}
		observed <- got
	}()
	release()
	closed, err := svc.CloseSession(ctx, slowRef)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Equal(t, 1, accepted)
	require.EqualValues(t, accepted, submissions.Load())
	require.NoError(t, sub.Close())
	var streamed []string
	diagnostics := 0
	for _, event := range <-observed {
		if event.Persistent() {
			streamed = append(streamed, event.EventID)
		} else if payload, ok := event.Payload().(events.SessionError); ok && payload.Reason == sessionDeliveryOverloaded {
			diagnostics++
			require.Len(t, streamed, len(want)-1)
		}
	}
	require.Equal(t, 1, diagnostics)
	require.Equal(t, want, streamed)
	require.NoError(t, sub.Err())

	_, end, err := svc.history.CommittedBounds(slowRef.SessionID, "")
	require.NoError(t, err)
	var committed []string
	for position := uint64(1); position <= end; position++ {
		event, err := svc.history.ReadCommitted(slowRef.SessionID, position)
		require.NoError(t, err)
		if _, private := event.Payload().(events.InputJournal); !private {
			committed = append(committed, event.EventID)
		}
	}
	require.Equal(t, want, committed)
	checkHistory := func(reader *Service) {
		t.Helper()
		var page store.HistoryPage
		require.Eventually(t, func() bool {
			var readErr error
			page, readErr = reader.ListHistoryEvents(slowRef, store.HistoryQuery{Limit: len(want) + 1})
			return readErr == nil && page.SyncedEventID != nil && *page.SyncedEventID == tail.EventID
		}, 3*time.Second, 10*time.Millisecond, "history projection did not reach the committed tail")
		var ids []string
		for _, event := range page.Events {
			ids = append(ids, event.EventID)
		}
		require.Equal(t, want, ids)
		require.Equal(t, &tail.EventID, page.SyncedEventID)
	}
	checkHistory(svc)
	reopened, err := massdtest.OpenFileStores(dir, true)
	require.NoError(t, err)
	defer reopened.Close()
	checkHistory(NewWithOptions(reopened.Meta, reopened.Events, nil, Options{}))
}

func TestRetainedOverloadDiagnosticPrecedesOriginalDeliveryAtCapacity(t *testing.T) {
	active := &lane{queue: newDeliveryQueue(2), overloaded: true}
	older := make(chan struct{})
	require.True(t, active.offer(delivery{barrier: older}))
	require.True(t, active.offer(delivery{barrier: older}))

	source := events.NewSource()
	tail := acceptedExitFact(t, "native", "native", source)
	base := tail.EventBase
	base.EventID = uuid.NewString()
	base.ItemID = ""
	diagnostic, err := events.NewEvent(base, events.SessionError{Reason: sessionDeliveryOverloaded, Message: "overloaded"}, source)
	require.NoError(t, err)
	binding := &sessionBinding{}
	retained := binding.pauseLocked(delivery{item: events.StreamItem{Event: tail}}, active, nil)
	retained.diagnostic = &diagnostic
	require.False(t, retained.tryHandoffLocked(active))
	for index := range 2 {
		entry, ok := active.queue.take()
		require.True(t, ok)
		require.Equal(t, older, entry.barrier)
		routed := retained.tryHandoffLocked(active)
		require.Equal(t, index == 1, routed)
		if !routed {
			require.Same(t, retained, binding.blocked)
		}
	}
	require.Nil(t, binding.blocked)
	observed, ok := active.queue.take()
	require.True(t, ok)
	require.Equal(t, diagnostic, observed.item.Event)
	observed, ok = active.queue.take()
	require.True(t, ok)
	require.Equal(t, tail, observed.item.Event)
}

func TestObservationGapPreservesReservedSubmissionSlot(t *testing.T) {
	source := events.NewSource()
	first := acceptedExitFact(t, "native", "native", source)
	ref := first.SessionID
	binding := &sessionBinding{}
	active := &lane{
		binding: binding, source: source, queue: newDeliveryQueue(2), overloaded: true, closing: true,
		session: resource.Session{
			Metadata: resource.Metadata{Namespace: first.Namespace, Name: first.SessionName},
			Spec:     resource.SessionSpec{RuntimeRef: "agent"},
			Status:   resource.SessionStatus{SessionID: ref, NativeID: "native"},
		},
	}
	run := &runBinding{runtimeName: "agent", lanes: map[string]*lane{ref: active}}
	svc := &Service{runs: map[string]*runBinding{"agent": run}, sessionOps: map[string]*sessionOperation{}}
	require.True(t, active.offer(delivery{item: events.StreamItem{Event: first}}))
	active.submissionReserved = true
	ended := make(chan struct{})
	go func() {
		svc.streamEnded(t.Context(), run, binding, io.EOF)
		close(ended)
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return binding.blocked != nil
	}, time.Second, time.Millisecond)
	submitted := &events.InputJournal{Request: agent.UserSubmitRequest{InputID: uuid.NewString()}}
	svc.mu.Lock()
	active.submissionReserved = false
	accepted := active.offer(delivery{submitted: submitted})
	svc.mu.Unlock()
	require.True(t, accepted)
	observed, ok := active.queue.take()
	require.True(t, ok)
	require.Equal(t, first, observed.item.Event)
	svc.resumeDeliveryOnDequeue(run, active, observed, false)
	require.Eventually(t, func() bool {
		select {
		case <-ended:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	observed, ok = active.queue.take()
	require.True(t, ok)
	require.Same(t, submitted, observed.submitted)
	observed, ok = active.queue.take()
	require.True(t, ok)
	require.Equal(t, events.HistoryCoverage{Status: "gap", Reason: "observation_interrupted"}, observed.item.Event.Payload())
}
