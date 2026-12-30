package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type stubStatusSession struct {
	runtime.Session
	status agent.SessionStatus
}

func (s *stubStatusSession) Status() agent.SessionStatus { return s.status.Clone() }

func TestStateHandlerLastWorkStateCoalescing(t *testing.T) {
	newEvent := func(t *testing.T, ref resource.SessionRef, source events.Source, state events.SessionState) events.SessionEvent {
		t.Helper()
		ev, err := events.NewEvent(events.EventBase{
			EventID:     uuid.NewString(),
			Namespace:   ref.Namespace,
			SessionName: ref.Name,
			SessionID:   ref.SessionID,
			Time:        time.Now().UTC(),
		}, events.StateUpdate{State: state}, source)
		require.NoError(t, err)
		return ev
	}

	cases := []struct {
		name           string
		initialState   events.SessionState
		initialLast    events.SessionState
		sequence       []events.SessionState
		switchSourceAt int
		wantState      events.SessionState
		wantLast       events.SessionState
	}{
		{
			name:         "idle-running-unknown",
			initialState: events.Idle,
			sequence:     []events.SessionState{events.Idle, events.Running, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     events.Running,
		},
		{
			name:         "running-requires-action-unknown",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.RequiresAction, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     events.RequiresAction,
		},
		{
			name:         "running-idle-unknown",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.Idle, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     "",
		},
		{
			name:         "running-unknown-unknown",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.Unknown, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     events.Running,
		},
		{
			name:         "idle-unknown-unknown",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.Idle, events.Unknown, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     "",
		},
		{
			name:         "running-unknown-idle-clears",
			initialState: events.Unknown,
			initialLast:  events.Running,
			sequence:     []events.SessionState{events.Running, events.Unknown, events.Idle},
			wantState:    events.Idle,
			wantLast:     "",
		},
		{
			name:         "requires-action-unknown-running-clears",
			initialState: events.Unknown,
			initialLast:  events.RequiresAction,
			sequence:     []events.SessionState{events.RequiresAction, events.Unknown, events.Running},
			wantState:    events.Running,
			wantLast:     "",
		},
		{
			name:           "reattach-unknown-inherits-persisted",
			initialState:   events.Unknown,
			initialLast:    events.RequiresAction,
			sequence:       []events.SessionState{events.Running, events.Unknown},
			switchSourceAt: 1,
			wantState:      events.Unknown,
			wantLast:       events.RequiresAction,
		},
		{
			name:         "multi-pending-running-action-idle-running-unknown-unknown",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.RequiresAction, events.Idle, events.Running, events.Unknown, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     events.Running,
		},
		{
			name:         "multi-pending-idle-running-action-unknown-unknown",
			initialState: events.Idle,
			sequence:     []events.SessionState{events.Idle, events.Running, events.RequiresAction, events.Unknown, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     events.RequiresAction,
		},
		{
			name:         "multi-pending-idle-running-action-idle-unknown-unknown",
			initialState: events.Idle,
			sequence:     []events.SessionState{events.Idle, events.Running, events.RequiresAction, events.Idle, events.Unknown, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     "",
		},
		{
			name:         "multi-pending-running-unknown-idle-action-unknown",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.Unknown, events.Idle, events.RequiresAction, events.Unknown},
			wantState:    events.Unknown,
			wantLast:     events.RequiresAction,
		},
		{
			name:         "multi-pending-running-unknown-idle-running-idle",
			initialState: events.Running,
			sequence:     []events.SessionState{events.Running, events.Unknown, events.Idle, events.Running, events.Idle},
			wantState:    events.Idle,
			wantLast:     "",
		},
	}

	for _, backendName := range []string{"file", "sqlite"} {
		for _, tc := range cases {
			t.Run(backendName+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				backing, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, backing.Close()) })

				saved, err := backing.CreateSession(resource.Session{
					Metadata: resource.Metadata{Namespace: "one", Name: tc.name},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
					Status: resource.SessionStatus{
						SessionID:         serviceTestSessionID("id-" + tc.name),
						NativeID:          "id-" + tc.name,
						State:             tc.initialState,
						LastWorkState:     tc.initialLast,
						AppliedGeneration: 1,
					},
				})
				require.NoError(t, err)
				ref := resource.SessionRef{Namespace: "one", Name: tc.name, SessionID: saved.Status.SessionID}
				source := events.NewSource()
				currentSource := source

				entered := make(chan struct{}, 1)
				release := make(chan struct{})
				firstRead := true
				meta := &stateConflictStore{
					read: func(r resource.SessionRef) (resource.Session, error) {
						if firstRead {
							firstRead = false
							entered <- struct{}{}
							<-release
						}
						return backing.GetSession(r)
					},
					update: backing.UpdateSession,
				}
				handler := &stateHandler{
					meta: meta,
					uid:  saved.Metadata.UID,
					ref:  ref,
					stop: make(chan struct{}),
					current: func(_ resource.Session, src events.Source) bool {
						return currentSource.SameRun(src)
					},
				}
				t.Cleanup(func() { require.NoError(t, handler.Close()) })

				require.NoError(t, handler.Handle(newEvent(t, ref, source, tc.sequence[0])))
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("first stateHandler read did not start")
				}
				for i := 1; i < len(tc.sequence); i++ {
					if tc.switchSourceAt == i {
						currentSource = events.NewSource()
						source = currentSource
					}
					require.NoError(t, handler.Handle(newEvent(t, ref, source, tc.sequence[i])))
				}
				close(release)
				require.Eventually(t, handler.idle, time.Second, time.Millisecond)

				got, err := backing.GetSession(resource.SessionRef{SessionID: saved.Status.SessionID})
				require.NoError(t, err)
				require.Equal(t, tc.wantState, got.Status.State)
				require.Equal(t, tc.wantLast, got.Status.LastWorkState)
				assertRawStoredLastWorkState(t, dir, backendName, got, tc.wantLast)
			})
		}
	}
}

func TestLastWorkStateObservationLossAndGetSessionDowngrade(t *testing.T) {
	cases := []struct {
		name           string
		persistedState events.SessionState
		persistedLast  events.SessionState
		observed       events.SessionState
		stateObserved  bool
		sdkState       events.SessionState
		wantGetState   events.SessionState
		wantGetLast    events.SessionState
		wantLostLast   events.SessionState
	}{
		{
			name:           "running-downgraded-by-unknown-sdk",
			persistedState: events.Running,
			observed:       events.Running,
			stateObserved:  true,
			sdkState:       events.Unknown,
			wantGetState:   events.Unknown,
			wantGetLast:    events.Running,
			wantLostLast:   events.Running,
		},
		{
			name:           "requires-action-downgraded-by-unknown-sdk",
			persistedState: events.RequiresAction,
			observed:       events.RequiresAction,
			stateObserved:  true,
			sdkState:       events.Unknown,
			wantGetState:   events.Unknown,
			wantGetLast:    events.RequiresAction,
			wantLostLast:   events.RequiresAction,
		},
		{
			name:           "idle-downgraded-by-running-sdk-omits-old-last",
			persistedState: events.Running,
			persistedLast:  events.Running,
			observed:       events.Idle,
			stateObserved:  true,
			sdkState:       events.Running,
			wantGetState:   events.Unknown,
			wantGetLast:    "",
			wantLostLast:   "",
		},
		{
			name:           "confirmed-online-clears-stale-persisted-last",
			persistedState: events.Running,
			persistedLast:  events.RequiresAction,
			observed:       events.Running,
			stateObserved:  true,
			sdkState:       events.Running,
			wantGetState:   events.Running,
			wantGetLast:    "",
			wantLostLast:   events.Running,
		},
		{
			name:           "stream-observed-running-before-db-flush",
			persistedState: events.Idle,
			observed:       events.Running,
			stateObserved:  true,
			sdkState:       events.Unknown,
			wantGetState:   events.Unknown,
			wantGetLast:    events.Running,
			wantLostLast:   events.Running,
		},
		{
			name:           "unobserved-lane-inherits-persisted-last",
			persistedState: events.Running,
			persistedLast:  events.RequiresAction,
			observed:       events.Unknown,
			stateObserved:  false,
			sdkState:       events.Unknown,
			wantGetState:   events.Unknown,
			wantGetLast:    events.RequiresAction,
			wantLostLast:   events.RequiresAction,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, st.Close()) })

			saved, err := st.Meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: tc.name},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				Status: resource.SessionStatus{
					SessionID:         serviceTestSessionID("id-" + tc.name),
					NativeID:          "id-" + tc.name,
					State:             tc.persistedState,
					LastWorkState:     tc.persistedLast,
					AppliedGeneration: 1,
					RuntimeGeneration: 1,
				},
			})
			require.NoError(t, err)

			source := events.NewSource()
			l := &lane{
				binding:       &sessionBinding{Session: &stubStatusSession{status: agent.SessionStatus{State: tc.sdkState}}},
				source:        source,
				session:       saved,
				observedState: tc.observed,
				stateObserved: tc.stateObserved,
				done:          make(chan struct{}),
			}
			if !tc.stateObserved {
				l.lastWorkState = workState(tc.persistedLast)
			}
			run := &runBinding{started: true, done: make(chan struct{}), lanes: map[string]*lane{saved.Status.SessionID: l}}
			svc := &Service{meta: st.Meta, runs: map[string]*runBinding{"agent": run}, sessionOps: map[string]*sessionOperation{}}

			ref := resource.SessionRef{SessionID: saved.Status.SessionID}
			got, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, tc.wantGetState, got.Status.State)
			require.Equal(t, tc.wantGetLast, got.Status.LastWorkState)

			// Simulate observation loss persisting unknown before close.
			svc.observationLost(run, l, runtime.SessionInfo{SessionID: saved.Status.SessionID, Source: source})
			afterLoss, err := st.Meta.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.Unknown, afterLoss.Status.State)
			require.Equal(t, sessionObservationLost, afterLoss.Status.Reason)
			require.Equal(t, tc.wantLostLast, afterLoss.Status.LastWorkState)
		})
	}
}

func TestLastWorkStateSettleAbandonedCapturesWorkState(t *testing.T) {
	d := &exitFixtureDriver{}
	svc, run, l, info := exitFixture(t, d)
	l.binding.Session = &stubCloseStatusSession{
		Session: l.binding.Session,
		status:  agent.SessionStatus{State: events.RequiresAction},
	}
	require.NoError(t, svc.settleAbandoned(t.Context(), run, l))

	got, err := svc.GetSession(resource.SessionRef{SessionID: info.SessionID})
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), got.Status.State)
	require.Equal(t, events.RequiresAction, got.Status.LastWorkState)
}

func TestLastWorkStatePendingSettlementAndReconcileOpening(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	saved, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "pending-restore"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID("pending-restore"), NativeID: "pending-restore", State: "opening", LastWorkState: events.RequiresAction, AppliedGeneration: 1},
	})
	require.NoError(t, err)
	source := events.NewSource()
	d := &exitFixtureDriver{}
	op := &opening{
		address:      runtime.Address{Namespace: "one", SessionName: "pending-restore"},
		done:         make(chan struct{}),
		restoring:    true,
		operationErr: runtime.ErrWorkUnsettled,
		native:       runtime.SessionInfo{SessionID: saved.Status.NativeID, Source: source},
		requested:    saved,
		binding:      pendingBinding(d, saved.Status.NativeID),
	}
	close(op.done)
	run := &runBinding{
		runtimeName: "agent",
		started:     true,
		done:        make(chan struct{}),
		pending:     map[string]*opening{addressKey(op.address): op},
		lanes:       map[string]*lane{},
	}
	svc := NewWithOptions(st.Meta, st.Events, nil, Options{})
	svc.runs["agent"] = run
	t.Cleanup(func() {
		close(run.done)
		for _, owned := range svc.broadcasts {
			require.NoError(t, owned.broadcast.Close())
		}
		require.NoError(t, svc.stopContextProjection())
	})

	l, err := svc.settlePendingEvents(t.Context(), run, op, addressKey(op.address), saved)
	require.NoError(t, err)
	svc.mu.Lock()
	require.True(t, l.workStateCaptured)
	require.Equal(t, events.RequiresAction, l.lastWorkState)
	svc.mu.Unlock()
	closed, err := svc.settleReleasedLane(t.Context(), run, l, releasedLaneSettlement{
		reason:              resource.SessionReasonOwnerReleased,
		requirePublication:  true,
		retirePendingLocked: func() {},
	})
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
	require.Equal(t, events.RequiresAction, closed.Status.LastWorkState)

	// ReconcileOpening also preserves existing lastWorkState on closing/offline.
	saved2, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "reconcile-restore"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID("reconcile-restore"), NativeID: "reconcile-restore", State: events.Unknown, LastWorkState: events.Running, AppliedGeneration: 1},
	})
	require.NoError(t, err)
	op2 := &opening{
		address:   runtime.Address{Namespace: "one", SessionName: "reconcile-restore"},
		done:      make(chan struct{}),
		restoring: true,
		native:    runtime.SessionInfo{SessionID: saved2.Status.NativeID, Source: events.NewSource()},
		requested: saved2,
		binding:   pendingBinding(d, saved2.Status.NativeID),
	}
	close(op2.done)
	svc.mu.Lock()
	run.pending[addressKey(op2.address)] = op2
	svc.mu.Unlock()
	reconciled, err := svc.reconcileOpening(t.Context(), run, op2, false)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), reconciled.Status.State)
	require.Equal(t, events.Running, reconciled.Status.LastWorkState)
}

type stubCloseStatusSession struct {
	runtime.Session
	status agent.SessionStatus
}

func (s *stubCloseStatusSession) Status() agent.SessionStatus { return s.status.Clone() }
