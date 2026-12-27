package service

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
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type exitFreezeDriver struct {
	pipe *runtimefixture.Outputs

	mu             sync.Mutex
	sessionSources map[string]events.Source
	statuses       map[string]agent.SessionStatus
	exitCh         chan struct{}
	coreWaitCh     chan struct{}
	releaseCh      chan struct{}
	stops          atomic.Int32
}

func newExitFreezeDriver() *exitFreezeDriver {
	return &exitFreezeDriver{
		pipe:           runtimefixture.NewOutputs(64),
		sessionSources: map[string]events.Source{},
		statuses:       map[string]agent.SessionStatus{},
	}
}

func (d *exitFreezeDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*exitFreezeDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *exitFreezeDriver) Open(ctx context.Context, _ runtime.Address, req runtime.OpenRequest) (runtime.SessionInfo, error) {
	id := req.ResumeID
	if id == "" {
		id = "exit-freeze-" + uuid.NewString()[:8]
	}
	src := events.NewSource()
	d.mu.Lock()
	d.sessionSources[id] = src
	d.statuses[id] = agent.SessionStatus{State: events.Idle}
	d.mu.Unlock()
	return runtime.SessionInfo{SessionID: id, Source: src}, nil
}

func (d *exitFreezeDriver) SessionStatus(id string, source events.Source) agent.SessionStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	if current, ok := d.sessionSources[id]; ok && !current.SameRun(source) {
		return (agent.SessionStatus{}).Clone()
	}
	return d.statuses[id].Clone()
}

func (d *exitFreezeDriver) currentSource(id string) events.Source {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessionSources[id]
}

func (d *exitFreezeDriver) emitState(ctx context.Context, t *testing.T, s resource.Session, state events.SessionState) events.SessionEvent {
	t.Helper()
	d.mu.Lock()
	src := d.sessionSources[s.Status.SessionID]
	d.statuses[s.Status.SessionID] = agent.SessionStatus{State: state}
	d.mu.Unlock()
	ev, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   s.Metadata.Namespace,
		SessionName: s.Metadata.Name,
		SessionID:   s.Status.SessionID,
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: state}, src)
	require.NoError(t, err)
	require.NoError(t, d.pipe.Send(ctx, ev))
	return ev
}

func (*exitFreezeDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return errors.New("unsupported")
}
func (*exitFreezeDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (*exitFreezeDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{}, nil
}

func (*exitFreezeDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{}, nil
}

func (*exitFreezeDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, nil
}
func (*exitFreezeDriver) CloseSession(context.Context, string) error { return nil }
func (d *exitFreezeDriver) Stop(context.Context) error {
	d.stops.Add(1)
	d.pipe.End(nil)
	return nil
}

type exitFreezeProcess struct {
	exit    chan struct{}
	release chan struct{}
}

func (p exitFreezeProcess) WaitExit(ctx context.Context) (agent.ProcessExit, error) {
	select {
	case <-p.exit:
		return agent.ProcessExit{WaitErr: errors.New("exited")}, nil
	case <-ctx.Done():
		return agent.ProcessExit{}, ctx.Err()
	}
}

func (p exitFreezeProcess) WaitRelease(ctx context.Context) error {
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type exitFreezeSession struct {
	*runtimefixture.Session
	driver *exitFreezeDriver
}

func (s *exitFreezeSession) LocalProcess() (agent.LocalProcess, bool) {
	if s.driver.exitCh == nil || s.driver.releaseCh == nil {
		return nil, false
	}
	return exitFreezeProcess{exit: s.driver.exitCh, release: s.driver.releaseCh}, true
}

func (s *exitFreezeSession) Wait(ctx context.Context) error {
	if s.driver.exitCh != nil {
		select {
		case <-s.driver.exitCh:
			return errors.New("session process exited")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Session.Wait(ctx)
}

type exitFreezeCore struct {
	*runtimefixture.Core
	driver *exitFreezeDriver
}

func (c *exitFreezeCore) NewSession(address runtime.Address) runtime.Session {
	return &exitFreezeSession{Session: c.Core.NewSession(address).(*runtimefixture.Session), driver: c.driver}
}

func (c *exitFreezeCore) Wait(ctx context.Context) error {
	if c.driver.coreWaitCh != nil {
		select {
		case <-c.driver.coreWaitCh:
			return errors.New("runtime process exited")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.Core.Wait(ctx)
}

func (c *exitFreezeCore) LocalProcess() (agent.LocalProcess, bool) {
	if c.driver.coreWaitCh == nil || c.driver.releaseCh == nil {
		return nil, false
	}
	return exitFreezeProcess{exit: c.driver.coreWaitCh, release: c.driver.releaseCh}, true
}

type exitFreezeFactory struct {
	driver     *exitFreezeDriver
	nextDriver func() *exitFreezeDriver
}

func (exitFreezeFactory) Validate(runtime.Config) error            { return nil }
func (exitFreezeFactory) ValidateInitialInput(runtime.Input) error { return nil }
func (f exitFreezeFactory) New(string, runtime.Config) (runtime.Core, error) {
	driver := f.driver
	if f.nextDriver != nil {
		driver = f.nextDriver()
	}
	return &exitFreezeCore{Core: runtimefixture.New(driver), driver: driver}, nil
}

func openExitFreezeFixture(t *testing.T, backendName string, driver *exitFreezeDriver) (*Service, metastore.MetaStore, string) {
	t.Helper()
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	history, err := eventfile.Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, history.Close()) })
	svc := NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"fixture": exitFreezeFactory{driver: driver},
	}), Options{SessionIdleTimeout: DefaultSessionIdleTimeout})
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

func readRawStoredSessionStatus(t *testing.T, dir, backendName string, session resource.Session) map[string]json.RawMessage {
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

func assertRawStoredLastWorkState(t *testing.T, dir, backendName string, session resource.Session, want events.SessionState) {
	t.Helper()
	raw := readRawStoredSessionStatus(t, dir, backendName, session)
	if want == "" {
		_, present := raw["lastWorkState"]
		require.False(t, present, "expected lastWorkState omitted for %s/%s", backendName, session.Metadata.Name)
		return
	}
	require.JSONEq(t, `"`+string(want)+`"`, string(raw["lastWorkState"]))
}

func awaitSubState(t *testing.T, sub *Subscription, eventID string, want events.SessionState) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev, ok := <-sub.Events():
			require.True(t, ok, "subscription closed before receiving state %s", want)
			if ev.EventID == eventID {
				require.Equal(t, want, ev.Payload().(events.StateUpdate).State)
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for state %s event %s", want, eventID)
		}
	}
}

func TestLastWorkStateExitedSessionFreezeBlocksTeardownIdle(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, initial := range []events.SessionState{events.Running, events.RequiresAction} {
			t.Run(backendName+"/"+string(initial), func(t *testing.T) {
				driver := newExitFreezeDriver()
				driver.exitCh = make(chan struct{})
				driver.releaseCh = make(chan struct{})
				svc, meta, dir := openExitFreezeFixture(t, backendName, driver)
				s, err := svc.CreateSession(t.Context(), resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: "session-exit"},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				ref := resource.SessionRef{SessionID: s.Status.SessionID}
				driver.emitState(t.Context(), t, s, initial)
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					return readErr == nil && cur.Status.State == initial
				}, 2*time.Second, 2*time.Millisecond)

				sub, err := svc.SubscribeEvents(ref)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sub.Close()) })

				svc.mu.Lock()
				run := svc.runs["agent"]
				l := run.lanes[s.Status.SessionID]
				svc.mu.Unlock()
				require.NotNil(t, l)
				require.True(t, driver.currentSource(s.Status.SessionID).SameRun(l.source))

				// Hold sessionOperation so releaseExitedSession pauses after marking exit/releasing.
				unlockOp, err := svc.sessionOperation(s.Status.SessionID)
				require.NoError(t, err)
				releasedOp := sync.OnceFunc(unlockOp)
				t.Cleanup(releasedOp)

				close(driver.exitCh)
				close(driver.releaseCh)
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					return l.processExited && l.releasing
				}, 2*time.Second, 2*time.Millisecond)

				teardown := driver.emitState(t.Context(), t, s, events.Idle)
				awaitSubState(t, sub, teardown.EventID, events.Idle)

				releasedOp()
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					return readErr == nil && cur.Status.State == "offline"
				}, 3*time.Second, 5*time.Millisecond)

				got, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), got.Status.State)
				require.Equal(t, initial, got.Status.LastWorkState)
				assertRawStoredLastWorkState(t, dir, backendName, got, initial)
			})
		}
	}
}

func TestLastWorkStateExitedRuntimeFreezeBlocksTeardownIdle(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, initial := range []events.SessionState{events.Running, events.RequiresAction} {
			t.Run(backendName+"/"+string(initial), func(t *testing.T) {
				driver := newExitFreezeDriver()
				driver.coreWaitCh = make(chan struct{})
				driver.releaseCh = make(chan struct{})
				svc, meta, dir := openExitFreezeFixture(t, backendName, driver)
				s, err := svc.CreateSession(t.Context(), resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: "runtime-exit"},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				ref := resource.SessionRef{SessionID: s.Status.SessionID}
				driver.emitState(t.Context(), t, s, initial)
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					return readErr == nil && cur.Status.State == initial
				}, 2*time.Second, 2*time.Millisecond)

				sub, err := svc.SubscribeEvents(ref)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sub.Close()) })

				svc.mu.Lock()
				run := svc.runs["agent"]
				svc.mu.Unlock()
				require.NotNil(t, run)

				// Hold run.op so stopRuntime pauses after releaseExitedRuntime marks processExited/stopping.
				run.op.Lock()
				unlockRun := sync.OnceFunc(run.op.Unlock)
				t.Cleanup(unlockRun)

				close(driver.coreWaitCh)
				close(driver.releaseCh)
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					return run.processExited && run.stopping
				}, 2*time.Second, 2*time.Millisecond)

				teardown := driver.emitState(t.Context(), t, s, events.Idle)
				awaitSubState(t, sub, teardown.EventID, events.Idle)

				unlockRun()
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					if readErr != nil || cur.Status.State != "offline" {
						return false
					}
					rt, rtErr := svc.GetRuntime("agent")
					return rtErr == nil && rt.Status.State == "stopped"
				}, 3*time.Second, 5*time.Millisecond)

				got, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), got.Status.State)
				require.Equal(t, initial, got.Status.LastWorkState)
				assertRawStoredLastWorkState(t, dir, backendName, got, initial)
			})
		}
	}
}

func TestLastWorkStateRealIdleBeforeExitOmitsLastWorkState(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, kind := range []string{"session-exit", "runtime-exit"} {
			t.Run(backendName+"/"+kind, func(t *testing.T) {
				driver := newExitFreezeDriver()
				driver.releaseCh = make(chan struct{})
				if kind == "session-exit" {
					driver.exitCh = make(chan struct{})
				} else {
					driver.coreWaitCh = make(chan struct{})
				}
				svc, meta, dir := openExitFreezeFixture(t, backendName, driver)
				s, err := svc.CreateSession(t.Context(), resource.Session{
					Metadata: resource.Metadata{Namespace: "demo", Name: kind},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				ref := resource.SessionRef{SessionID: s.Status.SessionID}
				sub, err := svc.SubscribeEvents(ref)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sub.Close()) })

				driver.emitState(t.Context(), t, s, events.Running)
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					return readErr == nil && cur.Status.State == events.Running
				}, 2*time.Second, 2*time.Millisecond)

				idleEv := driver.emitState(t.Context(), t, s, events.Idle)
				awaitSubState(t, sub, idleEv.EventID, events.Idle)

				if kind == "session-exit" {
					close(driver.exitCh)
				} else {
					close(driver.coreWaitCh)
				}
				close(driver.releaseCh)
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					if readErr != nil || cur.Status.State != "offline" {
						return false
					}
					if kind == "runtime-exit" {
						rt, rtErr := svc.GetRuntime("agent")
						return rtErr == nil && rt.Status.State == "stopped"
					}
					return true
				}, 3*time.Second, 5*time.Millisecond)

				got, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), got.Status.State)
				require.Empty(t, got.Status.LastWorkState)
				assertRawStoredLastWorkState(t, dir, backendName, got, "")
			})
		}
	}
}

func TestLastWorkStateActiveStopRuntimeExitFreezeBlocksTeardownIdle(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, stopKind := range []string{"stop-runtime", "shutdown"} {
			for _, order := range []string{"stop-then-exit-run-op", "stop-then-exit-admission", "exit-then-stop"} {
				for _, initial := range []events.SessionState{events.Running, events.RequiresAction} {
					name := backendName + "/" + stopKind + "/" + order + "/" + string(initial)
					t.Run(name, func(t *testing.T) {
						driver := newExitFreezeDriver()
						driver.coreWaitCh = make(chan struct{})
						driver.releaseCh = make(chan struct{})
						svc, meta, dir := openExitFreezeFixture(t, backendName, driver)
						s, err := svc.CreateSession(t.Context(), resource.Session{
							Metadata: resource.Metadata{Namespace: "demo", Name: "active-stop-exit"},
							Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
						})
						require.NoError(t, err)
						ref := resource.SessionRef{SessionID: s.Status.SessionID}
						driver.emitState(t.Context(), t, s, initial)
						require.Eventually(t, func() bool {
							cur, readErr := meta.GetSession(ref)
							return readErr == nil && cur.Status.State == initial
						}, 2*time.Second, 2*time.Millisecond)

						sub, err := svc.SubscribeEvents(ref)
						require.NoError(t, err)
						t.Cleanup(func() { require.NoError(t, sub.Close()) })

						svc.mu.Lock()
						run := svc.runs["agent"]
						svc.mu.Unlock()
						require.NotNil(t, run)

						startStop := func() <-chan error {
							stopDone := make(chan error, 1)
							go func() {
								if stopKind == "stop-runtime" {
									_, stopErr := svc.StopRuntime(t.Context(), "agent")
									stopDone <- stopErr
									return
								}
								stopDone <- svc.Shutdown(t.Context())
							}()
							return stopDone
						}

						var stopDone <-chan error
						var releaseGate func()
						switch order {
						case "stop-then-exit-run-op":
							run.op.Lock()
							releaseGate = sync.OnceFunc(run.op.Unlock)
							t.Cleanup(releaseGate)
							stopDone = startStop()
							require.Eventually(t, func() bool {
								svc.mu.Lock()
								defer svc.mu.Unlock()
								return run.stopping && (stopKind != "shutdown" || svc.closing)
							}, 2*time.Second, 2*time.Millisecond)
							close(driver.coreWaitCh)
							close(driver.releaseCh)
							svc.releaseExitedRuntime(t.Context(), run, agent.ProcessExit{WaitErr: errors.New("runtime process exited")})
						case "stop-then-exit-admission":
							run.admission.RLock()
							releaseGate = sync.OnceFunc(run.admission.RUnlock)
							t.Cleanup(releaseGate)
							stopDone = startStop()
							require.Eventually(t, func() bool {
								svc.mu.Lock()
								ready := run.stopping && (stopKind != "shutdown" || svc.closing)
								svc.mu.Unlock()
								if !ready {
									return false
								}
								if run.op.TryLock() {
									run.op.Unlock()
									return false
								}
								return true
							}, 2*time.Second, 2*time.Millisecond)
							close(driver.coreWaitCh)
							close(driver.releaseCh)
							svc.releaseExitedRuntime(t.Context(), run, agent.ProcessExit{WaitErr: errors.New("runtime process exited")})
						case "exit-then-stop":
							run.op.Lock()
							releaseGate = sync.OnceFunc(run.op.Unlock)
							t.Cleanup(releaseGate)
							close(driver.coreWaitCh)
							close(driver.releaseCh)
							require.Eventually(t, func() bool {
								svc.mu.Lock()
								defer svc.mu.Unlock()
								return run.processExited && run.stopping
							}, 2*time.Second, 2*time.Millisecond)
							stopDone = startStop()
							if stopKind == "shutdown" {
								require.Eventually(t, func() bool {
									svc.mu.Lock()
									defer svc.mu.Unlock()
									return svc.closing
								}, 2*time.Second, 2*time.Millisecond)
							}
						default:
							t.Fatalf("unknown order %q", order)
						}

						teardown := driver.emitState(t.Context(), t, s, events.Idle)
						awaitSubState(t, sub, teardown.EventID, events.Idle)
						releaseGate()

						select {
						case stopErr := <-stopDone:
							require.NoError(t, stopErr)
						case <-time.After(3 * time.Second):
							t.Fatalf("%s did not complete after releasing gate", stopKind)
						}
						require.Eventually(t, func() bool {
							cur, readErr := meta.GetSession(ref)
							if readErr != nil || cur.Status.State != "offline" {
								return false
							}
							rt, rtErr := svc.GetRuntime("agent")
							return rtErr == nil && rt.Status.State == "stopped"
						}, 3*time.Second, 5*time.Millisecond)

						got, err := svc.GetSession(ref)
						require.NoError(t, err)
						require.Equal(t, events.SessionState("offline"), got.Status.State)
						require.Equal(t, initial, got.Status.LastWorkState)
						assertRawStoredLastWorkState(t, dir, backendName, got, initial)
						require.EqualValues(t, 1, driver.stops.Load())
					})
				}
			}
		}
	}
}

func TestLastWorkStateRealIdleBeforeExitDuringActiveStopOmitsLastWorkState(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		for _, stopKind := range []string{"stop-runtime", "shutdown"} {
			for _, order := range []string{"idle-before-stop-then-exit", "stop-then-real-idle-before-exit"} {
				name := backendName + "/" + stopKind + "/" + order
				t.Run(name, func(t *testing.T) {
					driver := newExitFreezeDriver()
					driver.coreWaitCh = make(chan struct{})
					driver.releaseCh = make(chan struct{})
					svc, meta, dir := openExitFreezeFixture(t, backendName, driver)
					s, err := svc.CreateSession(t.Context(), resource.Session{
						Metadata: resource.Metadata{Namespace: "demo", Name: "real-idle-stop"},
						Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
					})
					require.NoError(t, err)
					ref := resource.SessionRef{SessionID: s.Status.SessionID}
					driver.emitState(t.Context(), t, s, events.Running)
					require.Eventually(t, func() bool {
						cur, readErr := meta.GetSession(ref)
						return readErr == nil && cur.Status.State == events.Running
					}, 2*time.Second, 2*time.Millisecond)

					sub, err := svc.SubscribeEvents(ref)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, sub.Close()) })

					svc.mu.Lock()
					run := svc.runs["agent"]
					svc.mu.Unlock()
					require.NotNil(t, run)

					startStop := func() <-chan error {
						stopDone := make(chan error, 1)
						go func() {
							if stopKind == "stop-runtime" {
								_, stopErr := svc.StopRuntime(t.Context(), "agent")
								stopDone <- stopErr
								return
							}
							stopDone <- svc.Shutdown(t.Context())
						}()
						return stopDone
					}

					if order == "idle-before-stop-then-exit" {
						idleEv := driver.emitState(t.Context(), t, s, events.Idle)
						awaitSubState(t, sub, idleEv.EventID, events.Idle)
					}

					run.op.Lock()
					unlockRun := sync.OnceFunc(run.op.Unlock)
					t.Cleanup(unlockRun)
					stopDone := startStop()
					require.Eventually(t, func() bool {
						svc.mu.Lock()
						defer svc.mu.Unlock()
						return run.stopping && (stopKind != "shutdown" || svc.closing)
					}, 2*time.Second, 2*time.Millisecond)

					if order == "stop-then-real-idle-before-exit" {
						idleEv := driver.emitState(t.Context(), t, s, events.Idle)
						awaitSubState(t, sub, idleEv.EventID, events.Idle)
					}

					close(driver.coreWaitCh)
					close(driver.releaseCh)
					svc.releaseExitedRuntime(t.Context(), run, agent.ProcessExit{WaitErr: errors.New("runtime process exited")})
					unlockRun()

					select {
					case stopErr := <-stopDone:
						require.NoError(t, stopErr)
					case <-time.After(3 * time.Second):
						t.Fatalf("%s did not complete after releasing run.op", stopKind)
					}
					require.Eventually(t, func() bool {
						cur, readErr := meta.GetSession(ref)
						if readErr != nil || cur.Status.State != "offline" {
							return false
						}
						rt, rtErr := svc.GetRuntime("agent")
						return rtErr == nil && rt.Status.State == "stopped"
					}, 3*time.Second, 5*time.Millisecond)

					got, err := svc.GetSession(ref)
					require.NoError(t, err)
					require.Equal(t, events.SessionState("offline"), got.Status.State)
					require.Empty(t, got.Status.LastWorkState)
					assertRawStoredLastWorkState(t, dir, backendName, got, "")
					require.EqualValues(t, 1, driver.stops.Load())
				})
			}
		}
	}
}

func TestLastWorkStateStaleRuntimeExitDoesNotAffectRestartedGeneration(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			var (
				mu      sync.Mutex
				drivers []*exitFreezeDriver
			)
			nextDriver := func() *exitFreezeDriver {
				d := newExitFreezeDriver()
				mu.Lock()
				drivers = append(drivers, d)
				mu.Unlock()
				return d
			}

			dir := t.TempDir()
			meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, meta.Close()) })
			history, err := eventfile.Open(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, history.Close()) })
			svc := NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
				"fixture": exitFreezeFactory{nextDriver: nextDriver},
			}), Options{SessionIdleTimeout: DefaultSessionIdleTimeout})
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

			s1, err := svc.CreateSession(t.Context(), resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "gen1"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
			})
			require.NoError(t, err)
			ref1 := resource.SessionRef{SessionID: s1.Status.SessionID}

			mu.Lock()
			d1 := drivers[0]
			mu.Unlock()
			svc.mu.Lock()
			run1 := svc.runs["agent"]
			svc.mu.Unlock()
			require.NotNil(t, run1)

			d1.emitState(t.Context(), t, s1, events.Running)
			require.Eventually(t, func() bool {
				cur, readErr := meta.GetSession(ref1)
				return readErr == nil && cur.Status.State == events.Running
			}, 2*time.Second, 2*time.Millisecond)

			stopped, err := svc.StopRuntime(t.Context(), "agent")
			require.NoError(t, err)
			require.Equal(t, "stopped", stopped.Status.State)
			got1, err := svc.GetSession(ref1)
			require.NoError(t, err)
			require.Equal(t, events.Running, got1.Status.LastWorkState)
			require.EqualValues(t, 1, d1.stops.Load())

			svc.releaseExitedRuntime(t.Context(), run1, agent.ProcessExit{WaitErr: errors.New("stale exit")})
			require.EqualValues(t, 1, d1.stops.Load())

			_, err = svc.StartRuntime(t.Context(), "agent")
			require.NoError(t, err)
			s2, err := svc.CreateSession(t.Context(), resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "gen2"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
			})
			require.NoError(t, err)
			ref2 := resource.SessionRef{SessionID: s2.Status.SessionID}

			mu.Lock()
			require.Len(t, drivers, 2)
			d2 := drivers[1]
			mu.Unlock()
			svc.mu.Lock()
			run2 := svc.runs["agent"]
			svc.mu.Unlock()
			require.NotNil(t, run2)
			require.NotSame(t, run1, run2)

			sub2, err := svc.SubscribeEvents(ref2)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sub2.Close()) })

			d2.emitState(t.Context(), t, s2, events.Running)
			require.Eventually(t, func() bool {
				cur, readErr := meta.GetSession(ref2)
				return readErr == nil && cur.Status.State == events.Running
			}, 2*time.Second, 2*time.Millisecond)

			svc.releaseExitedRuntime(t.Context(), run1, agent.ProcessExit{WaitErr: errors.New("stale exit after restart")})
			svc.mu.Lock()
			currentRun := svc.runs["agent"]
			gen2Exited := run2.processExited
			gen2Stopping := run2.stopping
			gen2Captured := run2.lanes[s2.Status.SessionID].workStateCaptured
			svc.mu.Unlock()
			require.Same(t, run2, currentRun)
			require.False(t, gen2Exited)
			require.False(t, gen2Stopping)
			require.False(t, gen2Captured)

			idleEv := d2.emitState(t.Context(), t, s2, events.Idle)
			awaitSubState(t, sub2, idleEv.EventID, events.Idle)
			closed2, err := svc.CloseSession(t.Context(), ref2)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closed2.Status.State)
			require.Empty(t, closed2.Status.LastWorkState)
			assertRawStoredLastWorkState(t, dir, backendName, closed2, "")
			require.EqualValues(t, 0, d2.stops.Load())
		})
	}
}
