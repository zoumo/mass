package componentintegration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

type configNativeFactory struct {
	runtime.Factory
	peer *fixture.ConfigNativePeer
}

func (f configNativeFactory) New(name string, config runtime.Config) (runtime.Driver, error) {
	d, err := f.Factory.New(name, config)
	if err == nil {
		f.peer.Driver = d
	}
	return d, err
}

func liveConfigHTTP(t *testing.T, kind string, allowShutdownError ...bool) (*service.Service, *client.Client, string, *fixture.ConfigNativePeer, resource.Session) {
	t.Helper()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), kind)
	cwd := peer.CWD
	configDir := t.TempDir()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	var factory runtime.Factory = codex.Factory{RecoveryDir: t.TempDir()}
	if kind == "claude" {
		factory = claude.Factory{RecoveryDir: t.TempDir()}
	}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewRegistry(map[string]runtime.Factory{kind: configNativeFactory{Factory: factory, peer: peer}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		err := svc.Shutdown(fixture.Context(t))
		if len(allowShutdownError) > 0 && allowShutdownError[0] {
			t.Logf("disconnected native cleanup result: %v", err)
		} else {
			require.NoError(t, err)
		}
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"executable": peer.Executable, "envPolicy": "replace", "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": configDir})}}})
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(h.Shutdown)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	c := fixture.NewRPCClient(t, server.URL, "")
	var created resource.Session
	require.NoError(t, c.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "configured"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd, Config: &runtime.InitialSessionConfig{Model: "initial/model", Effort: "initial/effort"}}}}, &created))
	if kind == "claude" {
		key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
		dir := filepath.Join(configDir, "projects", key)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		row := map[string]any{"type": "user", "uuid": "saved", "parentUuid": nil, "sessionId": created.Status.SessionID, "cwd": cwd, "message": map[string]any{"role": "user", "content": "retained"}}
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, created.Status.SessionID+".jsonl"), append(raw, '\n'), 0o600))
	}
	return svc, c, fixture.RPCEndpoint(server.URL), peer, created
}

type configCallResult struct {
	receipt runtime.ConfigReceipt
	err     error
}

func liveConfigAsync(t *testing.T, c *client.Client, ref resource.SessionRef, change runtime.ConfigChange) <-chan configCallResult {
	t.Helper()
	done := make(chan configCallResult, 1)
	go func() {
		var receipt runtime.ConfigReceipt
		err := c.SetSessionConfig(fixture.Context(t), ref, change, &receipt)
		done <- configCallResult{receipt, err}
	}()
	return done
}

func liveConfigResult(t *testing.T, done <-chan configCallResult) configCallResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-fixture.Context(t).Done():
		t.Fatal("configuration call did not settle")
		return configCallResult{}
	}
}

func TestLiveSessionConfigurationNativePublic(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			svc, c, url, peer, created := liveConfigHTTP(t, kind)
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			for _, id := range []agent.ConfigID{agent.ConfigModel, agent.ConfigEffort} {
				change := runtime.ConfigChange{ID: id, Value: " Native/Value " + string(id)}
				for repeat := range 2 {
					// The first model request traverses the real massctl process.
					var done <-chan configCallResult
					var cliDone chan error
					if id == agent.ConfigModel && repeat == 0 {
						cliDone = make(chan error, 1)
						go func() {
							raw, err := exec.CommandContext(fixture.Context(t), ctl, "--url", url, "-o", "json", "session", "set-config", "configured", "-n", "one", "--id", string(id), "--value", change.Value).CombinedOutput()
							if err == nil {
								var receipt runtime.ConfigReceipt
								err = json.Unmarshal(raw, &receipt)
								if err == nil && receipt.Change != change {
									err = fmt.Errorf("CLI receipt mismatch: %s", raw)
								}
							}
							cliDone <- err
						}()
					} else {
						done = liveConfigAsync(t, c, ref, change)
					}
					call := peer.Next(t)
					if kind == "codex" {
						require.Equal(t, "thread/settings/update", call.Method)
						require.Equal(t, peer.ID, call.Params["threadId"])
						field := string(id)
						require.Equal(t, change.Value, call.Params[field])
						require.Len(t, call.Params, 2)
					} else if id == agent.ConfigModel {
						require.Equal(t, "set_model", call.Method)
						require.Equal(t, change.Value, call.Params["model"])
					} else {
						require.Equal(t, "get_settings", call.Method)
						call.Respond(map[string]any{"applied": map[string]any{"ultracode": true}})
						call = peer.Next(t)
						require.Equal(t, "apply_flag_settings", call.Method)
						require.Equal(t, map[string]any{"effortLevel": change.Value, "ultracode": false}, call.Params["settings"])
					}
					call.Respond(map[string]any{})
					if cliDone != nil {
						require.NoError(t, <-cliDone)
					} else {
						result := liveConfigResult(t, done)
						require.NoError(t, result.err)
						require.Equal(t, change, result.receipt.Change)
						require.Equal(t, agent.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}, result.receipt.Acceptance)
					}
				}
			}
			// A native refusal is preserved and public diagnostics do not expose the peer's secret.
			change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "rejected/model"}
			done := liveConfigAsync(t, c, resource.SessionRef{Namespace: "one", Name: "configured"}, change)
			peer.Next(t).Reject()
			result := liveConfigResult(t, done)
			var problem *runtime.OperationError
			require.ErrorAs(t, result.err, &problem)
			require.Equal(t, "native_rejected", problem.Code)
			require.NotContains(t, problem.Message, "SECRET")
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, created.Spec, current.Spec)
			require.Equal(t, created.Metadata.Generation, current.Metadata.Generation)
			history, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			for _, event := range history.Events {
				require.NotEqual(t, "session.config_option_update", event.Type())
			}
			require.NoError(t, c.CloseSession(fixture.Context(t), ref, nil))
			var resumed resource.Session
			require.NoError(t, c.ResumeSession(fixture.Context(t), ref, &resumed))
			require.Equal(t, created.Spec, resumed.Spec)
			if kind == "claude" {
				for range 2 {
					select {
					case args := <-peer.Opened:
						require.Contains(t, args, "--model=initial/model")
						require.Contains(t, args, "--effort=initial/effort")
					case <-fixture.Context(t).Done():
						t.Fatal("missing process args")
					}
				}
			} else {
				trace := strings.Join(peer.Trace(), "\n")
				require.Contains(t, trace, `"model":"initial/model"`)
				require.Contains(t, trace, `"model_reasoning_effort":"initial/effort"`)
			}
			require.NoError(t, c.CloseSession(fixture.Context(t), ref, nil))
		})
	}
}

func TestLiveSessionConfigurationNativeLifecycle(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		for _, operation := range []string{"close", "stop"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				svc, c, _, peer, created := liveConfigHTTP(t, kind)
				ref := resource.SessionRef{SessionID: created.Status.SessionID}
				// The peer, rather than elapsed time, proves dispatch before lifecycle work.
				caller, cancel := context.WithCancel(fixture.Context(t))
				result := make(chan configCallResult, 1)
				change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "original/run"}
				go func() { r, err := svc.SetSessionConfig(caller, ref, change); result <- configCallResult{r, err} }()
				old := peer.Next(t)
				cancel()
				abandoned := liveConfigResult(t, result)
				var problem *runtime.OperationError
				require.ErrorAs(t, abandoned.err, &problem)
				require.Equal(t, "outcome_unknown", problem.Code)
				require.Equal(t, change, abandoned.receipt.Change)
				require.Nil(t, abandoned.receipt.Acceptance.Sent)
				lifecycle := make(chan error, 1)
				go func() {
					var err error
					if operation == "stop" {
						_, err = svc.StopRuntime(fixture.Context(t), "agent")
					} else {
						_, err = svc.CloseSession(fixture.Context(t), ref)
					}
					lifecycle <- err
				}()
				require.Eventually(t, func() bool {
					if operation == "stop" {
						r, err := svc.GetRuntime("agent")
						return err == nil && r.Status.State == "stopping"
					}
					r, err := svc.GetSession(ref)
					return err == nil && r.Status.State == "closing"
				}, time.Second, time.Millisecond)
				// Both new config and resume are rejected under the sealed original owner.
				_, err := svc.SetSessionConfig(fixture.Context(t), ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "must-not-send"})
				require.Error(t, err)
				select {
				case err := <-lifecycle:
					t.Fatalf("lifecycle released before original setter settled: %v", err)
				default:
				}
				old.Respond(map[string]any{})
				require.NoError(t, <-lifecycle)
				var resumed resource.Session
				require.NoError(t, c.ResumeSession(fixture.Context(t), ref, &resumed))
				require.Equal(t, created.Spec, resumed.Spec)
				require.Equal(t, created.Metadata.Generation, resumed.Metadata.Generation)
				// A delayed duplicate remains on its original native connection/request ID.
				// Claude's old process is gone; Codex keeps one shared provider connection.
				old.Respond(map[string]any{})
				fresh := runtime.ConfigChange{ID: agent.ConfigModel, Value: "new/run"}
				done := liveConfigAsync(t, c, ref, fresh)
				next := peer.Next(t)
				require.Equal(t, fresh.Value, next.Params["model"])
				next.Respond(map[string]any{})
				settled := liveConfigResult(t, done)
				require.NoError(t, settled.err)
				require.Equal(t, fresh, settled.receipt.Change)
				var current resource.Session
				require.NoError(t, c.GetSession(fixture.Context(t), ref, &current))
				require.Equal(t, created.Spec, current.Spec)
				require.Equal(t, created.Status.AppliedGeneration, current.Status.AppliedGeneration)
				require.NoError(t, c.CloseSession(fixture.Context(t), ref, nil))
			})
		}
	}
}

func TestLiveSessionConfigurationNativeConcurrent(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			_, c, _, peer, created := liveConfigHTTP(t, kind)
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			a := runtime.ConfigChange{ID: agent.ConfigModel, Value: "first/model"}
			b := runtime.ConfigChange{ID: agent.ConfigModel, Value: "second/model"}
			one := liveConfigAsync(t, c, ref, a)
			first := peer.Next(t)
			two := liveConfigAsync(t, c, ref, b)
			second := peer.Next(t)
			require.Equal(t, a.Value, first.Params["model"])
			require.Equal(t, b.Value, second.Params["model"])
			second.Respond(map[string]any{})
			r2 := liveConfigResult(t, two)
			require.NoError(t, r2.err)
			require.Equal(t, b, r2.receipt.Change)
			first.Reject()
			r1 := liveConfigResult(t, one)
			var public *runtime.OperationError
			require.ErrorAs(t, r1.err, &public)
			require.Equal(t, "native_rejected", public.Code)
			require.NoError(t, c.CloseSession(fixture.Context(t), ref, nil))
		})
	}
}

func TestLiveSessionConfigurationNativeUncertainAndPreflight(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind+"/dispatched_unknown", func(t *testing.T) {
			_, c, _, peer, created := liveConfigHTTP(t, kind, true)
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			done := liveConfigAsync(t, c, ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "unknown/model"})
			peer.Next(t).Disconnect()
			result := liveConfigResult(t, done)
			var problem *runtime.OperationError
			require.ErrorAs(t, result.err, &problem)
			require.Equal(t, "outcome_unknown", problem.Code)
			require.Equal(t, "set_config_outcome_unknown", problem.Reason)
			require.Zero(t, result.receipt)
		})
	}
	t.Run("claude/effort_preflight", func(t *testing.T) {
		svc, c, _, peer, created := liveConfigHTTP(t, "claude")
		ref := resource.SessionRef{SessionID: created.Status.SessionID}
		change := runtime.ConfigChange{ID: agent.ConfigEffort, Value: "effort"}
		done := make(chan configCallResult, 1)
		go func() {
			r, err := svc.SetSessionConfig(fixture.Context(t), ref, change)
			done <- configCallResult{r, err}
		}()
		call := peer.Next(t)
		require.Equal(t, "get_settings", call.Method)
		call.Reject()
		result := liveConfigResult(t, done)
		var problem *runtime.OperationError
		require.ErrorAs(t, result.err, &problem)
		require.Equal(t, "unsupported", problem.Code)
		require.Equal(t, change, result.receipt.Change)
		require.Equal(t, runtime.Bool(false), result.receipt.Acceptance.Sent)
		require.Nil(t, result.receipt.Acceptance.NativeAccepted)
		// A preflight rejection cannot silently dispatch apply_flag_settings.
		nextDone := liveConfigAsync(t, c, ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "still-open"})
		call = peer.Next(t)
		require.Equal(t, "set_model", call.Method)
		call.Respond(map[string]any{})
		require.NoError(t, liveConfigResult(t, nextDone).err)
		require.NoError(t, c.CloseSession(fixture.Context(t), ref, nil))
	})
}

func TestLiveSessionConfigurationNativeNotSentContext(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			_, c, _, peer, created := liveConfigHTTP(t, kind)
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			expired, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
			defer cancel()
			change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "must-not-write"}
			receipt, err := peer.Driver.(runtime.SessionConfigDriver).SetSessionConfig(expired, ref.SessionID, change)
			var problem *runtime.OperationError
			require.ErrorAs(t, err, &problem)
			require.Equal(t, change, receipt.Change)
			require.Equal(t, runtime.Bool(false), receipt.Acceptance.Sent)
			require.Nil(t, receipt.Acceptance.NativeAccepted)
			require.Nil(t, receipt.Acceptance.NativeRecorded)
			var sdkError *agent.Error
			require.ErrorAs(t, err, &sdkError)
			require.Equal(t, agent.ErrorUnavailable, sdkError.Code)
			require.Equal(t, "set_config_failed", sdkError.Reason)
			require.ErrorIs(t, sdkError.Cause, context.DeadlineExceeded)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, sdkError.Reason, problem.Reason)
			require.Equal(t, "deadline_exceeded", problem.Code)
			done := liveConfigAsync(t, c, ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "only-native-write"})
			call := peer.Next(t)
			require.Equal(t, "only-native-write", call.Params["model"])
			call.Respond(map[string]any{})
			require.NoError(t, liveConfigResult(t, done).err)
			require.NoError(t, c.CloseSession(fixture.Context(t), ref, nil))
		})
	}
}
