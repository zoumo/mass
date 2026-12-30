package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

// Driver Close uses the real EventPipe routing watermark, including when a
// failed Resume has not yet handed the opening's buffered events to a lane.
type resumeOpeningBurstDriver struct {
	*sharedProcessDriver
	native             runtime.SessionInfo
	resumeErr          error
	initial, onClose   []events.SessionEvent
	sent, returnNative chan struct{}
	closeEntered       chan struct{}
	continueClose      chan struct{}
	holdClose          bool
	closeAttempts      atomic.Int32
}

func (*resumeOpeningBurstDriver) ValidateInitialInput(runtime.Input) error { return nil }

func (d *resumeOpeningBurstDriver) openRestore(ctx context.Context, _ string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	for _, e := range d.initial {
		if err := d.pipe.Send(ctx, e); err != nil {
			return d.native, err
		}
	}
	close(d.sent)
	<-d.returnNative
	return d.native, d.resumeErr
}

func (d *resumeOpeningBurstDriver) CloseSession(ctx context.Context, id string) error {
	if d.closeAttempts.Add(1) == 1 && (d.holdClose || len(d.onClose) > 0) {
		close(d.closeEntered)
		<-d.continueClose
		for _, e := range d.onClose {
			if err := d.pipe.Send(ctx, e); err != nil {
				return err
			}
		}
	}
	if err := d.pipe.Session("one", "original").Flush(ctx); err != nil {
		return err
	}
	return d.pendingCloseDriver.CloseSession(ctx, id)
}

type resumeOpeningBurstMeta struct {
	metastore.MetaStore
	allowClosing <-chan struct{}
}

func (s resumeOpeningBurstMeta) UpdateSession(r resource.Session) (resource.Session, error) {
	if r.Status.State == "closing" {
		<-s.allowClosing
	}
	return s.MetaStore.UpdateSession(r)
}

type resumeDeliveryIDs struct{ ids []string }

func (h *resumeDeliveryIDs) Handle(e events.SessionEvent) error {
	h.ids = append(h.ids, e.EventID)
	return nil
}

func (*resumeDeliveryIDs) Close() error { return nil }

func TestResumeOpeningBurstSettlesThroughPublicLifecycle(t *testing.T) {
	for _, test := range []struct {
		name          string
		bindingFails  bool
		restoreFails  bool
		pauseOnClose  bool
		faultsHistory bool
		closeFirst    bool
		events        int
	}{
		{name: "successful resume", events: queueCapacity + 1},
		{name: "paused binding write failure and temporary history fault", bindingFails: true, faultsHistory: true, events: queueCapacity + 4},
		{name: "paused restore failure resolved by Close", restoreFails: true, closeFirst: true, events: queueCapacity + 1},
		{name: "pause during cleanup after binding write failure", bindingFails: true, pauseOnClose: true, events: queueCapacity + 1},
		{name: "pause during cleanup after restore failure", restoreFails: true, pauseOnClose: true, events: queueCapacity + 1},
		{name: "released binding still has undelivered facts", restoreFails: true, events: queueCapacity},
	} {
		t.Run(test.name, func(t *testing.T) {
			const id = "thread-original"
			d := &resumeOpeningBurstDriver{
				sharedProcessDriver: &sharedProcessDriver{
					pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(512)},
					exit:               make(chan struct{}), release: make(chan struct{}),
				},
				native: runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
				sent:   make(chan struct{}), returnNative: make(chan struct{}),
				closeEntered: make(chan struct{}), continueClose: make(chan struct{}),
			}
			if test.restoreFails {
				d.resumeErr = &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}
			}
			first := acceptedExitFact(t, id, "original", d.native.Source)
			last := acceptedExitFact(t, id, "original", d.native.Source)
			facts := []events.SessionEvent{first}
			for range test.events - 2 {
				facts = append(facts, failedResumeStateFact(t, id, d.native.Source))
			}
			facts = append(facts, last)
			if test.pauseOnClose {
				d.onClose = facts
			} else {
				d.initial = facts
			}
			historyErr := errors.New("injected opening history fault")
			bindingErr := errors.New("injected resume binding write failure")
			var fault atomic.Bool
			fault.Store(test.faultsHistory)
			allowClosing := make(chan struct{})
			unblockClosing := sync.OnceFunc(func() { close(allowClosing) })
			svc, _ := newProcessServiceWithMeta(t, d, func(history EventStore) EventStore {
				return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
					if fault.Load() && batch[0].EventID == first.EventID {
						return nil, historyErr
					}
					return history.Append(id, batch)
				}}
			}, func(meta metastore.MetaStore) metastore.MetaStore {
				if test.bindingFails {
					meta = failResumeBindingStore{MetaStore: meta, sessionID: serviceTestSessionID(id), err: bindingErr}
				}
				if test.faultsHistory {
					meta = resumeOpeningBurstMeta{MetaStore: meta, allowClosing: allowClosing}
				}
				return meta
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			exit := sync.OnceFunc(func() { close(d.exit) })
			allowNative := sync.OnceFunc(func() { close(d.returnNative) })
			allowClose := sync.OnceFunc(func() { close(d.continueClose) })
			ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
			t.Cleanup(func() {
				allowNative()
				allowClose()
				unblockClosing()
				fault.Store(false)
				exit()
			})
			close(d.release)
			original, err := svc.meta.CreateSession(failedResumeSession(t, svc, id))
			require.NoError(t, err)
			broadcast, err := svc.EventBroadcast(ref)
			require.NoError(t, err)
			delivered := &resumeDeliveryIDs{}
			require.NoError(t, broadcast.AddHandler(delivered))
			result := make(chan error, 1)
			go func() {
				_, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("one input")}}})
				result <- err
			}()
			select {
			case <-d.sent:
			case <-ctx.Done():
				t.Fatal("native resume did not emit its initial facts")
			}
			if len(d.initial) > queueCapacity {
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					retained := svc.runs["agent"].retained()
					return retained != nil && retained.opening != nil && retained.entry.item.Event.EventID == facts[queueCapacity].EventID
				}, time.Second, time.Millisecond)
			}
			allowNative()
			if test.pauseOnClose {
				select {
				case <-d.closeEntered:
				case <-ctx.Done():
					t.Fatal("native cleanup did not reach Close")
				}
				exit()
				allowClose()
			}
			select {
			case err = <-result:
			case <-ctx.Done():
				t.Fatal("resume never relinquished ownership of the buffered opening")
			}
			if test.restoreFails || test.bindingFails {
				require.ErrorContains(t, err, "outcome_unknown")
				if test.bindingFails {
					require.ErrorIs(t, err, bindingErr)
				}
				if !test.pauseOnClose {
					unsettled, err := svc.GetSession(ref)
					require.NoError(t, err)
					require.Contains(t, []events.SessionState{"opening", events.Unknown}, unsettled.Status.State)
					awaitServiceHistory(t, svc, ref)
					if len(d.initial) > queueCapacity {
						require.Zero(t, d.closeAttempts.Load(), "a paused opening must hand off before Close")
					}
				}
			} else {
				require.NoError(t, err)
			}
			if test.closeFirst || !test.restoreFails && !test.bindingFails {
				closed, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
				awaitServiceHistory(t, svc, ref, first, last)
			}
			exit()
			if test.faultsHistory {
				var attempt *runtimeStop
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					run := svc.runs["agent"]
					lane := run.lanes[serviceTestSessionID(id)]
					if lane == nil || lane.historyRetry == nil || run.retained() == nil || run.retained().owner != lane {
						return false
					}
					attempt = run.stop
					return true
				}, time.Second, time.Millisecond)
				unblockClosing()
				select {
				case <-attempt.done:
					require.ErrorIs(t, attempt.err, historyErr)
				case <-ctx.Done():
					t.Fatal("exit settlement did not report the history fault")
				}
				unsettled, err := svc.GetRuntime("agent")
				require.NoError(t, err)
				require.Equal(t, "stopping", unsettled.Status.State)
				awaitServiceHistory(t, svc, ref)
				require.Zero(t, d.closes.Load())
				fault.Store(false)
			}
			for range 2 {
				stopped, err := svc.StopRuntime(ctx, "agent")
				require.NoError(t, err)
				require.Equal(t, "stopped", stopped.Status.State)
			}
			closed, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, original.Metadata.UID, closed.Metadata.UID)
			require.Equal(t, events.SessionState("offline"), closed.Status.State)
			require.Equal(t, resource.SessionReasonOwnerReleased, closed.Status.Reason)
			require.EqualValues(t, 1, d.closes.Load())
			awaitServiceHistory(t, svc, ref, first, last)
			require.Len(t, delivered.ids, len(facts))
			for i, fact := range facts {
				require.Equal(t, fact.EventID, delivered.ids[i])
			}
		})
	}
}

type resumeWithPeerDriver struct {
	*resumeOpeningBurstDriver
	peer runtime.SessionInfo
}

type resumeOpeningLookupMeta struct {
	metastore.MetaStore
	notFound *atomic.Bool
}

func (s resumeOpeningLookupMeta) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.Namespace == "one" && ref.Name == "original" && s.notFound.Load() {
		return resource.Session{}, store.ErrNotFound
	}
	return s.MetaStore.GetSession(ref)
}

type reconcileResumeDriver struct {
	*resumeOpeningBurstDriver
	replacement *resumeOpeningBurstDriver
	attempts    atomic.Int32
}

func (d *reconcileResumeDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	switch d.attempts.Add(1) {
	case 1:
		return d.resumeOpeningBurstDriver.Open(ctx, address, request)
	case 2:
		if d.replacement != nil {
			return d.replacement.Open(ctx, address, request)
		}
	}
	return runtime.SessionInfo{SessionID: request.ResumeID, Source: events.NewSource()}, nil
}

type reconcileLookupGate struct {
	metastore.MetaStore
	address  runtime.Address
	read     chan struct{}
	proceed  chan struct{}
	notFound bool
	entered  atomic.Bool
}

func (s *reconcileLookupGate) GetSession(ref resource.SessionRef) (resource.Session, error) {
	r, err := s.MetaStore.GetSession(ref)
	if ref.Namespace != s.address.Namespace || ref.Name != s.address.SessionName || s.entered.Swap(true) {
		return r, err
	}
	close(s.read)
	<-s.proceed
	if s.notFound {
		return resource.Session{}, store.ErrNotFound
	}
	return r, err
}

func TestReconcileOpeningDoesNotRetireAnotherOwner(t *testing.T) {
	for _, test := range []struct {
		name     string
		close    bool
		replace  bool
		notFound bool
	}{
		{name: "Close completes during lookup", close: true},
		{name: "replacement pending after found lookup", close: true, replace: true},
		{name: "replacement pending after NotFound", close: true, replace: true, notFound: true},
		{name: "normal reconciliation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const nativeID = "thread-original"
			address := runtime.Address{Namespace: "one", SessionName: "original"}
			shared := &sharedProcessDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
				exit:               make(chan struct{}), release: make(chan struct{}),
			}
			close(shared.release)
			t.Cleanup(func() { close(shared.exit) })
			newAttempt := func() *resumeOpeningBurstDriver {
				return &resumeOpeningBurstDriver{
					sharedProcessDriver: shared,
					native:              runtime.SessionInfo{SessionID: nativeID, Source: events.NewSource()},
					resumeErr:           &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"},
					sent:                make(chan struct{}), returnNative: make(chan struct{}),
				}
			}
			driver := &reconcileResumeDriver{resumeOpeningBurstDriver: newAttempt()}
			if test.replace {
				driver.replacement = newAttempt()
			}
			var fact events.SessionEvent
			if !test.close {
				fact = acceptedExitFact(t, nativeID, address.SessionName, driver.native.Source)
				driver.initial = []events.SessionEvent{fact}
			}
			lookup := &reconcileLookupGate{
				address: address, read: make(chan struct{}), proceed: make(chan struct{}), notFound: test.notFound,
			}
			svc, ctx := newProcessServiceWithMeta(t, driver, nil, func(meta metastore.MetaStore) metastore.MetaStore {
				lookup.MetaStore = meta
				return lookup
			})
			releaseLookup := sync.OnceFunc(func() { close(lookup.proceed) })
			defer releaseLookup()
			original, err := svc.meta.CreateSession(failedResumeSession(t, svc, nativeID))
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: original.Status.SessionID}
			key := addressKey(address)
			failedResume := func(attempt *resumeOpeningBurstDriver, eof bool) *opening {
				t.Helper()
				allowOpen := sync.OnceFunc(func() { close(attempt.returnNative) })
				defer allowOpen()
				result := make(chan error, 1)
				go func() {
					_, err := svc.ResumeSession(ctx, ref)
					result <- err
				}()
				select {
				case <-attempt.sent:
				case err := <-result:
					t.Fatalf("Resume returned before native open: %v", err)
				case <-ctx.Done():
					t.Fatalf("native resume did not start: %v", ctx.Err())
				}
				require.NoError(t, shared.pipe.Flush(ctx))
				svc.mu.Lock()
				op := svc.runs["agent"].pending[key]
				svc.mu.Unlock()
				require.NotNil(t, op)
				if eof {
					shared.pipe.End(nil)
					awaitPeerResumeStep(t, ctx, op.binding.readerDone, "reader did not observe EOF")
				}
				allowOpen()
				select {
				case err := <-result:
					require.ErrorContains(t, err, "outcome_unknown")
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				return op
			}
			first := failedResume(driver.resumeOpeningBurstDriver, test.close)
			require.EqualValues(t, 1, shared.closes.Load())
			reconciled := make(chan error, 1)
			go func() {
				reconciled <- svc.ReconcileOpening(ctx, "agent", address)
			}()
			awaitPeerResumeStep(t, ctx, lookup.read, "reconciliation did not read the original address")
			var originalGap string
			assertSettled := func(gaps uint64) {
				t.Helper()
				current, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.Equal(t, original.Metadata.UID, current.Metadata.UID)
				require.Equal(t, events.SessionState("offline"), current.Status.State)
				_, end, err := svc.history.CommittedBounds(ref.SessionID, "")
				require.NoError(t, err)
				if test.close {
					require.Equal(t, gaps, end)
					for position := uint64(1); position <= end; position++ {
						event, err := svc.history.ReadCommitted(ref.SessionID, position)
						require.NoError(t, err)
						require.Equal(t, ref.SessionID, event.SessionID)
						require.Equal(t, events.HistoryCoverage{Status: "gap", Reason: "observation_interrupted"}, event.Payload())
						if position == 1 {
							if originalGap == "" {
								originalGap = event.EventID
							}
							require.Equal(t, originalGap, event.EventID)
						} else {
							require.NotEqual(t, originalGap, event.EventID)
						}
					}
				} else {
					require.EqualValues(t, 1, end)
					awaitServiceHistory(t, svc, ref, fact)
				}
			}
			if test.close {
				_, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				assertSettled(1)
			}
			var replacement *opening
			if test.replace {
				replacement = failedResume(driver.replacement, true)
				require.NotSame(t, first, replacement)
			}
			releaseLookup()
			var reconcileErr error
			select {
			case reconcileErr = <-reconciled:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			svc.mu.Lock()
			run := svc.runs["agent"]
			pending, staleLane := run.pending[key], run.lanes[ref.SessionID]
			svc.mu.Unlock()
			if test.replace {
				require.Same(t, replacement, pending, "stale reconciliation changed the new opening")
				require.Nil(t, staleLane, "stale reconciliation installed the old lane")
				_, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				assertSettled(2)
				require.EqualValues(t, 2, shared.closes.Load())
			} else {
				require.EqualValues(t, 1, shared.closes.Load())
			}
			resumed, err := svc.ResumeSession(ctx, ref)
			require.NoError(t, err, "settled Session must admit another restore")
			require.Equal(t, original.Metadata.UID, resumed.Metadata.UID)
			require.Equal(t, ref.SessionID, resumed.Status.SessionID)
			require.Equal(t, nativeID, resumed.Status.NativeID)
			require.Nil(t, staleLane, "previous lane survived settlement")
			if !test.replace {
				require.Nil(t, pending, "previous opening survived settlement")
			}
			if test.close {
				require.ErrorContains(t, reconcileErr, "original opening responsibility changed")
			} else {
				require.NoError(t, reconcileErr)
			}
			_, err = svc.CloseSession(ctx, ref)
			require.NoError(t, err)
			if test.replace {
				assertSettled(2)
				require.EqualValues(t, 3, shared.closes.Load())
			} else {
				assertSettled(1)
				require.EqualValues(t, 2, shared.closes.Load())
			}
		})
	}
}

func TestResumeInterruptedStreamFollowsVerifiedPrefix(t *testing.T) {
	for _, test := range []struct {
		name      string
		before    bool
		after     bool
		empty     bool
		wrongTail bool
		failed    bool
		noSource  bool
		wrongID   bool
		stop      bool
		notFound  bool
	}{
		{name: "before-installation", before: true},
		{name: "before-installation-empty", before: true, empty: true},
		{name: "after-handoff", after: true},
		{name: "active-close"},
		{name: "wrong-source-active-close", wrongTail: true},
		{name: "failed-before-installation-empty", failed: true, before: true, empty: true},
		{name: "failed-before-installation-prefix", failed: true, before: true, wrongTail: true},
		{name: "failed-before-installation-stop", failed: true, before: true, empty: true, stop: true},
		{name: "failed-before-installation-missing-reconcile-lookup", failed: true, before: true, empty: true, notFound: true},
		{name: "failed-active-close", failed: true, empty: true},
		{name: "failed-unverified-source", failed: true, before: true, empty: true, noSource: true},
		{name: "failed-replacement-id", failed: true, before: true, empty: true, wrongID: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const nativeID = "thread-original"
			driver := &resumeOpeningBurstDriver{
				sharedProcessDriver: &sharedProcessDriver{
					pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
					exit:               make(chan struct{}), release: make(chan struct{}),
				},
				native: runtime.SessionInfo{SessionID: nativeID, Source: events.NewSource()},
				sent:   make(chan struct{}), returnNative: make(chan struct{}),
			}
			close(driver.release)
			if test.failed {
				driver.resumeErr = &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}
			}
			if test.noSource {
				driver.native.Source = events.Source{}
			}
			if test.wrongID {
				driver.native.SessionID = "replacement"
			}
			var prefix []events.SessionEvent
			if !test.empty {
				for range 2 {
					prefix = append(prefix, acceptedExitFact(t, nativeID, "original", driver.native.Source))
				}
			}
			driver.initial = append(driver.initial, prefix...)
			if test.wrongTail {
				driver.initial = append(driver.initial, acceptedExitFact(t, nativeID, "original", events.NewSource()))
			}
			t.Cleanup(func() { close(driver.exit) })
			dir := t.TempDir()
			var notFound atomic.Bool
			svc, ctx := newProcessServiceIn(t, dir, driver, nil, func(meta metastore.MetaStore) metastore.MetaStore {
				return resumeOpeningLookupMeta{MetaStore: meta, notFound: &notFound}
			})
			allowNative := sync.OnceFunc(func() { close(driver.returnNative) })
			t.Cleanup(allowNative)
			original, err := svc.meta.CreateSession(failedResumeSession(t, svc, nativeID))
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: original.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			resumed := make(chan error, 1)
			go func() {
				_, err := svc.ResumeSession(ctx, ref)
				resumed <- err
			}()
			select {
			case <-driver.sent:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.NoError(t, driver.pipe.Flush(ctx))
			svc.mu.Lock()
			run := svc.runs["agent"]
			op := run.pending[addressKey(runtime.Address{Namespace: "one", SessionName: "original"})]
			count := len(op.events)
			readerDone := op.binding.readerDone
			svc.mu.Unlock()
			require.Equal(t, len(driver.initial), count)
			end := func() {
				driver.pipe.End(nil)
				select {
				case <-readerDone:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if test.before {
				end()
			}
			allowNative()
			select {
			case err = <-resumed:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch {
			case test.failed:
				var rejection *runtime.OperationError
				require.ErrorAs(t, err, &rejection)
				require.Equal(t, "outcome_unknown", rejection.Code)
				require.EqualValues(t, 1, driver.closes.Load())
				_, err := svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("must not dispatch")}})
				require.ErrorAs(t, err, &rejection)
				require.Equal(t, "session_resume_required", rejection.Reason)
			case test.before:
				require.ErrorContains(t, err, "session_stream_unexpected_eof")
			case test.wrongTail:
				require.ErrorContains(t, err, "opening event source mismatch")
			default:
				require.NoError(t, err)
			}
			if test.after {
				end()
			}
			if test.notFound {
				notFound.Store(true)
				err := svc.ReconcileOpening(ctx, "agent", runtime.Address{Namespace: "one", SessionName: "original"})
				notFound.Store(false)
				var unsettled *runtime.OperationError
				require.ErrorAs(t, err, &unsettled)
				require.Equal(t, "restore_facts_unsettled", unsettled.Reason)
			}
			if test.stop {
				stopped, err := svc.StopRuntime(ctx, "agent")
				require.NoError(t, err)
				require.Equal(t, "stopped", stopped.Status.State)
			}
			for range 2 {
				closed, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, original.Metadata.UID, closed.Metadata.UID)
				require.Equal(t, ref.SessionID, closed.Status.SessionID)
				require.Equal(t, nativeID, closed.Status.NativeID)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
			}
			require.EqualValues(t, 1, driver.closes.Load())
			expectedCount := len(prefix)
			if (test.before || test.after) && !test.noSource && !test.wrongID {
				expectedCount++
			}
			_, endPosition, err := svc.history.CommittedBounds(ref.SessionID, "")
			require.NoError(t, err)
			require.EqualValues(t, expectedCount, endPosition)
			wal := make([]events.SessionEvent, 0, expectedCount)
			for position := uint64(1); position <= endPosition; position++ {
				event, err := svc.history.ReadCommitted(ref.SessionID, position)
				require.NoError(t, err)
				require.Equal(t, ref.SessionID, event.SessionID)
				if int(position) <= len(prefix) {
					require.Equal(t, prefix[position-1].EventID, event.EventID)
				} else {
					require.Equal(t, events.HistoryCoverage{Status: "gap", Reason: "observation_interrupted"}, event.Payload())
				}
				select {
				case observed := <-sub.Events():
					require.Equal(t, event.EventID, observed.EventID)
					require.Equal(t, ref.SessionID, observed.SessionID)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				wal = append(wal, event)
			}
			require.NoError(t, sub.Close())
			for extra := range sub.Events() {
				t.Errorf("unexpected extra event: %s", extra.EventID)
			}
			require.NoError(t, sub.Err())
			awaitServiceHistory(t, svc, ref, wal...)
			reopened, err := massdtest.OpenFileStores(dir, true)
			require.NoError(t, err)
			defer reopened.Close()
			reader := NewWithOptions(reopened.Meta, reopened.Events, nil, Options{})
			defer func() { require.NoError(t, reader.Shutdown(context.Background())) }()
			awaitServiceHistory(t, reader, ref, wal...)
		})
	}
}

func (d *resumeWithPeerDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return d.peer, nil
}

func (d *resumeWithPeerDriver) CloseSession(ctx context.Context, id string) error {
	if id != d.peer.SessionID {
		return d.resumeOpeningBurstDriver.CloseSession(ctx, id)
	}
	select {
	case <-d.exit:
	default:
		return errors.New("peer release is not yet confirmed")
	}
	if err := d.pipe.Session("one", "peer").Flush(ctx); err != nil {
		return err
	}
	return d.pendingCloseDriver.CloseSession(ctx, id)
}

func TestStopSettlesFailedResumeBehindPausedPeer(t *testing.T) {
	for _, test := range []struct {
		name          string
		bindingFails  bool
		pauseOnClose  bool
		faultsHistory bool
	}{
		{name: "restore failure after peer pause"},
		{name: "binding write failure after peer pause", bindingFails: true, faultsHistory: true},
		{name: "peer pauses during restore failure cleanup", pauseOnClose: true},
		{name: "peer pauses during binding write failure cleanup", bindingFails: true, pauseOnClose: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const id, peer = "thread-original", "peer"
			d := &resumeWithPeerDriver{
				resumeOpeningBurstDriver: &resumeOpeningBurstDriver{
					sharedProcessDriver: &sharedProcessDriver{
						pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(1024)},
						exit:               make(chan struct{}), release: make(chan struct{}),
					},
					native: runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
					sent:   make(chan struct{}), returnNative: make(chan struct{}),
					closeEntered: make(chan struct{}), continueClose: make(chan struct{}),
					holdClose: test.pauseOnClose,
				},
				peer: runtime.SessionInfo{SessionID: peer, Source: events.NewSource()},
			}
			if !test.bindingFails {
				d.resumeErr = &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}
			}
			resumeFirst := acceptedExitFact(t, id, "original", d.native.Source)
			resumeLast := acceptedExitFact(t, id, "original", d.native.Source)
			d.initial = []events.SessionEvent{resumeFirst}
			peerFirst := acceptedExitFact(t, peer, peer, d.peer.Source)
			peerSecond := acceptedExitFact(t, peer, peer, d.peer.Source)
			peerLast := acceptedExitFact(t, peer, peer, d.peer.Source)
			burst := []events.SessionEvent{peerSecond}
			for range laneRetentionCapacity {
				idle := events.Idle
				e, err := events.NewEvent(events.EventBase{
					EventID: uuid.NewString(), SessionID: peer, Namespace: "one", SessionName: peer, Time: time.Now(),
				}, events.StateUpdate{State: idle}, d.peer.Source)
				require.NoError(t, err)
				burst = append(burst, e)
			}
			burst = append(burst, peerLast, resumeLast)
			bindingErr := errors.New("injected resume binding write failure")
			historyErr := errors.New("injected peer history fault")
			var historyFault atomic.Bool
			historyFault.Store(test.faultsHistory)
			svc, _ := newProcessServiceWithMeta(t, d, func(history EventStore) EventStore {
				return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
					if historyFault.Load() && batch[0].EventID == peerSecond.EventID {
						return nil, historyErr
					}
					return history.Append(id, batch)
				}}
			}, func(meta metastore.MetaStore) metastore.MetaStore {
				if test.bindingFails {
					return failResumeBindingStore{MetaStore: meta, sessionID: serviceTestSessionID(id), err: bindingErr}
				}
				return meta
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			allowNative := sync.OnceFunc(func() { close(d.returnNative) })
			allowClose := sync.OnceFunc(func() { close(d.continueClose) })
			exit := sync.OnceFunc(func() { close(d.exit) })
			unblockPeer := make(chan struct{})
			releasePeer := sync.OnceFunc(func() { close(unblockPeer) })
			t.Cleanup(func() {
				historyFault.Store(false)
				allowNative()
				allowClose()
				releasePeer()
				exit()
			})
			close(d.release)
			peerSession, err := svc.CreateSession(ctx, resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: peer},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
			})
			require.NoError(t, err)
			original, err := svc.meta.CreateSession(failedResumeSession(t, svc, id))
			require.NoError(t, err)
			broadcast, err := svc.EventBroadcast(resource.SessionRef{SessionID: peerSession.Status.SessionID})
			require.NoError(t, err)
			entered := make(chan struct{})
			require.NoError(t, broadcast.AddHandler(&firstFactGate{first: peerFirst.EventID, wait: unblockPeer, entered: entered}))
			ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
			resumed := make(chan error, 1)
			go func() {
				_, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("one input")}}})
				resumed <- err
			}()
			awaitPeerResumeStep(t, ctx, d.sent, "native resume did not start")
			if test.pauseOnClose {
				allowNative()
				awaitPeerResumeStep(t, ctx, d.closeEntered, "resume cleanup did not enter Driver Close")
			}
			// Keep peerSecond out of the first append batch. It must reach the
			// injected failure only after the handler releases peerFirst.
			require.NoError(t, d.pipe.Send(ctx, peerFirst))
			awaitPeerResumeStep(t, ctx, entered, "peer delivery did not reach its handler")
			for _, event := range burst {
				require.NoError(t, d.pipe.Send(ctx, event))
			}
			allowClose()
			require.Eventually(t, func() bool {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				run := svc.runs["agent"]
				return run.retained() != nil && run.retained().ownedBy(run, run.lanes[peerSession.Status.SessionID])
			}, time.Second, time.Millisecond)
			require.Eventually(t, func() bool {
				current, err := svc.GetSession(resource.SessionRef{SessionID: peerSession.Status.SessionID})
				if err != nil || current.Status.Reason != sessionCloseFailed {
					return false
				}
				// Close publishes its failure before releasing runtime admission.
				// Wait for the peer operation to finish so Stop retries that release.
				svc.mu.Lock()
				defer svc.mu.Unlock()
				return svc.sessionOps[peer] == nil
			}, time.Second, time.Millisecond)
			allowNative()
			select {
			case err := <-resumed:
				require.ErrorContains(t, err, "outcome_unknown")
				if test.bindingFails {
					require.ErrorIs(t, err, bindingErr)
				}
			case <-ctx.Done():
				t.Fatal("the peer pause kept Resume holding runtime admission")
			}
			require.EqualValues(t, 1, d.closeAttempts.Load())
			require.EqualValues(t, 1, d.closes.Load(), "another Session must not block native cleanup")
			releasePeer()
			if test.faultsHistory {
				// Releasing the handler only permits the next append. Wait for
				// the injected fault before asking Stop to retry that append.
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					return svc.runs["agent"].lanes[peerSession.Status.SessionID].historyRetry != nil
				}, time.Second, time.Millisecond)
				_, err = svc.StopRuntime(ctx, "agent")
				require.ErrorIs(t, err, historyErr)
			}
			exit()
			if test.faultsHistory {
				_, err = svc.StopRuntime(ctx, "agent")
				require.ErrorIs(t, err, historyErr)
				current, err := svc.GetRuntime("agent")
				require.NoError(t, err)
				require.Equal(t, "stopping", current.Status.State)
				require.EqualValues(t, 1, d.closes.Load())
				historyFault.Store(false)
			}
			for range 2 {
				stopped, err := svc.StopRuntime(ctx, "agent")
				require.NoError(t, err)
				require.Equal(t, "stopped", stopped.Status.State)
			}
			for _, before := range []resource.Session{original, peerSession} {
				current, err := svc.GetSession(resource.SessionRef{SessionID: before.Status.SessionID})
				require.NoError(t, err)
				require.Equal(t, before.Metadata.UID, current.Metadata.UID)
				require.Equal(t, events.SessionState("offline"), current.Status.State)
				require.Equal(t, resource.SessionReasonOwnerReleased, current.Status.Reason)
			}
			require.EqualValues(t, 2, d.closes.Load())
			awaitServiceHistory(t, svc, ref, resumeFirst, resumeLast)
			awaitServiceHistory(t, svc, resource.SessionRef{SessionID: peerSession.Status.SessionID}, peerFirst, peerSecond, peerLast)
		})
	}
}

func awaitPeerResumeStep(t *testing.T, ctx context.Context, ready <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(message)
	}
}

func (d *resumeOpeningBurstDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID != "" {
		return d.openRestore(ctx, request.ResumeID, address, request.Spec)
	}
	return d.sharedProcessDriver.Open(ctx, address, request)
}

func (d *resumeWithPeerDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.resumeOpeningBurstDriver.Open(ctx, address, request)
}

func TestArchivedResumeInputBlockedAfterPublicationFailure(t *testing.T) {
	const id = "thread-original"
	d := &resumeOpeningBurstDriver{
		sharedProcessDriver: &sharedProcessDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
			exit:               make(chan struct{}), release: make(chan struct{}),
		},
		native: runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		sent:   make(chan struct{}), returnNative: make(chan struct{}),
	}
	fact := acceptedExitFact(t, id, "original", d.native.Source)
	d.initial = []events.SessionEvent{fact}
	close(d.release)
	svc, ctx := newProcessService(t, d, nil)
	allowNative := sync.OnceFunc(func() { close(d.returnNative) })
	t.Cleanup(func() {
		allowNative()
		// A required publication failure is permanent. Clear only the injected
		// evidence after assertions so the fixture can release its process.
		svc.mu.Lock()
		if run := svc.runs["agent"]; run != nil && run.lanes[serviceTestSessionID(id)] != nil {
			run.lanes[serviceTestSessionID(id)].publicationErr = nil
		}
		svc.mu.Unlock()
		close(d.exit)
	})
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	original, err := svc.meta.CreateSession(failedResumeSession(t, svc, id))
	require.NoError(t, err)
	_, err = svc.ArchiveSession(ref)
	require.NoError(t, err)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	failure := errors.New("injected required publication failure")
	require.NoError(t, broadcast.AddHandler(&failedExitPublication{err: failure}))
	input := runtime.Input{Content: []events.ContentBlock{events.Text("one input")}}
	result := make(chan error, 1)
	go func() {
		_, err := svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &input})
		result <- err
	}()
	awaitPeerResumeStep(t, ctx, d.sent, "native resume did not start")
	require.NoError(t, d.pipe.Session("one", "original").Flush(ctx))
	allowNative()
	select {
	case err = <-result:
	case <-ctx.Done():
		t.Fatal("resume did not report the publication failure")
	}
	require.ErrorContains(t, err, "outcome_unknown")
	require.ErrorIs(t, err, failure)
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.True(t, current.Spec.Archived)
	require.Equal(t, original.Metadata.UID, current.Metadata.UID)
	require.NotZero(t, current.Status.AppliedGeneration)
	awaitServiceHistory(t, svc, ref, fact)

	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &input})
	var rejection *runtime.OperationError
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, runtime.ResumeReasonOwnerConflict, rejection.Reason)
	_, err = svc.SendPrompt(ctx, ref, input)
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "session_resume_required", rejection.Reason)
}
