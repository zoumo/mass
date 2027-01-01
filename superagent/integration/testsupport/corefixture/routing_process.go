package corefixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

// This is the controlled execution boundary. Core, SQLite, MASS client,
// WebSocket transport and Service remain real; no model or external account runs.
type RouteDriver struct {
	Pipe          *runtimefixture.Outputs
	Mu            sync.Mutex
	Opens         int
	FailOpens     int
	AllowResume   bool
	CloseGate     <-chan struct{}
	Inputs        map[string][]runtime.Input
	Injects       map[string]int
	Sources       map[string]events.Source
	rejectPrompt  func(string) error
	injectErr     error
	InjectReceipt runtime.InjectReceipt
	Answer        func(string, any) (runtime.Acceptance, error)
	pending       map[string][]events.SessionEvent
}

func (d *RouteDriver) Outputs() *runtimefixture.Outputs { return d.Pipe }

func (*RouteDriver) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateTextInput(input)
}

func (*RouteDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *RouteDriver) OpenSession(_ context.Context, a runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	d.Opens++
	if d.FailOpens > 0 {
		d.FailOpens--
		return runtime.SessionInfo{}, errors.Join(runtime.Unavailable("fixture_prepare_failure"), runtime.ErrResourcesReleased)
	}
	id, source := a.Namespace+"/"+a.SessionName, events.NewSource()
	d.Sources[id] = source
	return runtime.SessionInfo{SessionID: id, Source: source}, nil
}

func (d *RouteDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	if !d.AllowResume {
		return runtime.SessionInfo{}, errors.New("unexpected resume")
	}
	source := events.NewSource()
	d.Sources[id] = source
	return runtime.SessionInfo{SessionID: id, Source: source}, nil
}

func (*RouteDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return errors.New("unexpected load")
}

func (*RouteDriver) CancelHistoryLoad(context.Context, string, string) error {
	return errors.New("unexpected load cancel")
}

func (d *RouteDriver) SendPrompt(_ context.Context, id string, input runtime.Input) (runtime.InputReceipt, error) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	if d.rejectPrompt != nil {
		if err := d.rejectPrompt(id); err != nil {
			return runtime.InputReceipt{Result: "not_applied", Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, err
		}
	}
	d.Inputs[id] = append(d.Inputs[id], input)
	return runtime.InputReceipt{Submission: "start", Result: "applied", Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}, nil
}

func (d *RouteDriver) Inject(_ context.Context, id string, input runtime.Input) (runtime.InjectReceipt, error) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	d.Inputs[id] = append(d.Inputs[id], input)
	d.Injects[id]++
	return d.InjectReceipt, d.injectErr
}

func (*RouteDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *RouteDriver) PendingInteractions(id string, source events.Source) ([]events.SessionEvent, bool, error) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	var pending []events.SessionEvent
	for _, event := range d.pending[id] {
		if source.SameRun(event.Source()) {
			pending = append(pending, event)
		}
	}
	return pending, d.pending != nil, nil
}

func (d *RouteDriver) RequestInteraction(ctx context.Context, event events.SessionEvent) error {
	// Chat rechecks the pending set before each delivery. Detach the immutable
	// payload once instead of round-tripping the entire set for every event.
	detached, err := event.Clone()
	if err != nil {
		return err
	}
	d.Mu.Lock()
	if d.pending == nil {
		d.pending = make(map[string][]events.SessionEvent)
	}
	d.pending[event.SessionID] = append(d.pending[event.SessionID], detached)
	d.Mu.Unlock()
	return d.Pipe.Send(ctx, event)
}

func (d *RouteDriver) AnswerInteraction(ctx context.Context, id, ref string, answer any) (runtime.Acceptance, error) {
	d.Mu.Lock()
	if d.Answer != nil {
		defer d.Mu.Unlock()
		return d.Answer(ref, answer)
	}
	for index, event := range d.pending[id] {
		request := event.Payload().(events.InteractionRequested)
		if string(request.Interaction) != ref || !d.Sources[id].SameRun(event.Source()) {
			continue
		}
		value, _ := answer.(map[string]any)
		switch request.Request.Kind {
		case events.InteractionPermission:
			if value["outcome"] != "selected" || value["optionId"] != "allow" {
				d.Mu.Unlock()
				return runtime.Acceptance{}, errors.New("unexpected permission answer")
			}
		case events.InteractionForm:
			content, _ := value["content"].(map[string]any)
			if value["action"] != "accept" || content["answer"] != "yes" {
				d.Mu.Unlock()
				return runtime.Acceptance{}, errors.New("unexpected form answer")
			}
		}
		d.pending[id] = append(d.pending[id][:index], d.pending[id][index+1:]...)
		d.Mu.Unlock()
		base := event.EventBase
		base.EventID, base.Time = uuid.NewString(), time.Now().UTC()
		closed, err := events.NewEvent(base, events.InteractionClosed{
			Interaction: request.Interaction, Outcome: events.InteractionAnswered,
		}, event.Source())
		if err != nil {
			return runtime.Acceptance{}, err
		}
		if err := d.Pipe.Send(ctx, closed); err != nil {
			return runtime.Acceptance{}, err
		}
		return runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}, nil
	}
	d.Mu.Unlock()
	return runtime.Acceptance{}, errors.New("unexpected answer")
}

func (d *RouteDriver) CloseSession(ctx context.Context, _ string) error {
	if d.CloseGate != nil {
		select {
		case <-d.CloseGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (d *RouteDriver) Stop(context.Context) error { d.Pipe.End(nil); return nil }

type routeTitleDriver struct {
	*RouteDriver
	setTitle func(context.Context, string, string) error
}

func (d routeTitleDriver) SetSessionTitle(ctx context.Context, id, title string) error {
	return d.setTitle(ctx, id, title)
}

func (d routeTitleDriver) SetSessionConfig(_ context.Context, _ string, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	return runtime.ConfigReceipt{
		Change:     change,
		Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)},
	}, nil
}

type routeFactory map[string]runtimefixture.Scenario

func (routeFactory) Validate(runtime.Config) error { return nil }

func (routeFactory) ValidateInitialInput(input runtime.Input) error {
	return runtime.ValidateTextInput(input)
}

func (f routeFactory) New(name string, _ runtime.Config) (runtime.Core, error) {
	driver, found := f[name]
	if !found {
		return nil, errors.Join(runtime.ErrResourcesReleased, errors.New("unexpected fixture Runtime"))
	}
	return runtimefixture.New(driver), nil
}

type RouteBoundary struct {
	URL            string
	Driver         *RouteDriver
	Svc            *service.Service
	meta           metastore.MetaStore
	history        *eventfile.Store
	DropNextCreate atomic.Bool
	Dropped        atomic.Int32
}

func (f *RouteBoundary) NativeID(t *testing.T, sessionID string) string {
	t.Helper()
	session, err := f.Svc.GetSession(resource.SessionRef{NativeID: sessionID})
	require.NoError(t, err)
	require.NotEmpty(t, session.Status.NativeID)
	return session.Status.NativeID
}

func (f *RouteBoundary) AppendHistory(t *testing.T, nativeID string, batch []events.SessionEvent) {
	t.Helper()
	session, err := f.Svc.GetSession(resource.SessionRef{NativeID: nativeID})
	require.NoError(t, err)
	persisted := slices.Clone(batch)
	for index := range persisted {
		require.Equal(t, nativeID, persisted[index].SessionID)
		require.Equal(t, session.Metadata.Namespace, persisted[index].Namespace)
		require.Equal(t, session.Metadata.Name, persisted[index].SessionName)
		persisted[index].SessionID = session.Status.SessionID
	}
	_, err = f.history.Append(session.Status.SessionID, persisted)
	require.NoError(t, err)
}

func (f *RouteBoundary) MarkOwnershipUnconfirmed(t *testing.T, ref resource.SessionRef, appliedGeneration uint64) resource.Session {
	t.Helper()
	current, err := f.Svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	current.Status.State, current.Status.Reason = events.Unknown, "state_unconfirmed_after_restart"
	current.Status.AppliedGeneration = appliedGeneration
	current, err = f.meta.UpdateSession(current)
	require.NoError(t, err)
	return current
}

const routeShutdownTimeout = 5 * time.Second

func NewRouteBoundary(t *testing.T) *RouteBoundary {
	t.Helper()
	return NewRouteBoundaryWithRuntime(t, "fixture")
}

func NewRouteBoundaryWithShutdownTimeout(t *testing.T, timeout time.Duration) *RouteBoundary {
	t.Helper()
	return newRouteBoundary(t, "fixture", nil, timeout)
}

func NewRouteBoundaryWithRuntime(t *testing.T, runtimeType string, runtimeNames ...string) *RouteBoundary {
	t.Helper()
	return newRouteBoundary(t, runtimeType, nil, routeShutdownTimeout, runtimeNames...)
}

func NewRouteTitleBoundary(t *testing.T, setTitle func(context.Context, string, string) error) *RouteBoundary {
	t.Helper()
	return newRouteBoundary(t, "claude", setTitle, routeShutdownTimeout, "agent")
}

func newRouteBoundary(t *testing.T, runtimeType string, setTitle func(context.Context, string, string) error, shutdownTimeout time.Duration, runtimeNames ...string) *RouteBoundary {
	t.Helper()
	if len(runtimeNames) == 0 {
		runtimeNames = []string{"agent"}
	}
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	drivers := make(routeFactory, len(runtimeNames))
	f := &RouteBoundary{meta: st.Meta, history: st.Events}
	for _, name := range runtimeNames {
		driver := &RouteDriver{Pipe: runtimefixture.NewOutputs(64), Inputs: map[string][]runtime.Input{}, Injects: map[string]int{}, Sources: map[string]events.Source{}}
		if f.Driver == nil {
			f.Driver = driver
		}
		drivers[name] = driver
		if setTitle != nil {
			drivers[name] = routeTitleDriver{RouteDriver: driver, setTitle: setTitle}
		}
	}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{runtimeType: drivers}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	for _, name := range runtimeNames {
		_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: runtimeType, Config: runtime.Config{}}})
		require.NoError(t, err)
	}
	api, err := transport.New(svc, transport.Options{WriteTimeout: time.Second, ServerVersion: "controlled-route-boundary", FixtureV7Methods: true})
	require.NoError(t, err)
	upstream := httptest.NewServer(api)
	f.Svc = svc
	f.URL = DropRPCResponse(t, "ws"+strings.TrimPrefix(upstream.URL, "http")+"/jsonrpc", func(method string) bool {
		return method == "session/create" && f.DropNextCreate.CompareAndSwap(true, false)
	}, func() { f.Dropped.Add(1) })
	t.Cleanup(func() {
		api.Shutdown()
		upstream.Close()
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
		t.Logf("controlled MASS transport and Driver released elapsed=%s", time.Since(started))
	})
	return f
}

func DropRPCResponse(t *testing.T, upstream string, drop func(string) bool, dropped func()) string {
	t.Helper()
	return ProxyRPC(t, upstream, func(method string, _ func()) bool { return drop(method) }, dropped)
}

func ProxyRPC(t *testing.T, upstream string, intercept func(string, func()) bool, dropped func()) string {
	t.Helper()
	return ProxyRPCWithParams(t, upstream, func(method string, _ json.RawMessage, closeConnection func()) bool {
		return intercept(method, closeConnection)
	}, dropped)
}

func ProxyRPCWithParams(t *testing.T, upstream string, intercept func(string, json.RawMessage, func()) bool, dropped func()) string {
	t.Helper()
	return ProxyRPCWithResponses(t, upstream, intercept, dropped, nil)
}

func ProxyRPCWithResponses(t *testing.T, upstream string, intercept func(string, json.RawMessage, func()) bool, dropped func(), observed func(string, json.RawMessage, json.RawMessage)) string {
	t.Helper()
	// Drop a successful WebSocket response after massd has performed the operation.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := http.Header{}
		if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
			headers.Set("Sec-WebSocket-Protocol", p)
		}
		if authorization := r.Header.Get("Authorization"); authorization != "" {
			headers.Set("Authorization", authorization)
		}
		up, resp, dialErr := websocket.DefaultDialer.DialContext(r.Context(), upstream, headers)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if dialErr != nil {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{up.Subprotocol()}}
		down, upgradeErr := upgrader.Upgrade(w, r, nil)
		if upgradeErr != nil {
			_ = up.Close()
			return
		}
		var mu sync.Mutex
		dropID := ""
		type request struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
			Params json.RawMessage `json:"params"`
		}
		requests := map[string]request{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = up.Close(); _ = down.Close() }()
			for {
				kind, data, readErr := down.ReadMessage()
				if readErr != nil {
					return
				}
				var req request
				if json.Unmarshal(data, &req) == nil {
					discard := intercept(req.Method, req.Params, func() { _ = down.Close() })
					if discard || observed != nil {
						mu.Lock()
						if discard {
							dropID = string(req.ID)
						}
						if observed != nil && len(req.ID) > 0 {
							requests[string(req.ID)] = req
						}
						mu.Unlock()
					}
				}
				if up.WriteMessage(kind, data) != nil {
					return
				}
			}
		}()
		for {
			kind, data, readErr := up.ReadMessage()
			if readErr != nil {
				break
			}
			var result struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(data, &result) == nil {
				mu.Lock()
				var req request
				var found bool
				if observed != nil {
					req, found = requests[string(result.ID)]
					delete(requests, string(result.ID))
				}
				discard := dropID != "" && string(result.ID) == dropID && len(result.Result) > 0
				mu.Unlock()
				if found {
					observed(req.Method, req.Params, data)
				}
				if discard {
					dropped()
					break
				}
			}
			if down.WriteMessage(kind, data) != nil {
				break
			}
		}
		_ = down.Close()
		_ = up.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return "ws" + strings.TrimPrefix(proxy.URL, "http") + "/jsonrpc"
}

// ControlRPC proxies JSON-RPC frames while giving the test two hooks. fail can
// answer a method with a synthetic service error without forwarding it; before
// runs exactly once per forwarded call and may block.
func ControlRPC(t *testing.T, upstream string, fail func(string) (string, string, bool), before func(string)) string {
	t.Helper()
	return controlRPC(t, upstream, func(method string, _ json.RawMessage) (string, string, bool) {
		if fail == nil {
			return "", "", false
		}
		return fail(method)
	}, before, nil)
}

func MissingSessionRPC(t *testing.T, upstream string, missing func(string) bool) string {
	t.Helper()
	return FailSessionRead(t, upstream, "not_found", "session_missing", missing)
}

func FailSessionRead(t *testing.T, upstream, code, reason string, fail func(string) bool) string {
	t.Helper()
	return controlRPC(t, upstream, func(method string, params json.RawMessage) (string, string, bool) {
		var request struct{ SessionRef resource.SessionRef }
		return code, reason, method == "session/get" && json.Unmarshal(params, &request) == nil &&
			fail(request.SessionRef.Namespace+"/"+request.SessionRef.Name)
	}, nil, nil)
}

func ObserveRPCNotifications(t *testing.T, upstream string, observed func(string, json.RawMessage)) string {
	t.Helper()
	return controlRPC(t, upstream, nil, nil, observed)
}

func controlRPC(t *testing.T, upstream string, fail func(string, json.RawMessage) (string, string, bool), before func(string), observed func(string, json.RawMessage)) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := http.Header{}
		if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
			headers.Set("Sec-WebSocket-Protocol", p)
		}
		if authorization := r.Header.Get("Authorization"); authorization != "" {
			headers.Set("Authorization", authorization)
		}
		up, resp, dialErr := websocket.DefaultDialer.DialContext(r.Context(), upstream, headers)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if dialErr != nil {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{up.Subprotocol()}}
		down, upgradeErr := upgrader.Upgrade(w, r, nil)
		if upgradeErr != nil {
			_ = up.Close()
			return
		}
		var writeMu sync.Mutex
		writeDown := func(messageType int, payload []byte) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			return down.WriteMessage(messageType, payload)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = up.Close(); _ = down.Close() }()
			for {
				kind, data, readErr := down.ReadMessage()
				if readErr != nil {
					return
				}
				var req struct {
					Params json.RawMessage `json:"params"`
					Method string          `json:"method"`
					ID     json.RawMessage `json:"id"`
				}
				if json.Unmarshal(data, &req) == nil && req.Method != "" {
					if fail != nil {
						if code, reason, ok := fail(req.Method, req.Params); ok {
							response := struct {
								JSONRPC string          `json:"jsonrpc"`
								ID      json.RawMessage `json:"id"`
								Error   struct {
									Code    int    `json:"code"`
									Message string `json:"message"`
									Data    struct {
										Code    string `json:"code"`
										Reason  string `json:"reason"`
										Message string `json:"message"`
									} `json:"data"`
								} `json:"error"`
							}{JSONRPC: "2.0", ID: req.ID}
							response.Error.Code = -32000
							response.Error.Message = "Synthetic failure"
							response.Error.Data = struct {
								Code    string `json:"code"`
								Reason  string `json:"reason"`
								Message string `json:"message"`
							}{Code: code, Reason: reason, Message: "Synthetic failure"}
							payload, _ := json.Marshal(response)
							if writeDown(websocket.TextMessage, payload) != nil {
								return
							}
							continue
						}
					}
					if before != nil {
						before(req.Method)
					}
				}
				if up.WriteMessage(kind, data) != nil {
					return
				}
			}
		}()
		for {
			kind, data, readErr := up.ReadMessage()
			if readErr != nil {
				break
			}
			if writeDown(kind, data) != nil {
				break
			}
			if observed != nil {
				var notification struct {
					Method string
					Params json.RawMessage
				}
				if json.Unmarshal(data, &notification) == nil && notification.Method != "" {
					observed(notification.Method, notification.Params)
				}
			}
		}
		_ = down.Close()
		_ = up.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return "ws" + strings.TrimPrefix(proxy.URL, "http") + "/jsonrpc"
}

const FixtureSessions = `sessions:
  router:
    workspace: %q
    runtimeRef: agent
    model: router-model
    effort: low
  issue:
    runtimeRef: agent
    model: issue-model
  ticket:
    templates:
      - name: default
        runtimeRef: agent
        model: ticket-model
        effort: medium
        description: Implement changes
      - name: review
        runtimeRef: agent
        model: review-model
        description: Review results
`

func (f *Fixture) ConfigureExecution(massdEndpoint string) {
	f.t.Helper()
	b, err := os.ReadFile(f.Config)
	require.NoError(f.t, err)
	b = append(b, fmt.Appendf(nil, "massd:\n  endpoint: %s\n", massdEndpoint)...)
	b = fmt.Appendf(b, FixtureSessions, f.Dir)
	require.NoError(f.t, os.WriteFile(f.Config, []byte(FixedListen(f.t, string(b))), 0o600))
}

const UnavailableFixtureMassd = "ws://127.0.0.1:1/jsonrpc"

func (f *Fixture) ExecutionWithUnavailableMassd() string {
	f.t.Helper()
	f.ConfigureExecution(UnavailableFixtureMassd)
	config, err := os.ReadFile(f.Config)
	require.NoError(f.t, err)
	return string(config)
}

func (f *Fixture) SwitchMassd(config, endpoint string) {
	f.t.Helper()
	require.Contains(f.t, config, UnavailableFixtureMassd)
	WriteFile(f.t, f.Config, strings.Replace(config, UnavailableFixtureMassd, endpoint, 1))
}

func Bindings(t *testing.T, p *Process) []sessionpkg.SessionBinding {
	t.Helper()
	_, data := Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings", "", nil)
	var page struct {
		Items []sessionpkg.SessionBinding `json:"items"`
	}
	require.NoError(t, json.Unmarshal(data, &page))
	return page.Items
}

func WaitBinding(t *testing.T, p *Process, role, identity, state string) sessionpkg.SessionBinding {
	t.Helper()
	var found sessionpkg.SessionBinding
	t.Cleanup(func() {
		if t.Failed() && found.State != state {
			t.Logf("last binding at failed readiness check: %+v", found)
		}
	})
	require.Eventually(t, func() bool {
		for _, b := range Bindings(t, p) {
			id := b.OwnerID
			if b.Role == "ticket" {
				id = b.ID
			}
			if b.Role == role && id == identity {
				found = b
				if b.State == state {
					return true
				}
			}
		}
		return false
	}, 15*time.Second, 50*time.Millisecond, "binding role=%s identity=%s state=%s", role, identity, state)
	return found
}

func RoleToken(t *testing.T, f *Fixture, b sessionpkg.SessionBinding) string {
	t.Helper()
	path := CapabilityPath(f, b)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	token, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "AUTHORIZATION='Bearer ")
	require.True(t, ok)
	token, ok = strings.CutSuffix(token, "'")
	require.True(t, ok)
	require.NotEmpty(t, token)
	roleByToken.Store(token, b.Role)
	t.Cleanup(func() { roleByToken.Delete(token) })
	return token
}

func CapabilityPath(f *Fixture, value any) string {
	var id, namespace, name string
	var generation int
	switch b := value.(type) {
	case sessionpkg.SessionBinding:
		id, generation, namespace, name = b.ID, b.Generation, b.Namespace, b.Name
	case *sessionpkg.SessionBinding:
		id, generation, namespace, name = b.ID, b.Generation, b.Namespace, b.Name
	default:
		panic("unsupported session binding")
	}
	binding := resource.CredentialBinding{ID: id, Generation: generation}
	return filepath.Join(f.Data, "mcp-files", binding.FileName(namespace, name))
}

func TicketBinding(b sessionpkg.SessionBinding) sessionpkg.SessionBinding { return b }

func RoleCall(t *testing.T, p *Process, token, tool string, args any) json.RawMessage {
	t.Helper()
	status, data := RequestMCPTool(t, p.Endpoint, tool, token, args)
	require.Equal(t, http.StatusOK, status, string(data))
	var result struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(data, &result))
	return result.Result
}

func NewRoute(op, workspace string, receipts ...model.Receipt) routing.RouteRequest {
	ids := make([]string, 0, len(receipts))
	requests := map[string]string{}
	for _, receipt := range receipts {
		ids = append(ids, receipt.MessageID)
		requests[receipt.MessageID] = receipt.EventID
	}
	return routing.RouteRequest{OperationID: op, MessageIDs: ids, RequestEventIDs: requests, Reason: "independent requested work", Targets: []routing.RouteTarget{{Create: &routing.NewIssue{Title: "Issue " + op, Workspace: workspace}, MessageIDs: ids}}}
}

func Decide(t *testing.T, p *Process, token string, r routing.RouteRequest) routing.RouteDecision {
	t.Helper()
	tool := "route_trigger_messages"
	if len(r.Targets) == 0 {
		tool = "ignore_trigger_messages"
	}
	data := RoleCall(t, p, token, tool, r)
	var result routing.RouteDecision
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

type ObservedRoutingEvent struct {
	ID     string `json:"event_id"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Sender struct {
		Kind    string `json:"kind"`
		IssueID string `json:"issue_id"`
	} `json:"sender"`
	Recipient struct {
		Kind    string `json:"kind"`
		IssueID string `json:"issue_id"`
	} `json:"recipient"`
	InternalInfo    string `json:"internal_info"`
	Returned        bool   `json:"returned"`
	ReturnedEventID string `json:"returnedEventId"`
}

func RoutingEvents(t *testing.T, p *Process, messageID string) []ObservedRoutingEvent {
	t.Helper()
	records := ReadRecord[struct{ Items []ObservedRoutingEvent }](t, p, "internal-events?limit=200&messageId="+messageID)
	return records.Items
}

func WaitRouteStatus(t *testing.T, p *Process, id, status string) ObservedRoutingEvent {
	t.Helper()
	var got ObservedRoutingEvent
	require.Eventually(t, func() bool {
		got = ReadRecord[ObservedRoutingEvent](t, p, "internal-events/"+id)
		return got.Status == status
	}, 15*time.Second, 50*time.Millisecond)
	return got
}

func WaitDelivered(t *testing.T, p *Process, message, role, owner string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		for _, d := range RoutingEvents(t, p, message) {
			if d.Recipient.Kind == role && d.Recipient.IssueID == owner && d.Status == "sent" && !d.Returned {
				id = d.ID
			}
		}
		return id != ""
	}, 15*time.Second, 50*time.Millisecond)
	return id
}

func (d *RouteDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
