package componentintegration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"sync"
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

type raceStateDriver struct {
	pipe *runtimefixture.Outputs

	mu      sync.Mutex
	sources map[string]events.Source
	status  map[string]agent.SessionStatus
}

func newRaceStateDriver() *raceStateDriver {
	return &raceStateDriver{
		pipe:    runtimefixture.NewOutputs(64),
		sources: map[string]events.Source{},
		status:  map[string]agent.SessionStatus{},
	}
}

func (d *raceStateDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*raceStateDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *raceStateDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	id := "race-" + uuid.NewString()[:8]
	src := events.NewSource()
	d.mu.Lock()
	d.sources[id] = src
	d.status[id] = agent.SessionStatus{State: events.Idle}
	d.mu.Unlock()
	return runtime.SessionInfo{SessionID: id, Source: src}, nil
}

func (d *raceStateDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}

func (d *raceStateDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	src := events.NewSource()
	d.mu.Lock()
	d.sources[id] = src
	d.status[id] = agent.SessionStatus{State: events.Idle}
	d.mu.Unlock()
	return runtime.SessionInfo{SessionID: id, Source: src}, nil
}

func (d *raceStateDriver) SessionStatus(id string, source events.Source) agent.SessionStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	if current, ok := d.sources[id]; ok && !current.SameRun(source) {
		return (agent.SessionStatus{}).Clone()
	}
	return d.status[id].Clone()
}

func (d *raceStateDriver) setStatus(id string, state events.SessionState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status[id] = agent.SessionStatus{State: state}
}

func (d *raceStateDriver) source(id string) events.Source {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sources[id]
}

func (*raceStateDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return nil
}
func (*raceStateDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (*raceStateDriver) SendPrompt(context.Context, string, runtime.Input) (runtime.InputReceipt, error) {
	return runtime.InputReceipt{}, nil
}

func (*raceStateDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{}, nil
}

func (*raceStateDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, nil
}
func (*raceStateDriver) CloseSession(context.Context, string) error { return nil }
func (d *raceStateDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type raceStateFactory struct{ driver *raceStateDriver }

func (raceStateFactory) Validate(runtime.Config) error            { return nil }
func (raceStateFactory) ValidateInitialInput(runtime.Input) error { return nil }
func (f raceStateFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func TestLastWorkStateAsyncStateHandlerCloseAndShutdownRaces(t *testing.T) {
	emit := func(t *testing.T, driver *raceStateDriver, s resource.Session, state events.SessionState, sub *service.Subscription) {
		t.Helper()
		driver.setStatus(s.Status.NativeID, state)
		ev, err := events.NewEvent(events.EventBase{
			EventID:     uuid.NewString(),
			Namespace:   s.Metadata.Namespace,
			SessionName: s.Metadata.Name,
			SessionID:   s.Status.NativeID,
			Time:        time.Now().UTC(),
		}, events.StateUpdate{State: state}, driver.source(s.Status.NativeID))
		require.NoError(t, err)
		require.NoError(t, driver.pipe.Send(t.Context(), ev))
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		got, err := nextSubscription(sub, ctx)
		require.NoError(t, err)
		require.Equal(t, ev.EventID, got.EventID)
	}

	type raceCase struct {
		name      string
		initial   events.SessionState
		sequence  []events.SessionState
		blockOn   events.SessionState
		action    string // "close", "shutdown", "flush"
		wantState events.SessionState
		wantLast  events.SessionState
		sdkLead   events.SessionState
	}

	cases := []raceCase{
		{
			name:      "idle-running-close-before-flush",
			initial:   events.Idle,
			sequence:  []events.SessionState{events.Running},
			blockOn:   events.Running,
			action:    "close",
			wantState: "offline",
			wantLast:  events.Running,
		},
		{
			name:      "running-idle-close-before-flush",
			initial:   events.Running,
			sequence:  []events.SessionState{events.Idle},
			blockOn:   events.Idle,
			action:    "close",
			wantState: "offline",
			wantLast:  "",
		},
		{
			name:      "running-unknown-close-before-flush",
			initial:   events.Running,
			sequence:  []events.SessionState{events.Unknown},
			blockOn:   events.Unknown,
			action:    "close",
			wantState: "offline",
			wantLast:  events.Running,
		},
		{
			name:      "idle-running-shutdown-before-flush",
			initial:   events.Idle,
			sequence:  []events.SessionState{events.Running},
			blockOn:   events.Running,
			action:    "shutdown",
			wantState: "offline",
			wantLast:  events.Running,
		},
		{
			name:      "coalesce-idle-running-unknown",
			initial:   events.Idle,
			sequence:  []events.SessionState{events.Running, events.Unknown},
			blockOn:   events.Running,
			action:    "flush",
			wantState: events.Unknown,
			wantLast:  events.Running,
		},
		{
			name:      "coalesce-running-requires-action-unknown",
			initial:   events.Running,
			sequence:  []events.SessionState{events.RequiresAction, events.Unknown},
			blockOn:   events.RequiresAction,
			action:    "flush",
			wantState: events.Unknown,
			wantLast:  events.RequiresAction,
		},
		{
			name:      "coalesce-running-idle-unknown",
			initial:   events.Running,
			sequence:  []events.SessionState{events.Idle, events.Unknown},
			blockOn:   events.Idle,
			action:    "flush",
			wantState: events.Unknown,
			wantLast:  "",
		},
		{
			name:      "sdk-status-ahead-of-stream",
			initial:   events.Idle,
			sdkLead:   events.RequiresAction,
			action:    "close",
			wantState: "offline",
			wantLast:  events.RequiresAction,
		},
	}

	for _, backendName := range []string{"file", "sqlite"} {
		for _, tc := range cases {
			t.Run(backendName+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, meta.Close()) })
				history, err := eventfile.Open(t.TempDir(), false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, history.Close()) })

				gate := &targetStateGate{
					MetaStore: meta,
					entered:   make(chan struct{}),
					release:   make(chan struct{}),
				}
				release := sync.OnceFunc(func() { close(gate.release) })
				t.Cleanup(release)

				driver := newRaceStateDriver()
				svc := service.NewWithOptions(gate, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
					"fixture": raceStateFactory{driver: driver},
				}), service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
				t.Cleanup(func() {
					release()
					require.NoError(t, svc.Shutdown(context.Background()))
				})

				_, err = svc.CreateRuntime(resource.Runtime{
					Metadata: resource.Metadata{Name: "agent"},
					Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
				})
				require.NoError(t, err)
				s, err := svc.CreateSession(t.Context(), resource.Session{
					Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				ref := resource.SessionRef{SessionID: s.Status.SessionID}
				sub, err := svc.SubscribeEvents(ref)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sub.Close()) })

				// Settle initial state first without blocking.
				emit(t, driver, s, tc.initial, sub)
				require.Eventually(t, func() bool {
					cur, readErr := meta.GetSession(ref)
					return readErr == nil && cur.Status.State == tc.initial
				}, 2*time.Second, 2*time.Millisecond)

				if tc.blockOn != "" {
					gate.arm(tc.blockOn)
				}
				for index, next := range tc.sequence {
					emit(t, driver, s, next, sub)
					if index == 0 && tc.blockOn != "" {
						select {
						case <-gate.entered:
						case <-time.After(2 * time.Second):
							t.Fatalf("stateHandler did not block on %s", tc.blockOn)
						}
					}
				}
				if tc.sdkLead != "" {
					driver.setStatus(s.Status.NativeID, tc.sdkLead)
				}

				switch tc.action {
				case "close":
					closed, closeErr := svc.CloseSession(t.Context(), ref)
					require.NoError(t, closeErr)
					require.Equal(t, tc.wantState, closed.Status.State)
					require.Equal(t, tc.wantLast, closed.Status.LastWorkState)
					release()
				case "shutdown":
					shutDone := make(chan error, 1)
					go func() { shutDone <- svc.Shutdown(context.Background()) }()
					require.Eventually(t, func() bool {
						cur, readErr := meta.GetSession(ref)
						return readErr == nil && cur.Status.State == tc.wantState && cur.Status.LastWorkState == tc.wantLast
					}, 3*time.Second, 2*time.Millisecond)
					release()
					select {
					case shutErr := <-shutDone:
						require.NoError(t, shutErr)
					case <-time.After(3 * time.Second):
						t.Fatal("shutdown did not finish after releasing stateHandler")
					}
				case "flush":
					release()
					require.Eventually(t, func() bool {
						cur, readErr := meta.GetSession(ref)
						return readErr == nil && cur.Status.State == tc.wantState && cur.Status.LastWorkState == tc.wantLast
					}, 2*time.Second, 2*time.Millisecond)
				}

				got, err := svc.GetSession(ref)
				require.NoError(t, err)
				require.Equal(t, tc.wantState, got.Status.State)
				require.Equal(t, tc.wantLast, got.Status.LastWorkState)

				raw := readLWSLifecycleRawStatus(t, dir, backendName, got)
				if tc.wantLast == "" {
					_, ok := raw["lastWorkState"]
					require.False(t, ok, "expected lastWorkState key omitted in %s", backendName)
				} else {
					require.JSONEq(t, `"`+string(tc.wantLast)+`"`, string(raw["lastWorkState"]))
				}
			})
		}
	}
}

type targetStateGate struct {
	metastore.MetaStore
	mu      sync.Mutex
	target  events.SessionState
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (g *targetStateGate) arm(target events.SessionState) {
	g.mu.Lock()
	g.target = target
	g.armed = true
	g.mu.Unlock()
}

func (g *targetStateGate) UpdateSession(r resource.Session) (resource.Session, error) {
	g.mu.Lock()
	block := g.armed && r.Status.State == g.target
	if block {
		g.armed = false
	}
	g.mu.Unlock()
	if block {
		close(g.entered)
		<-g.release
	}
	return g.MetaStore.UpdateSession(r)
}

func readLWSLifecycleRawStatus(t *testing.T, dir, backendName string, session resource.Session) map[string]json.RawMessage {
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
