package componentintegration_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type nativeOverloadGate struct {
	service.EventStore
	id      string
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (g *nativeOverloadGate) Append(id string, records []events.SessionEvent) (*string, error) {
	if id == g.id && len(records) > 0 && records[0].Type() == "agent.message" {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return g.EventStore.Append(id, records)
}

func TestTicket05NativeProvidersIsolateSaturatedSession(t *testing.T) {
	testTicket05NativeProviderIsolation(t, false)
}

func TestTicket05NativeProvidersIsolateDefaultMixedStream(t *testing.T) {
	testTicket05NativeProviderIsolation(t, true)
}

func testTicket05NativeProviderIsolation(t *testing.T, mixed bool) {
	t.Helper()
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			ownedRoot, rootErr := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, rootErr)
			// Keep the executable visible to TestMain's failure cleanup scan.
			peerDir := filepath.Join(root, "overload-"+kind)
			require.NoError(t, os.Mkdir(peerDir, 0o700))
			t.Cleanup(func() {
				assert.NoError(t, os.RemoveAll(peerDir))
				_, err := os.Stat(peerDir)
				assert.True(t, os.IsNotExist(err))
			})
			bin := filepath.Join(peerDir, "peer")
			linkFixture(t, bin, "lifecycle-peer")
			st, err := massdtest.OpenFileStores(filepath.Join(ownedRoot, "data"), false)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, st.Close()) })
			gate := &nativeOverloadGate{EventStore: st.Events, release: make(chan struct{}), entered: make(chan struct{})}
			var once sync.Once
			release := func() { once.Do(func() { close(gate.release) }) }
			defer release()
			reg := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}, "claude": claude.Factory{}})
			svc := service.NewWithOptions(st.Meta, gate, reg, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
			pidFile := filepath.Join(ownedRoot, "owned-pid")
			expectProcesses := false
			t.Cleanup(func() {
				release()
				// After a fatal assertion, shutdown must still drain the same
				// 160 durable appends as the successful observation path.
				cleanup, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancelCleanup()
				assert.NoError(t, svc.Shutdown(cleanup), "owned shutdown must be confirmed even after a failed assertion")
				owned, globErr := filepath.Glob(pidFile + ".*")
				assert.NoError(t, globErr)
				if expectProcesses {
					expected := 1 // Codex multiplexes both sessions in one owned process.
					if kind == "claude" {
						expected = 2
					}
					assert.Len(t, owned, expected)
				}
				for _, path := range owned {
					pid, readErr := os.ReadFile(path)
					if !assert.NoError(t, readErr) {
						continue
					}
					if assert.Eventually(t, func() bool {
						output, psErr := exec.CommandContext(cleanup, "ps", "-p", strings.TrimSpace(string(pid)), "-o", "pid=").Output()
						return psErr != nil && len(output) == 0 && cleanup.Err() == nil
					}, 3*time.Second, 20*time.Millisecond, "owned native process must be reaped: %s", pid) {
						t.Logf("PASS owned native process reaped pid=%s", pid)
					}
				}
			})
			wantSlowFacts := 160
			peerEnv := map[string]string{"PEER_PID": pidFile, "PEER_KIND": kind, "PEER_CONTROL": "overload"}
			if mixed {
				peerEnv["PEER_OVERLOAD_MIXED"] = "1"
				wantSlowFacts = 96
			}
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(peerEnv)}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			refs := map[string]resource.SessionRef{}
			wireRefs := map[string]resource.SessionRef{}
			for _, name := range []string{"healthy", "damaged"} {
				work := filepath.Join(ownedRoot, name)
				require.NoError(t, os.Mkdir(work, 0o700))
				r, e := svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: name}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work, DisableNativeEvents: !mixed}}})
				require.NoError(t, e)
				refs[name] = resource.SessionRef{SessionID: r.Status.SessionID}
				wireRefs[name] = resource.SessionRef{NativeID: r.Status.NativeID}
			}
			gate.id = refs["damaged"].SessionID
			expectProcesses = true
			h, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "synthetic"}))
			require.NoError(t, err)
			defer h.Shutdown()
			server := httptest.NewServer(h)
			defer server.Close()
			c := fixture.NewRPCClient(t, server.URL, "synthetic")
			observation, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			watch, err := c.Subscribe(observation, wireRefs["healthy"])
			require.NoError(t, err)
			defer watch.Close()
			var slowWatch *service.Subscription
			var slowStream chan []events.SessionEvent
			if mixed {
				slowWatch, err = svc.SubscribeEvents(refs["damaged"])
				require.NoError(t, err)
				defer slowWatch.Close()
				slowStream = make(chan []events.SessionEvent, 1)
				go func() {
					var got []events.SessionEvent
					for event := range slowWatch.Events() {
						got = append(got, event)
					}
					slowStream <- got
				}()
			}
			input := runtime.PromptInput{Content: []events.ContentBlock{events.Text("synthetic")}}
			require.NoError(t, fixture.DiscardResult(c.SendPromptV7(observation, wireRefs["damaged"], input.WithID(), nil)))
			select {
			case <-gate.entered:
			case <-observation.Done():
				t.Fatal("slow Session never reached the blocked append")
			}
			if !mixed {
				require.Eventually(t, func() bool {
					var r rpcwire.SessionV7
					return fixture.SaveResult(&r)(c.GetSessionV7(observation, wireRefs["damaged"])) == nil && r.Status.State == "closing"
				}, 3*time.Second, 10*time.Millisecond)
				if os.Getenv("MASS_REVIEW_OVERLOAD_FAIL") == kind {
					t.Fatal("injected failure after saturation before gate release")
				}
				requireOverloadOrResumeRequired(t, fixture.DiscardResult(c.SendPromptV7(observation, wireRefs["damaged"], input.WithID(), nil)))
			}
			require.NoError(t, fixture.DiscardResult(c.SendPromptV7(observation, wireRefs["healthy"], input.WithID(), nil)))
			var healthyID string
			nativeMarker := []byte("synthetic pressure")
			if kind == "claude" {
				nativeMarker = []byte("syntheticPressure")
			}
			isPressureObservation := func(event events.SessionEvent) bool {
				return event.Type() == "session.native_event" && event.Native != nil && bytes.Contains(event.Native.Raw, nativeMarker)
			}
			var healthyNative bool
			for {
				e, eErr := watch.Next(fixture.Context(t))
				require.NoError(t, eErr)
				if e.Type() == "agent.message" {
					healthyID = e.EventID
				}
				healthyNative = healthyNative || isPressureObservation(e)
				if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && healthyID != "" {
					break
				}
			}
			var healthy store.HistoryPage
			require.Eventually(t, func() bool {
				return fixture.SaveResult(&healthy)(c.HistoryV7(observation, wireRefs["healthy"], store.HistoryQuery{Types: []string{"agent.message"}})) == nil && len(healthy.Events) == 1
			}, 5*time.Second, 10*time.Millisecond)
			require.Len(t, healthy.Events, 1)
			require.Equal(t, healthyID, healthy.Events[0].EventID)
			var slow store.HistoryPage
			require.NoError(t, fixture.SaveResult(&slow)(c.HistoryV7(observation, wireRefs["damaged"], store.HistoryQuery{Types: []string{"agent.message"}})))
			require.Empty(t, slow.Events, "healthy native turn completed after saturation while slow storage remained gated")
			if mixed {
				require.True(t, healthyNative, "the healthy turn retained native events at the default setting")
				var r rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&r)(c.GetSessionV7(observation, wireRefs["damaged"])))
				require.NotEqual(t, events.SessionState("closing"), r.Status.State, "mixed transport pressure is not business overload")
			}
			release()
			if mixed {
				require.Eventually(t, func() bool {
					return fixture.SaveResult(&slow)(c.HistoryV7(observation, wireRefs["damaged"], store.HistoryQuery{Limit: 200, Types: []string{"agent.message"}})) == nil &&
						len(slow.Events) == wantSlowFacts
				}, 10*time.Second, 10*time.Millisecond, "mixed stream drains all native facts when storage resumes")
			}
			_, err = svc.CloseSession(observation, refs["damaged"])
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return fixture.SaveResult(&slow)(c.HistoryV7(observation, wireRefs["damaged"], store.HistoryQuery{Limit: 200, Types: []string{"agent.message"}})) == nil && len(slow.Events) == wantSlowFacts
			}, 5*time.Second, 10*time.Millisecond)
			require.Len(t, slow.Events, wantSlowFacts)
			if mixed {
				require.NoError(t, slowWatch.Close())
				var ids, committed []string
				native := 0
				for _, event := range <-slowStream {
					if isPressureObservation(event) {
						native++
					}
					if event.Type() == "agent.message" {
						ids = append(ids, event.EventID)
					}
				}
				for _, event := range slow.Events {
					committed = append(committed, event.EventID)
				}
				require.NoError(t, slowWatch.Err())
				require.Equal(t, wantSlowFacts, native)
				require.Equal(t, committed, ids)
			}
			for i, e := range slow.Events {
				message, ok := e.Payload().(events.AgentMessage)
				require.True(t, ok)
				expectedID := fixture.MessageItemID(kind, fmt.Sprintf("final-%d", i))
				require.Equal(t, expectedID, message.MessageID)
				require.Equal(t, []events.ContentBlock{events.Text("complete synthetic fact")}, message.Content)
				require.Equal(t, "default/damaged", e.SessionID)
				e.SessionID = refs["damaged"].SessionID
				requireCommittedFact(t, st.Events, e)
			}
			require.NoError(t, svc.Shutdown(observation))
			t.Logf("PASS synthetic native provider: healthy JSON-RPC/subscription/history completes before gate release; %d ordered full facts retained; native processes reaped", wantSlowFacts)
		})
	}
}

func requireOverloadOrResumeRequired(t *testing.T, err error) {
	t.Helper()
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	switch public.Code {
	case "resource_exhausted":
		require.Equal(t, "session_delivery_overloaded", public.Reason)
	case "conflict":
		require.Equal(t, "session_resume_required", public.Reason)
	default:
		require.FailNow(t, "unexpected saturated Session admission error", "%v", err)
	}
}

// A subprocess makes a fatal assertion observable without failing this parent.
// The child uses the actual native adapters and fails while storage is gated.
func TestOverloadFailureCleanupReadback(t *testing.T) {
	// Subprocesses link these builds into their own process ownership roots.
	fixtureBinary(t, "lifecycle-peer")
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			bounded, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(bounded, executable, "-test.v", "-test.run=^TestTicket05NativeProvidersIsolateSaturatedSession$/"+kind+"$")
			cmd.Env = append(os.Environ(), "MASS_REVIEW_OVERLOAD_FAIL="+kind, massdtest.ParentFixtureDirEnv+"="+root)
			output, runErr := cmd.CombinedOutput()
			t.Log(string(output))
			require.Error(t, runErr, "child must retain the deliberately injected assertion failure")
			require.NoError(t, bounded.Err())
			require.Contains(t, string(output), "injected failure after saturation before gate release")
			expected := 1
			if kind == "claude" {
				expected = 2
			}
			require.Equal(t, expected, strings.Count(string(output), "PASS owned native process reaped pid="), "all provider-owned PIDs independently read back after failure")
			require.NotContains(t, string(output), "Error Trace:", "cleanup must add no assertion failures to the deliberately failed child")
			require.Contains(t, string(output), "PASS no owned test-peer/application processes remain")
			require.NotContains(t, string(output), "FAIL: leaked owned child")
		})
	}
}
