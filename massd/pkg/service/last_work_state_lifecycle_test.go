package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type lwsDriver struct {
	pipe *runtimefixture.Outputs

	mu             sync.Mutex
	source         events.Source
	status         agent.SessionStatus
	statusCalls    atomic.Int32
	openErr        error
	openEntered    chan struct{}
	openRelease    chan struct{}
	openOnce       sync.Once
	resumeErr      error
	resumeReturnID string
	closeErrors    []error
	closeEvents    []events.SessionEvent
	closeEntered   chan struct{}
	closeRelease   chan struct{}
	closeOnce      sync.Once
	interruptFn    func(context.Context)
	exitCh         chan struct{}
	releaseCh      chan struct{}
	coreWaitCh     chan struct{}
	stopErrs       []error
	pendingErr     error
	sessions       map[string]agent.SessionStatus
	sessionSources map[string]events.Source
}

func newLWSDriver() *lwsDriver {
	return &lwsDriver{
		pipe:           runtimefixture.NewOutputs(512),
		sessions:       map[string]agent.SessionStatus{},
		sessionSources: map[string]events.Source{},
	}
}

func (d *lwsDriver) Outputs() *runtimefixture.Outputs { return d.pipe }

func (d *lwsDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *lwsDriver) OpenSession(ctx context.Context, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	if d.openEntered != nil {
		d.openOnce.Do(func() { close(d.openEntered) })
	}
	if d.openRelease != nil {
		select {
		case <-d.openRelease:
		case <-ctx.Done():
			return runtime.SessionInfo{}, ctx.Err()
		}
	}
	if d.openErr != nil {
		return runtime.SessionInfo{}, d.openErr
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	id := "lws-" + uuid.NewString()
	src := events.NewSource()
	d.source = src
	d.sessionSources[id] = src
	if d.status.State == "" {
		d.status = agent.SessionStatus{State: events.Idle}
	}
	d.sessions[id] = d.status.Clone()
	return runtime.SessionInfo{SessionID: id, Source: src}, nil
}

func (d *lwsDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}

func (d *lwsDriver) ResumeSession(ctx context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	err := d.resumeErr
	returnID := d.resumeReturnID
	if err != nil && returnID == "" {
		d.mu.Unlock()
		return runtime.SessionInfo{}, err
	}
	if returnID == "" {
		returnID = id
	}
	src := events.NewSource()
	d.source = src
	d.sessionSources[id] = src
	if d.status.State == "" {
		d.status = agent.SessionStatus{State: events.Unknown}
	}
	d.sessions[id] = d.status.Clone()
	d.mu.Unlock()
	if err != nil {
		return runtime.SessionInfo{SessionID: returnID, Source: src}, err
	}
	return runtime.SessionInfo{SessionID: returnID, Source: src}, nil
}

func (d *lwsDriver) SessionStatus(id string, source events.Source) agent.SessionStatus {
	d.statusCalls.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if current, ok := d.sessionSources[id]; ok && !current.SameRun(source) {
		return (agent.SessionStatus{}).Clone()
	}
	if st, ok := d.sessions[id]; ok {
		return st.Clone()
	}
	return d.status.Clone()
}

func (d *lwsDriver) setStatus(id string, state events.SessionState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := agent.SessionStatus{State: state}
	d.status = st
	if id != "" {
		d.sessions[id] = st
	}
}

func (d *lwsDriver) currentSource(id string) events.Source {
	d.mu.Lock()
	defer d.mu.Unlock()
	if src, ok := d.sessionSources[id]; ok {
		return src
	}
	return d.source
}

func (d *lwsDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return errors.New("unsupported")
}
func (d *lwsDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (d *lwsDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

func (d *lwsDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *lwsDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{Sent: runtime.Bool(true)}, nil
}

func (d *lwsDriver) PendingInteractions(string) ([]agent.InteractionRef, bool, error) {
	return nil, true, d.pendingErr
}

func (d *lwsDriver) CloseSession(ctx context.Context, _ string) error {
	if d.closeEntered != nil {
		d.closeOnce.Do(func() { close(d.closeEntered) })
	}
	if d.closeRelease != nil {
		select {
		case <-d.closeRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d.mu.Lock()
	evs := append([]events.SessionEvent(nil), d.closeEvents...)
	d.closeEvents = nil
	var err error
	if len(d.closeErrors) > 0 {
		err = d.closeErrors[0]
		d.closeErrors = d.closeErrors[1:]
	}
	d.mu.Unlock()
	for _, ev := range evs {
		if sendErr := d.pipe.Send(ctx, ev); sendErr != nil {
			return errors.Join(err, sendErr)
		}
	}
	return err
}

func (d *lwsDriver) Stop(context.Context) error {
	d.mu.Lock()
	var err error
	if len(d.stopErrs) > 0 {
		err = d.stopErrs[0]
		d.stopErrs = d.stopErrs[1:]
	}
	d.mu.Unlock()
	if err != nil {
		return err
	}
	d.pipe.End(nil)
	return nil
}

func (d *lwsDriver) emitState(ctx context.Context, t *testing.T, s resource.Session, src events.Source, state events.SessionState) {
	t.Helper()
	d.setStatus(s.Status.NativeID, state)
	ev, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   s.Metadata.Namespace,
		SessionName: s.Metadata.Name,
		SessionID:   s.Status.NativeID, Time: time.Now().UTC(),
	}, events.StateUpdate{State: state}, src)
	require.NoError(t, err)
	require.NoError(t, d.pipe.Send(ctx, ev))
}

func (d *lwsDriver) emitMessage(t *testing.T, s resource.Session, src events.Source, itemID string) {
	t.Helper()
	ev, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   s.Metadata.Namespace,
		SessionName: s.Metadata.Name,
		SessionID:   s.Status.NativeID,
		ItemID:      itemID,
		Time:        time.Now().UTC(),
	}, events.AgentMessage{MessageID: itemID, Content: []events.ContentBlock{events.Text(itemID)}}, src)
	require.NoError(t, err)
	require.NoError(t, d.pipe.Send(t.Context(), ev))
}

type lwsSession struct {
	*runtimefixture.Session
	driver *lwsDriver
}

func (s *lwsSession) InterruptForArchive(ctx context.Context) {
	if s.driver.interruptFn != nil {
		s.driver.interruptFn(ctx)
	}
}

func (s *lwsSession) LocalProcess() (agent.LocalProcess, bool) {
	if s.driver.exitCh == nil || s.driver.releaseCh == nil {
		return nil, false
	}
	return lwsProcess{exit: s.driver.exitCh, release: s.driver.releaseCh}, true
}

func (s *lwsSession) Wait(ctx context.Context) error {
	if s.driver.exitCh != nil {
		select {
		case <-s.driver.exitCh:
			return errors.New("process exited")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Session.Wait(ctx)
}

type lwsProcess struct {
	exit    chan struct{}
	release chan struct{}
}

func (p lwsProcess) WaitExit(ctx context.Context) (agent.ProcessExit, error) {
	select {
	case <-p.exit:
		return agent.ProcessExit{WaitErr: errors.New("exited")}, nil
	case <-ctx.Done():
		return agent.ProcessExit{}, ctx.Err()
	}
}

func (p lwsProcess) WaitRelease(ctx context.Context) error {
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type lwsCore struct {
	*runtimefixture.Core
	driver *lwsDriver
}

func (c *lwsCore) NewSession(address runtime.Address) runtime.Session {
	return &lwsSession{Session: c.Core.NewSession(address).(*runtimefixture.Session), driver: c.driver}
}

func (c *lwsCore) Wait(ctx context.Context) error {
	if c.driver.coreWaitCh != nil {
		select {
		case <-c.driver.coreWaitCh:
			return errors.New("runtime exited")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.Core.Wait(ctx)
}

func (c *lwsCore) LocalProcess() (agent.LocalProcess, bool) {
	if c.driver.coreWaitCh == nil || c.driver.releaseCh == nil {
		return nil, false
	}
	return lwsProcess{exit: c.driver.coreWaitCh, release: c.driver.releaseCh}, true
}

type lwsFactory struct{ driver *lwsDriver }

func (lwsFactory) Validate(runtime.Config) error            { return nil }
func (lwsFactory) ValidateInitialInput(runtime.Input) error { return nil }
func (f lwsFactory) New(string, runtime.Config) (runtime.Core, error) {
	return &lwsCore{Core: runtimefixture.New(f.driver), driver: f.driver}, nil
}

type lwsClock struct {
	mu     sync.Mutex
	timers []*lwsTimer
	fired  chan struct{}
}

type lwsTimer struct {
	clock   *lwsClock
	fn      func()
	stopped atomic.Bool
}

func (c *lwsClock) AfterFunc(_ time.Duration, fn func()) service.Timer {
	t := &lwsTimer{clock: c, fn: fn}
	c.mu.Lock()
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	if c.fired != nil {
		select {
		case c.fired <- struct{}{}:
		default:
		}
	}
	return t
}

func (t *lwsTimer) Stop() bool {
	return t.stopped.CompareAndSwap(false, true)
}

func (c *lwsClock) fireAll() {
	c.mu.Lock()
	timers := append([]*lwsTimer(nil), c.timers...)
	c.timers = nil
	c.mu.Unlock()
	for _, timer := range timers {
		if !timer.stopped.Load() {
			timer.fn()
		}
	}
}

type gatingEventStore struct {
	service.EventStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatingEventStore) Append(id string, batch []events.SessionEvent) (*string, error) {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
	return g.EventStore.Append(id, batch)
}

func openLWSService(t *testing.T, backendName string, driver *lwsDriver, opts service.Options) (*service.Service, metastore.MetaStore, string) {
	t.Helper()
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, history.Close()) })
	return openLWSServiceWithHistory(t, backendName, driver, history, opts)
}

func openLWSServiceWithHistory(t *testing.T, backendName string, driver *lwsDriver, history service.EventStore, opts service.Options) (*service.Service, metastore.MetaStore, string) {
	t.Helper()
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	svc := service.NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"fixture": lwsFactory{driver: driver},
	}), opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	return svc, meta, dir
}

func createLWSSession(t *testing.T, svc *service.Service, driver *lwsDriver, name string, initial events.SessionState) resource.Session {
	t.Helper()
	driver.setStatus("", initial)
	s, err := svc.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: name},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	driver.emitState(t.Context(), t, s, driver.currentSource(s.Status.NativeID), initial)
	require.Eventually(t, func() bool {
		got, readErr := svc.GetSession(resource.SessionRef{SessionID: s.Status.SessionID})
		return readErr == nil && got.Status.State == initial
	}, 2*time.Second, 2*time.Millisecond)
	return s
}

func readLWSRawStatus(t *testing.T, dir, backendName string, session resource.Session) map[string]json.RawMessage {
	t.Helper()
	var payload []byte
	switch backendName {
	case "sqlite":
		dsn := (&url.URL{
			Scheme:   "file",
			Path:     filepath.Join(dir, "metadata-authority.sqlite"),
			RawQuery: "mode=ro",
		}).String()
		db, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, conn.Close()) }()
		_, err = conn.ExecContext(t.Context(), `PRAGMA busy_timeout=5000;`)
		require.NoError(t, err)
		require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT payload FROM session WHERE session_id=?", session.Status.SessionID).Scan(&payload))
	case "file":
		var err error
		payload, err = os.ReadFile(filepath.Join(dir, "sessions", session.Metadata.Namespace, session.Metadata.Name, "state.json"))
		require.NoError(t, err)
	default:
		t.Fatalf("unknown backend %q", backendName)
	}
	var envelope struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	require.NoError(t, json.Unmarshal(payload, &envelope))
	return envelope.Status
}

func assertLWSRawKey(t *testing.T, dir, backendName string, session resource.Session, want events.SessionState) {
	t.Helper()
	raw := readLWSRawStatus(t, dir, backendName, session)
	if want == "" {
		_, present := raw["lastWorkState"]
		require.False(t, present, "expected lastWorkState omitted for %s", session.Metadata.Name)
		return
	}
	require.JSONEq(t, `"`+string(want)+`"`, string(raw["lastWorkState"]))
}

func TestLastWorkStateCloseArchiveAndRetry(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			driver := newLWSDriver()
			svc, meta, dir := openLWSService(t, backendName, driver, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})

			// Normal close from running, requires_action, and running->idle.
			for _, tc := range []struct {
				name     string
				states   []events.SessionState
				wantLast events.SessionState
			}{
				{name: "running-close", states: []events.SessionState{events.Running}, wantLast: events.Running},
				{name: "action-close", states: []events.SessionState{events.RequiresAction}, wantLast: events.RequiresAction},
				{name: "running-idle-close", states: []events.SessionState{events.Running, events.Idle}, wantLast: ""},
			} {
				s := createLWSSession(t, svc, driver, tc.name, tc.states[0])
				ref := resource.SessionRef{SessionID: s.Status.SessionID}
				src := driver.currentSource(s.Status.NativeID)
				for _, next := range tc.states[1:] {
					driver.emitState(t.Context(), t, s, src, next)
					require.Eventually(t, func() bool {
						got, err := svc.GetSession(ref)
						return err == nil && got.Status.State == next
					}, 2*time.Second, 2*time.Millisecond)
				}
				closed, err := svc.CloseSession(t.Context(), ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
				require.Equal(t, tc.wantLast, closed.Status.LastWorkState)
				assertLWSRawKey(t, dir, backendName, closed, tc.wantLast)
			}

			// Non-force archive rejects active session; force archive captures requires_action
			// and ignores teardown idle/unknown emitted during interrupt/close.
			active := createLWSSession(t, svc, driver, "archive-action", events.RequiresAction)
			activeRef := resource.SessionRef{SessionID: active.Status.SessionID}
			activeSrc := driver.currentSource(active.Status.NativeID)
			_, err := svc.ArchiveSessionWithForce(t.Context(), activeRef, false)
			require.ErrorIs(t, err, runtime.ErrFailedPrecondition)

			driver.interruptFn = func(ctx context.Context) {
				driver.emitState(ctx, t, active, activeSrc, events.Idle)
			}
			teardownIdle, err := events.NewEvent(events.EventBase{
				EventID: uuid.NewString(), Namespace: active.Metadata.Namespace, SessionName: active.Metadata.Name,
				SessionID: active.Status.NativeID, Time: time.Now().UTC(),
			}, events.StateUpdate{State: events.Idle}, activeSrc)
			require.NoError(t, err)
			teardownUnknown, err := events.NewEvent(events.EventBase{
				EventID: uuid.NewString(), Namespace: active.Metadata.Namespace, SessionName: active.Metadata.Name,
				SessionID: active.Status.NativeID, Time: time.Now().UTC(),
			}, events.StateUpdate{State: events.Unknown}, activeSrc)
			require.NoError(t, err)
			driver.mu.Lock()
			driver.closeErrors = []error{errors.New("transient close failure")}
			driver.closeEvents = []events.SessionEvent{teardownIdle, teardownUnknown}
			driver.mu.Unlock()

			_, err = svc.ArchiveSessionWithForce(t.Context(), activeRef, true)
			require.Error(t, err)
			closing, err := svc.GetSession(activeRef)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("closing"), closing.Status.State)
			require.Equal(t, events.RequiresAction, closing.Status.LastWorkState)

			// Retry must preserve the captured value.
			driver.interruptFn = nil
			driver.setStatus(active.Status.NativeID, events.Idle)
			archived, err := svc.ArchiveSessionWithForce(t.Context(), activeRef, true)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), archived.Status.State)
			require.True(t, archived.Spec.Archived)
			require.Equal(t, events.RequiresAction, archived.Status.LastWorkState)
			assertLWSRawKey(t, dir, backendName, archived, events.RequiresAction)

			// Closing a handleless unknown session preserves lastWorkState.
			detached, err := meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "unknown-close"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				Status:   resource.SessionStatus{SessionID: "00000000-0000-4000-8000-000000000014", NativeID: "detached-unknown", State: events.Unknown, LastWorkState: events.Running},
			})
			require.NoError(t, err)
			closedDetached, err := svc.CloseSession(t.Context(), resource.SessionRef{SessionID: detached.Status.SessionID})
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closedDetached.Status.State)
			require.Equal(t, events.Running, closedDetached.Status.LastWorkState)
			assertLWSRawKey(t, dir, backendName, closedDetached, events.Running)
		})
	}
}

func TestLastWorkStateResumeAndReofflineLoop(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			driver := newLWSDriver()
			svc, _, dir := openLWSService(t, backendName, driver, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})

			s := createLWSSession(t, svc, driver, "loop", events.Running)
			ref := resource.SessionRef{SessionID: s.Status.SessionID}
			closed, err := svc.CloseSession(t.Context(), ref)
			require.NoError(t, err)
			require.Equal(t, events.Running, closed.Status.LastWorkState)

			// Missing recovery material preserves lastWorkState.
			driver.mu.Lock()
			driver.resumeErr = errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing)
			driver.mu.Unlock()
			_, err = svc.ResumeSession(t.Context(), ref)
			require.Error(t, err)
			got, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), got.Status.State)
			require.Equal(t, events.Running, got.Status.LastWorkState)

			// Verify unconfirmed resume failure (not released) transitions to unknown while preserving lastWorkState.
			driver.mu.Lock()
			driver.resumeErr = errors.New("unconfirmed open failure")
			driver.mu.Unlock()
			_, err = svc.ResumeSession(t.Context(), ref)
			require.Error(t, err)
			got, err = svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.Unknown, got.Status.State)
			require.Equal(t, events.Running, got.Status.LastWorkState)

			// Re-open with unknown state: still preserves lastWorkState until confirmed online.
			driver2 := newLWSDriver()
			svc2, _, dir2 := openLWSService(t, backendName, driver2, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			s2 := createLWSSession(t, svc2, driver2, "loop2", events.RequiresAction)
			ref2 := resource.SessionRef{SessionID: s2.Status.SessionID}
			_, err = svc2.CloseSession(t.Context(), ref2)
			require.NoError(t, err)

			driver2.setStatus(s2.Status.NativeID, events.Unknown)
			resumedUnknown, err := svc2.ResumeSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Equal(t, events.Unknown, resumedUnknown.Status.State)
			require.Equal(t, events.RequiresAction, resumedUnknown.Status.LastWorkState)

			// Closing while still unknown preserves inherited lastWorkState.
			closedUnknown, err := svc2.CloseSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closedUnknown.Status.State)
			require.Equal(t, events.RequiresAction, closedUnknown.Status.LastWorkState)
			assertLWSRawKey(t, dir2, backendName, closedUnknown, events.RequiresAction)

			// Resume returning confirmed online clears lastWorkState immediately.
			driver2.setStatus(s2.Status.NativeID, events.Idle)
			resumedOnline, err := svc2.ResumeSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Equal(t, events.Idle, resumedOnline.Status.State)
			require.Empty(t, resumedOnline.Status.LastWorkState)
			assertLWSRawKey(t, dir2, backendName, resumedOnline, "")

			// Confirm via StateUpdate after unknown resume, then close again to verify recomputation.
			_, err = svc2.CloseSession(t.Context(), ref2)
			require.NoError(t, err)
			driver2.setStatus(s2.Status.NativeID, events.Unknown)
			resumedAgain, err := svc2.ResumeSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Equal(t, events.Unknown, resumedAgain.Status.State)
			driver2.emitState(t.Context(), t, s2, driver2.currentSource(s2.Status.NativeID), events.Running)
			require.Eventually(t, func() bool {
				cur, readErr := svc2.GetSession(ref2)
				return readErr == nil && cur.Status.State == events.Running && cur.Status.LastWorkState == ""
			}, 2*time.Second, 2*time.Millisecond)
			assertLWSRawKey(t, dir2, backendName, s2, "")

			reclosed, err := svc2.CloseSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), reclosed.Status.State)
			require.Equal(t, events.Running, reclosed.Status.LastWorkState)
			assertLWSRawKey(t, dir2, backendName, reclosed, events.Running)

			// Confirm idle clears running on the next cycle.
			driver2.setStatus(s2.Status.NativeID, events.Unknown)
			_, err = svc2.ResumeSession(t.Context(), ref2)
			require.NoError(t, err)
			driver2.emitState(t.Context(), t, s2, driver2.currentSource(s2.Status.NativeID), events.Idle)
			require.Eventually(t, func() bool {
				cur, readErr := svc2.GetSession(ref2)
				return readErr == nil && cur.Status.State == events.Idle && cur.Status.LastWorkState == ""
			}, 2*time.Second, 2*time.Millisecond)
			finalClosed, err := svc2.CloseSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Empty(t, finalClosed.Status.LastWorkState)
			assertLWSRawKey(t, dir2, backendName, finalClosed, "")
			assertLWSRawKey(t, dir, backendName, got, events.Running)
		})
	}
}

func TestLastWorkStateIdleOverloadExitAndStop(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName+"/idle-close", func(t *testing.T) {
			driver := newLWSDriver()
			clock := &lwsClock{fired: make(chan struct{}, 4)}
			svc, _, dir := openLWSService(t, backendName, driver, service.Options{SessionIdleTimeout: time.Minute, Clock: clock})
			s := createLWSSession(t, svc, driver, "idle-reclaim", events.Running)
			ref := resource.SessionRef{SessionID: s.Status.SessionID}
			driver.emitState(t.Context(), t, s, driver.currentSource(s.Status.NativeID), events.Idle)
			require.Eventually(t, func() bool {
				cur, err := svc.GetSession(ref)
				return err == nil && cur.Status.State == events.Idle
			}, 2*time.Second, 2*time.Millisecond)
			<-clock.fired
			clock.fireAll()
			require.Eventually(t, func() bool {
				cur, err := svc.GetSession(ref)
				return err == nil && cur.Status.State == "offline"
			}, 3*time.Second, 5*time.Millisecond)
			got, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Empty(t, got.Status.LastWorkState)
			assertLWSRawKey(t, dir, backendName, got, "")
		})

		t.Run(backendName+"/overload-close", func(t *testing.T) {
			driver := newLWSDriver()
			rawHistory, err := eventfile.Open(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rawHistory.Close()) })
			gate := &gatingEventStore{
				EventStore: rawHistory,
				entered:    make(chan struct{}),
				release:    make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(gate.release) })
			t.Cleanup(release)
			svc, meta, dir := openLWSServiceWithHistory(t, backendName, driver, gate, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			s := createLWSSession(t, svc, driver, "overload", events.Running)
			ref := resource.SessionRef{SessionID: s.Status.SessionID}
			src := driver.currentSource(s.Status.NativeID)
			gate.armed.Store(true)
			driver.emitMessage(t, s, src, "msg-gate")
			select {
			case <-gate.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("first message append did not block")
			}
			for i := range 140 {
				ev, err := events.NewEvent(events.EventBase{
					EventID:     uuid.NewString(),
					Namespace:   s.Metadata.Namespace,
					SessionName: s.Metadata.Name,
					SessionID:   s.Status.NativeID,
					ItemID:      "msg-" + uuid.NewString()[:8] + "-" + string(rune('a'+i%26)),
					Time:        time.Now().UTC(),
				}, events.AgentMessage{
					MessageID: "msg-" + uuid.NewString()[:8] + "-" + string(rune('a'+i%26)),
					Content:   []events.ContentBlock{events.Text("msg")},
				}, src)
				require.NoError(t, err)
				if sendErr := driver.pipe.Send(t.Context(), ev); sendErr != nil {
					break
				}
			}
			require.Eventually(t, func() bool {
				cur, readErr := meta.GetSession(ref)
				return readErr == nil && cur.Status.State == "closing"
			}, 3*time.Second, 5*time.Millisecond)
			release()
			require.Eventually(t, func() bool {
				cur, readErr := svc.GetSession(ref)
				return readErr == nil && cur.Status.State == "offline"
			}, 5*time.Second, 10*time.Millisecond)
			got, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.Running, got.Status.LastWorkState)
			assertLWSRawKey(t, dir, backendName, got, events.Running)
		})

		t.Run(backendName+"/single-session-exit-skips-sdk-status", func(t *testing.T) {
			driver := newLWSDriver()
			driver.exitCh = make(chan struct{})
			driver.releaseCh = make(chan struct{})
			svc, meta, dir := openLWSService(t, backendName, driver, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			s := createLWSSession(t, svc, driver, "exit-session", events.RequiresAction)
			ref := resource.SessionRef{SessionID: s.Status.SessionID}
			driver.setStatus(s.Status.NativeID, events.Idle)
			beforeCalls := driver.statusCalls.Load()
			close(driver.exitCh)
			close(driver.releaseCh)
			require.Eventually(t, func() bool {
				cur, err := meta.GetSession(ref)
				return err == nil && cur.Status.State == "offline"
			}, 3*time.Second, 5*time.Millisecond)
			require.Equal(t, beforeCalls, driver.statusCalls.Load(), "exited session must not read SDK Status()")
			got, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.RequiresAction, got.Status.LastWorkState)
			assertLWSRawKey(t, dir, backendName, got, events.RequiresAction)
		})

		t.Run(backendName+"/stop-runtime-retry-and-shutdown", func(t *testing.T) {
			driver := newLWSDriver()
			svc, _, dir := openLWSService(t, backendName, driver, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			sRun := createLWSSession(t, svc, driver, "stop-running", events.Running)
			sAct := createLWSSession(t, svc, driver, "stop-action", events.RequiresAction)
			sIdle := createLWSSession(t, svc, driver, "stop-idle", events.Idle)

			driver.mu.Lock()
			driver.stopErrs = []error{errors.New("transient stop failure")}
			driver.mu.Unlock()
			_, err := svc.StopRuntime(t.Context(), "agent")
			require.Error(t, err)

			// Even if SDK reports idle during retry, captured work states remain frozen.
			driver.setStatus(sRun.Status.NativeID, events.Idle)
			driver.setStatus(sAct.Status.NativeID, events.Idle)
			require.NoError(t, svc.Shutdown(t.Context()))

			for _, tc := range []struct {
				s    resource.Session
				want events.SessionState
			}{
				{sRun, events.Running},
				{sAct, events.RequiresAction},
				{sIdle, ""},
			} {
				got, readErr := svc.GetSession(resource.SessionRef{SessionID: tc.s.Status.SessionID})
				require.NoError(t, readErr)
				require.Equal(t, events.SessionState("offline"), got.Status.State)
				require.Equal(t, tc.want, got.Status.LastWorkState)
				assertLWSRawKey(t, dir, backendName, got, tc.want)
			}
		})

		t.Run(backendName+"/runtime-process-exit", func(t *testing.T) {
			driver := newLWSDriver()
			driver.coreWaitCh = make(chan struct{})
			driver.releaseCh = make(chan struct{})
			svc, _, dir := openLWSService(t, backendName, driver, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			s := createLWSSession(t, svc, driver, "runtime-exit", events.Running)
			ref := resource.SessionRef{SessionID: s.Status.SessionID}
			driver.setStatus(s.Status.NativeID, events.Idle)
			close(driver.coreWaitCh)
			close(driver.releaseCh)
			require.Eventually(t, func() bool {
				cur, err := svc.GetSession(ref)
				if err != nil || cur.Status.State != "offline" {
					return false
				}
				rt, err := svc.GetRuntime("agent")
				return err == nil && rt.Status.State == "stopped"
			}, 3*time.Second, 5*time.Millisecond)
			got, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.Running, got.Status.LastWorkState)
			assertLWSRawKey(t, dir, backendName, got, events.Running)
		})
	}
}
