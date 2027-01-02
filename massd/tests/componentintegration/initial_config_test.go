package componentintegration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

var initialCases = []struct {
	name   string
	config *runtime.InitialSessionConfig
}{
	{"both", &runtime.InitialSessionConfig{Model: " Native Model ", Effort: " MAX "}},
	{"model", &runtime.InitialSessionConfig{Model: "native-model"}},
	{"effort", &runtime.InitialSessionConfig{Effort: "effort-only"}},
	{"omitted", nil},
	{"empty", &runtime.InitialSessionConfig{}},
}

// Invalid public requests must leave the same name available for the valid
// create/load that follows, and cannot consume the native scenario's frames.
func initialReject(t *testing.T, url, cwd string) {
	t.Helper()
	for _, action := range []string{"create", "load"} {
		for _, field := range []string{"model", "effort"} {
			for _, value := range []string{`null`, `42`, `true`, `"a\u0000b"`, `"\ud800"`} {
				config := `{"` + field + `":` + value + `}`
				method := "session/create"
				params := fmt.Sprintf(`{"input":{"metadata":{"namespace":"one","name":"configured"},"spec":{"runtimeRef":"agent","cwd":%q,"config":%s}}}`, cwd, config)
				if action == "import" {
					method = "session/load"
					params = fmt.Sprintf(`{"input":{"metadata":{"namespace":"one","name":"configured"},"runtimeRef":"agent","cwd":%q,"sessionId":"invalid-native","config":%s}}`, cwd, config)
				}
				response := fixture.CallRawRPC(t, fixture.RPCEndpoint(url), "", method, json.RawMessage(params))
				require.NotNil(t, response.Error)
				require.Equal(t, int64(-32602), response.Error.Code, string(response.Error.Data))
				require.Empty(t, response.Result)
			}
		}
	}
}

func initialCLI(t *testing.T, url, action, cwd, id string, config *runtime.InitialSessionConfig, out any) {
	t.Helper()
	args := []string{"--url", fixture.RPCEndpoint(url), "-o", "json", "session", action, "configured", "-n", "one", "--runtime", "agent", "--cwd", cwd}
	if action == "import" {
		args = append(args, "--session-id", id)
	}
	if config != nil {
		args = append(args, "--model", config.Model, "--effort", config.Effort)
	}
	raw, err := exec.CommandContext(fixture.Context(t), ctl, args...).CombinedOutput()
	require.NoError(t, err, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, out), "%s", raw)
}

// Every configured start/resume is matched against a full strict native frame.
// Authored temporary scenarios do not modify historical recordings.
func setRuntimeManualReview(t *testing.T, c *client.Client) {
	t.Helper()
	var r resource.Runtime
	require.NoError(t, c.GetRuntime(fixture.Context(t), "agent", &r))
	r.Spec.PermissionPreset = agent.PermissionPresetManualReview
	require.NoError(t, c.UpdateRuntime(fixture.Context(t), "agent", r.Spec, nil))
}

func TestInitialSessionConfigurationCodexCreateResume(t *testing.T) {
	for _, tc := range initialCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := fixture.ReadScenario(t, "codex-close-resume.json")
			var scenario map[string]any
			d := json.NewDecoder(bytes.NewReader(raw))
			d.UseNumber()
			require.NoError(t, d.Decode(&scenario))
			for _, value := range scenario["frames"].([]any) {
				frame := value.(map[string]any)
				wire := frame["wire"].(map[string]any)
				if frame["direction"] != "c2s" || (wire["method"] != "thread/start" && wire["method"] != "thread/resume") {
					continue
				}
				params := wire["params"].(map[string]any)
				if tc.config != nil && tc.config.Model != "" {
					params["model"] = tc.config.Model
				}
				if tc.config != nil && tc.config.Effort != "" {
					params["config"] = map[string]any{"model_reasoning_effort": tc.config.Effort}
				}
			}
			fixture.EnsureReadyObservation(scenario, "codex")
			path, cwd := fixture.WriteNativeScenario(t, scenario)
			path = fixture.ExpectCodexUserAttempts(t, path, fixture.CodexMissingInitialPage, nil)
			svc, dir := setup(t, nil)
			_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}})
			require.NoError(t, err)
			handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
			require.NoError(t, err)
			defer handler.Shutdown()
			server := httptest.NewServer(handler)
			defer server.Close()
			initialReject(t, server.URL, cwd)
			var created rpcwire.SessionV7
			initialCLI(t, server.URL, "create", cwd, "", tc.config, &created)
			require.Equal(t, tc.config, created.Spec.Config)
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			finishInput(t, svc, ref, "hello")
			c := fixture.NewRPCClient(t, server.URL, "")
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			// Inspect durable bytes and decode independently of Service's resource cache.
			files := 0
			require.NoError(t, filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() || !strings.HasSuffix(path, ".json") {
					return nil
				}
				b, e := os.ReadFile(path)
				if e != nil {
					return e
				}
				var saved resource.Session
				if json.Unmarshal(b, &saved) == nil && saved.Metadata.Name == "configured" && saved.Status.SessionID != "" {
					files++
					require.Equal(t, tc.config, saved.Spec.Config)
				}
				return nil
			}))
			require.Positive(t, files, "durable Session must be readable")
			setRuntimeManualReview(t, c)
			var resumed rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&resumed)(c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})))
			require.Equal(t, created.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
			require.Equal(t, created.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
			require.Equal(t, created.Spec, resumed.Spec)
			finishInput(t, svc, ref, "continue")
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		})
	}
}

func initialClaudeArgs(t *testing.T, evidence string, config *runtime.InitialSessionConfig, expected int, disableSubagents bool) {
	t.Helper()
	raw, err := os.ReadFile(evidence)
	require.NoError(t, err)
	count := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Event string   `json:"event"`
			Args  []string `json:"args"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.Event != "opened" {
			continue
		}
		require.Contains(t, row.Args, "--permission-mode=bypassPermissions")
		const deny = "--disallowedTools=Agent,Task,Workflow"
		if disableSubagents {
			require.Contains(t, row.Args, deny)
		} else {
			require.NotContains(t, row.Args, deny)
		}
		count++
		for flag, value := range map[string]string{"--model": config.SDKConfig().Model, "--effort": config.SDKConfig().Effort} {
			seen := false
			for _, arg := range row.Args {
				if strings.HasPrefix(arg, flag+"=") {
					require.Equal(t, flag+"="+value, arg)
					seen = true
				}
			}
			require.Equal(t, value != "", seen, "native argv %v", row.Args)
		}
	}
	require.Equal(t, expected, count)
}

func TestInitialSessionConfigurationClaudeCreateResume(t *testing.T) {
	for _, tc := range initialCases {
		t.Run(tc.name, func(t *testing.T) {
			var setup *ticket07Setup
			_, url, cwd, evidence := ticket07HTTP(t, "no-startup-idle", fixture.ClaudeLoadRows(), func(s *ticket07Setup) {
				setup = s
			})
			c := fixture.NewRPCClient(t, url, "")
			var current resource.Runtime
			require.NoError(t, c.GetRuntime(fixture.Context(t), "agent", &current))
			current.Spec.Tools = &runtime.ToolOptions{DisableSubagents: runtime.Bool(true)}
			require.NoError(t, c.UpdateRuntime(fixture.Context(t), "agent", current.Spec, nil))
			initialReject(t, url, cwd)
			var created rpcwire.SessionV7
			initialCLI(t, url, "create", cwd, "", tc.config, &created)
			require.Equal(t, tc.config, created.Spec.Config)
			// Supply the SDK preflight's native-format metadata for the assigned identity.
			raw, err := os.ReadFile(setup.path)
			require.NoError(t, err)
			id := created.Status.Agent.SessionID
			nativePath := filepath.Join(filepath.Dir(setup.path), id+".jsonl")
			require.NoError(t, os.WriteFile(nativePath, bytes.ReplaceAll(raw, []byte(fixture.ClaudeLoadID), []byte(id)), 0o600))
			ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			setRuntimeManualReview(t, c)
			var resumed rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&resumed)(c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})))
			require.Equal(t, created.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
			require.Equal(t, id, resumed.Status.Agent.SessionID)
			require.Equal(t, created.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
			require.Equal(t, created.Spec, resumed.Spec)
			ctx := fixture.Context(t)
			subscription, err := c.Subscribe(ctx, ref)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, subscription.Close()) })
			var receipt rpcwire.PromptReceipt
			require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(ctx, ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("continue")}}).WithID(), nil)))
			require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
			for sawReply, idle := false, false; !idle; {
				event, err := subscription.Next(ctx)
				require.NoError(t, err)
				require.Equal(t, created.Metadata.Namespace+"/"+created.Metadata.Name, event.SessionID)
				switch payload := event.Payload().(type) {
				case events.AgentMessage:
					metadata, _ := event.Meta["claude"].(map[string]any)
					if event.Replay == nil && metadata["origin"] != "recovery" {
						require.Equal(t, []events.ContentBlock{events.Text("same retained process")}, payload.Content)
						sawReply = true
					}
				case events.StateUpdate:
					idle = sawReply && payload.State == events.Idle
				}
			}
			initialClaudeArgs(t, evidence, tc.config, 2, true)
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		})
	}
}

func initialLoadComplete(t *testing.T, c *client.Client, loaded rpcwire.SessionV7, config *runtime.InitialSessionConfig) {
	t.Helper()
	ref := resource.SessionRef{NativeID: loaded.Status.Agent.SessionID}
	require.EqualValues(t, "offline", loaded.Status.State)
	require.Equal(t, config, loaded.Spec.Config)
	resumed, err := c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})
	require.NoError(t, err)
	require.Equal(t, loaded.Spec, resumed.Spec)
	require.Equal(t, loaded.Status.Agent, resumed.Status.Agent)
	receipt, err := c.SendPromptV7(fixture.Context(t), ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("continue retained native session")}}).WithID(), nil)
	require.NoError(t, err)
	require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
	require.Eventually(t, func() bool {
		history, err := c.HistoryV7(fixture.Context(t), ref, store.HistoryQuery{})
		if err != nil {
			return false
		}
		for _, event := range history.Events {
			if event.Meta["nativeImport"] == nil && event.Type() == "agent.message" {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
}

func TestInitialSessionConfigurationLoadNative(t *testing.T) {
	for _, tc := range initialCases {
		for _, kind := range []string{"codex", "claude"} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				var url, cwd, evidence, id string
				if kind == "claude" {
					_, url, cwd, evidence = ticket07HTTP(t, "", fixture.ClaudeLoadRows())
					id = fixture.ClaudeLoadID
				} else {
					evidence = filepath.Join(t.TempDir(), "native.jsonl")
					svc, work := ticket06Service(t, "", map[string]string{"LOAD_EVIDENCE": evidence})
					cwd = work
					id = "native-thread"
					h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
					require.NoError(t, err)
					t.Cleanup(h.Shutdown)
					server := httptest.NewServer(h)
					t.Cleanup(server.Close)
					url = server.URL
				}
				c := fixture.NewRPCClient(t, url, "")
				setRuntimeManualReview(t, c)
				initialReject(t, url, cwd)
				var imported rpcwire.SessionV7
				initialCLI(t, url, "import", cwd, id, tc.config, &imported)
				require.Equal(t, id, imported.Status.Agent.SessionID)
				initialLoadComplete(t, c, imported, tc.config)
				if kind == "claude" {
					initialClaudeArgs(t, evidence, tc.config, 1, false)
				} else {
					found := 0
					for _, call := range fixture.ReadNativeCalls(t, evidence) {
						if call.Method != "thread/resume" {
							continue
						}
						found++
						require.Equal(t, "never", call.Params["approvalPolicy"])
						require.Equal(t, "danger-full-access", call.Params["sandbox"])
						if tc.config != nil && tc.config.Model != "" {
							require.Equal(t, tc.config.Model, call.Params["model"])
						} else {
							require.NotContains(t, call.Params, "model")
						}
						if tc.config != nil && tc.config.Effort != "" {
							require.Equal(t, tc.config.Effort, call.Params["config"].(map[string]any)["model_reasoning_effort"])
						} else {
							require.NotContains(t, call.Params, "config")
						}
					}
					require.Equal(t, 1, found)
				}
				require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), resource.SessionRef{NativeID: imported.Status.Agent.SessionID}, nil)))
			})
		}
	}
}
