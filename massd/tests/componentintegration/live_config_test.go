package componentintegration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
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

type configNativeFactory struct {
	runtime.CoreFactory
	peer *fixture.ConfigNativePeer
}

func (f configNativeFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	d, err := f.CoreFactory.New(name, config)
	return configCore{d, f.peer}, err
}

type configCore struct {
	runtime.Core
	peer *fixture.ConfigNativePeer
}

func (core configCore) NewSession(address runtime.Address) runtime.Session {
	session := core.Core.NewSession(address)
	core.peer.Session = session
	return session
}

func liveConfigHTTP(t *testing.T, kind string, allowShutdownError ...bool) (*service.Service, *client.Client, string, *fixture.ConfigNativePeer, rpcwire.SessionV7) {
	t.Helper()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), kind)
	cwd := peer.CWD
	configDir := t.TempDir()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	var factory runtime.CoreFactory = codex.Factory{}
	if kind == "claude" {
		factory = claude.Factory{}
	}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{kind: configNativeFactory{CoreFactory: factory, peer: peer}}),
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
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": peer.Executable, "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": configDir})}}}})
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(h.Shutdown)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	c := fixture.NewRPCClient(t, server.URL, "")
	var created rpcwire.SessionV7
	request := resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "configured", Annotations: map[string]string{resource.SessionTitleAnnotation: "initial title"}},
		Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{
			Cwd: cwd, Config: &runtime.InitialSessionConfig{Model: "initial/model", Effort: "initial/effort", PermissionPreset: agent.PermissionPreset("fullAccess")},
		}},
	}
	createDone := make(chan error, 1)
	go func() { createDone <- fixture.SaveResult(&created)(c.CreateSessionV7(fixture.Context(t), request)) }()
	call := liveTitleCall(t, peer, "initial title")
	saved, err := svc.GetSession(resource.SessionRef{Namespace: "one", Name: "configured"})
	require.NoError(t, err)
	require.Equal(t, peer.ID, saved.Status.NativeID)
	require.Equal(t, "initial title", saved.Metadata.Annotations[resource.SessionTitleAnnotation])
	ackLiveTitle(peer, call)
	require.NoError(t, <-createDone)
	require.Equal(t, "initial title", created.Metadata.Annotations[resource.SessionTitleAnnotation])
	if kind == "claude" {
		key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
		dir := filepath.Join(configDir, "projects", key)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		row := map[string]any{"type": "user", "uuid": "saved", "parentUuid": nil, "sessionId": created.Status.Agent.SessionID, "cwd": cwd, "message": map[string]any{"role": "user", "content": "retained"}}
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, created.Status.Agent.SessionID+".jsonl"), append(raw, '\n'), 0o600))
	}
	return svc, c, fixture.RPCEndpoint(server.URL), peer, created
}

func liveTitleCall(t *testing.T, peer *fixture.ConfigNativePeer, title string) fixture.ConfigNativeCall {
	t.Helper()
	call := peer.Next(t)
	if peer.Kind == "claude" {
		require.Equal(t, "rename_session", call.Method)
		require.Equal(t, map[string]any{"subtype": "rename_session", "session_id": peer.ID, "title": title, "source": "host"}, call.Params)
	} else {
		require.Equal(t, "thread/name/set", call.Method)
		require.Equal(t, map[string]any{"threadId": peer.ID, "name": title}, call.Params)
	}
	return call
}

func ackLiveTitle(peer *fixture.ConfigNativePeer, call fixture.ConfigNativeCall) {
	if peer.Kind == "claude" {
		call.Respond(nil)
	} else {
		call.Respond(map[string]any{})
	}
}

type configCallResult struct {
	updated resource.ConfigUpdated
	err     error
}

type publicConfigCallResult struct {
	updated rpcwire.ConfigUpdatedV7
	err     error
}

func liveConfigAsync(t *testing.T, c *client.Client, ref resource.SessionRef, change runtime.ConfigChange) <-chan publicConfigCallResult {
	t.Helper()
	done := make(chan publicConfigCallResult, 1)
	go func() {
		var updated rpcwire.ConfigUpdatedV7
		err := c.SetSessionConfigV7(fixture.Context(t), fixture.RefV7(ref), change, &updated)
		if failure, ok := errors.AsType[*client.ReceiptError](err); ok {
			updated.Receipt = *failure.Receipt.(*rpcwire.ConfigReceipt)
		}
		done <- publicConfigCallResult{updated, err}
	}()
	return done
}

func liveConfigResult[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-fixture.Context(t).Done():
		t.Fatal("configuration call did not settle")
		return *new(T)
	}
}

func TestLiveSessionConfigurationNativePublic(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			svc, c, url, peer, created := liveConfigHTTP(t, kind)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			expected := created.Spec
			expectedConfig := *expected.Config
			expected.Config = &expectedConfig
			generation := created.Metadata.Generation
			for _, id := range []agent.ConfigID{agent.ConfigModel, agent.ConfigEffort} {
				change := runtime.ConfigChange{ID: id, Value: " Native/Value " + string(id)}
				for repeat := range 2 {
					// The first model request traverses the real massctl process.
					var done <-chan publicConfigCallResult
					if id == agent.ConfigModel && repeat == 0 {
						cliDone := make(chan publicConfigCallResult, 1)
						done = cliDone
						go func() {
							raw, err := exec.CommandContext(fixture.Context(t), ctl, "--url", url, "-o", "json", "session", "set-config", "configured", "-n", "one", "--id", string(id), "--value", change.Value).CombinedOutput()
							var updated rpcwire.ConfigUpdatedV7
							if err == nil {
								err = json.Unmarshal(raw, &updated)
							}
							cliDone <- publicConfigCallResult{updated, err}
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
					before, err := svc.GetSession(ref)
					require.NoError(t, err)
					require.Equal(t, expected, rpcwire.NewSessionV7(before).Spec)
					require.Equal(t, generation, before.Metadata.Generation)
					call.Respond(map[string]any{})
					result := liveConfigResult(t, done)
					require.NoError(t, result.err)
					require.Equal(t, change, result.updated.Receipt.Change)
					require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}, result.updated.Receipt.Evidence)
					if repeat == 0 {
						generation++
						if id == agent.ConfigModel {
							expectedConfig.Model = change.Value
						} else {
							expectedConfig.Effort = change.Value
						}
						require.Equal(t, runtime.ConfigPersistenceCommitted, result.updated.Receipt.Persistence)
					} else {
						require.Equal(t, runtime.ConfigPersistenceUnchanged, result.updated.Receipt.Persistence)
					}
					require.Equal(t, expected, result.updated.Session.Spec)
					require.Equal(t, generation, result.updated.Session.Metadata.Generation)
					require.Equal(t, created.Status.AppliedGeneration, result.updated.Session.Status.AppliedGeneration)
				}
			}
			title := runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "  中文  标题  "}
			titleDone := liveConfigAsync(t, c, ref, title)
			call := liveTitleCall(t, peer, title.Value)
			before, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, "initial title", before.Metadata.Annotations[resource.SessionTitleAnnotation])
			ackLiveTitle(peer, call)
			titleResult := liveConfigResult(t, titleDone)
			require.NoError(t, titleResult.err)
			require.Equal(t, expected, titleResult.updated.Session.Spec)
			require.Equal(t, generation, titleResult.updated.Session.Metadata.Generation)
			require.Equal(t, created.Metadata.CreatedAt, titleResult.updated.Session.Metadata.CreatedAt)
			require.Equal(t, created.Status.Agent.SessionID, titleResult.updated.Session.Status.Agent.SessionID)
			require.Equal(t, title.Value, titleResult.updated.Session.Metadata.Annotations[resource.SessionTitleAnnotation])
			require.Equal(t, runtime.ConfigPersistenceCommitted, titleResult.updated.Receipt.Persistence)
			require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}, titleResult.updated.Receipt.Evidence)
			unaccepted := runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "unaccepted title"}
			for _, unsupported := range []bool{true, false} {
				done := liveConfigAsync(t, c, ref, unaccepted)
				call := liveTitleCall(t, peer, unaccepted.Value)
				switch {
				case kind == "codex" && unsupported:
					call.RejectCode(-32601)
				case kind == "claude" && unsupported:
					call.RejectMessage("Unsupported control request subtype: rename_session")
				default:
					call.Reject()
				}
				result := liveConfigResult(t, done)
				require.Equal(t, unaccepted, result.updated.Receipt.Change)
				require.Equal(t, rpcwire.EvidenceYes, result.updated.Receipt.Evidence.Sent)
				require.Equal(t, runtime.ConfigPersistenceNotAttempted, result.updated.Receipt.Persistence)
				if unsupported {
					require.NoError(t, result.err)
					require.Equal(t, "unsupported", result.updated.Receipt.Skipped)
					require.Equal(t, rpcwire.EvidenceUnknown, result.updated.Receipt.Evidence.Accepted)
				} else {
					var problem *runtime.OperationError
					require.ErrorAs(t, result.err, &problem)
					require.Equal(t, "native_rejected", problem.Code)
					require.NotContains(t, problem.Message, "SECRET")
					require.Equal(t, rpcwire.EvidenceNo, result.updated.Receipt.Evidence.Accepted)
				}
				var saved rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&saved)(c.GetSessionV7(fixture.Context(t), ref)))
				require.Equal(t, title.Value, saved.Metadata.Annotations[resource.SessionTitleAnnotation])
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
			require.Equal(t, expected, rpcwire.NewSessionV7(current).Spec)
			require.Equal(t, generation, current.Metadata.Generation)
			history, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			for _, event := range history.Events {
				require.NotEqual(t, "session.config_option_update", event.Type())
			}
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			var resumed rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&resumed)(c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})))
			require.Equal(t, expected, resumed.Spec)
			require.Equal(t, created.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
			require.Equal(t, created.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
			require.Equal(t, title.Value, resumed.Metadata.Annotations[resource.SessionTitleAnnotation])
			if kind == "claude" {
				afterResume := runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "after resume"}
				done := liveConfigAsync(t, c, ref, afterResume)
				liveTitleCall(t, peer, afterResume.Value).Respond(nil)
				require.NoError(t, liveConfigResult(t, done).err)
				var saved rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&saved)(c.GetSessionV7(fixture.Context(t), ref)))
				require.Equal(t, afterResume.Value, saved.Metadata.Annotations[resource.SessionTitleAnnotation])
				require.Equal(t, resumed.Metadata.Generation, saved.Metadata.Generation)
				require.Equal(t, resumed.Status.AppliedGeneration, saved.Status.AppliedGeneration)
				for _, config := range []*runtime.InitialSessionConfig{created.Spec.Config, &expectedConfig} {
					select {
					case args := <-peer.Opened:
						require.Contains(t, args, "--model="+config.Model)
						require.Contains(t, args, "--effort="+config.Effort)
					case <-fixture.Context(t).Done():
						t.Fatal("missing process args")
					}
				}
			} else {
				var resumeParams map[string]any
				for _, line := range peer.Trace() {
					var request struct {
						Method string
						Params map[string]any
					}
					require.NoError(t, json.Unmarshal([]byte(line), &request))
					if request.Method == "thread/resume" {
						resumeParams = request.Params
					}
				}
				require.Equal(t, peer.ID, resumeParams["threadId"])
				require.Equal(t, expectedConfig.Model, resumeParams["model"])
				require.Equal(t, expectedConfig.Effort, resumeParams["config"].(map[string]any)["model_reasoning_effort"])
			}
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		})
	}
}

func TestLiveSessionConfigurationNativeLifecycle(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		for _, operation := range []string{"close", "stop"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				svc, c, _, peer, created := liveConfigHTTP(t, kind)
				ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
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
				require.Equal(t, change, abandoned.updated.Receipt.Change)
				require.Nil(t, abandoned.updated.Receipt.Acceptance.Sent)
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
				var resumed rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&resumed)(c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})))
				require.Equal(t, change.Value, resumed.Spec.Config.Model)
				require.Equal(t, created.Metadata.Generation+1, resumed.Metadata.Generation)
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
				require.Equal(t, fresh, settled.updated.Receipt.Change)
				var current rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&current)(c.GetSessionV7(fixture.Context(t), ref)))
				require.Equal(t, fresh.Value, current.Spec.Config.Model)
				require.Equal(t, resumed.Status.AppliedGeneration, current.Status.AppliedGeneration)
				require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			})
		}
	}
}

func TestLiveSessionConfigurationNativeConcurrent(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			_, c, _, peer, created := liveConfigHTTP(t, kind)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			a := runtime.ConfigChange{ID: agent.ConfigModel, Value: "first/model"}
			b := runtime.ConfigChange{ID: agent.ConfigModel, Value: "second/model"}
			one := liveConfigAsync(t, c, ref, a)
			first := peer.Next(t)
			two := liveConfigAsync(t, c, ref, b)
			require.Equal(t, a.Value, first.Params["model"])
			select {
			case call := <-peer.Calls:
				t.Fatalf("second setter dispatched before the first settled: %s", call.Method)
			case <-time.After(100 * time.Millisecond):
			}
			first.Reject()
			r1 := liveConfigResult(t, one)
			var public *runtime.OperationError
			require.ErrorAs(t, r1.err, &public)
			require.Equal(t, "native_rejected", public.Code)
			second := peer.Next(t)
			require.Equal(t, b.Value, second.Params["model"])
			second.Respond(map[string]any{})
			r2 := liveConfigResult(t, two)
			require.NoError(t, r2.err)
			require.Equal(t, b, r2.updated.Receipt.Change)
			require.Equal(t, b.Value, r2.updated.Session.Spec.Config.Model)
			require.Equal(t, created.Metadata.Generation+1, r2.updated.Session.Metadata.Generation)
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		})
	}
}

func TestLiveSessionConfigurationNativeUncertainAndPreflight(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind+"/dispatched_unknown", func(t *testing.T) {
			_, c, _, peer, created := liveConfigHTTP(t, kind, true)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "unknown/model"}
			done := liveConfigAsync(t, c, ref, change)
			call := peer.Next(t)
			if kind == "codex" {
				require.Equal(t, "thread/settings/update", call.Method)
				call.AwaitWriteBarrier(t)
			}
			call.Disconnect()
			result := liveConfigResult(t, done)
			var problem *runtime.OperationError
			require.ErrorAs(t, result.err, &problem)
			require.Equal(t, "outcome_unknown", problem.Code)
			require.Equal(t, "set_config_outcome_unknown", problem.Reason)
			require.Equal(t, change, result.updated.Receipt.Change)
			require.Equal(t, rpcwire.EvidenceYes, result.updated.Receipt.Evidence.Sent)
			require.Equal(t, rpcwire.EvidenceUnknown, result.updated.Receipt.Evidence.Accepted)
			require.Equal(t, runtime.ConfigPersistenceNotAttempted, result.updated.Receipt.Persistence)
			var saved rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&saved)(c.GetSessionV7(fixture.Context(t), ref)))
			require.Equal(t, created.Spec, saved.Spec)
		})
	}
	t.Run("claude/effort_preflight", func(t *testing.T) {
		svc, c, _, peer, created := liveConfigHTTP(t, "claude")
		ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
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
		require.Equal(t, change, result.updated.Receipt.Change)
		require.Equal(t, runtime.Bool(false), result.updated.Receipt.Acceptance.Sent)
		require.Nil(t, result.updated.Receipt.Acceptance.NativeAccepted)
		// A preflight rejection cannot silently dispatch apply_flag_settings.
		nextDone := liveConfigAsync(t, c, ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "still-open"})
		call = peer.Next(t)
		require.Equal(t, "set_model", call.Method)
		call.Respond(map[string]any{})
		require.NoError(t, liveConfigResult(t, nextDone).err)
		require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
	})
}

func TestLiveSessionConfigurationNativeTitleDisconnect(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			_, rpcClient, _, peer, created := liveConfigHTTP(t, kind, true)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			change := runtime.ConfigChange{ID: runtime.ConfigTitle, Value: "disconnected title"}
			done := liveConfigAsync(t, rpcClient, ref, change)
			call := liveTitleCall(t, peer, change.Value)
			if kind == "codex" {
				call.AwaitWriteBarrier(t)
			}
			call.Disconnect()
			result := liveConfigResult(t, done)
			var problem *runtime.OperationError
			require.ErrorAs(t, result.err, &problem)
			require.Equal(t, "outcome_unknown", problem.Code)
			require.Equal(t, change, result.updated.Receipt.Change)
			require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}, result.updated.Receipt.Evidence)
			require.Equal(t, runtime.ConfigPersistenceNotAttempted, result.updated.Receipt.Persistence)
			var saved rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&saved)(rpcClient.GetSessionV7(fixture.Context(t), ref)))
			require.Equal(t, created.Metadata.Annotations, saved.Metadata.Annotations)
			require.Equal(t, created.Metadata.Generation, saved.Metadata.Generation)
		})
	}
}

func TestLiveSessionConfigurationNativeNotSentContext(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			_, c, _, peer, created := liveConfigHTTP(t, kind)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			expired, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
			defer cancel()
			change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "must-not-write"}
			receipt, err := peer.Session.SetConfig(expired, change)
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
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		})
	}
}
