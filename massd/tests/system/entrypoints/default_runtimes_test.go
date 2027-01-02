package entrypoints_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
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
	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func defaultRuntimeDaemon(t *testing.T, backend, data string, env []string) (*client.Client, string, func()) {
	t.Helper()
	config := filepath.Join(t.TempDir(), "massd.yaml")
	require.NoError(t, os.WriteFile(config, []byte("listen: 127.0.0.1:0\nmetaStore:\n  backend: "+backend+"\n"), 0o600))
	c, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 45*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(c, app, "--config", config, "--data", data)
	cmd.Env = env
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	stop := func() {
		if cmd.ProcessState == nil {
			err := cmd.Process.Signal(syscall.SIGTERM)
			waitErr := cmd.Wait()
			require.NoError(t, err, stderr.String())
			require.NoError(t, waitErr, stderr.String())
		}
	}
	t.Cleanup(stop)
	var ready struct {
		URL string `json:"url"`
	}
	require.NoError(t, json.NewDecoder(stdout).Decode(&ready), stderr.String())
	return fixture.NewRPCClient(t, ready.URL, ""), ready.URL, stop
}

func TestDefaultRuntimeRegistration(t *testing.T) {
	peer := fixtureBinary(t, "ticket14-recovery-peer")
	for _, backend := range []string{"sqlite", "file"} {
		t.Run(backend, func(t *testing.T) {
			data := t.TempDir()
			home, path, fallback, native := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			env := []string{"HOME=" + home, "PATH=" + path + ":" + fallback, "PEER_KIND=codex", "PEER_DIR=" + native}
			c, url, stop := defaultRuntimeDaemon(t, backend, data, env)
			list := func() []resource.Runtime {
				t.Helper()
				out, err := exec.CommandContext(fixture.Context(t), ctl, "--url", url, "-o", "json", "runtime", "list").CombinedOutput()
				require.NoError(t, err, string(out))
				var runtimes resource.RuntimePage
				require.NoError(t, json.Unmarshal(out, &runtimes))
				return runtimes.Items
			}
			require.Empty(t, list())
			remote := runtime.Config{"connect": map[string]any{"url": "unix://" + filepath.Join(home, "never-dial.sock")}}
			var alias resource.Runtime
			require.NoError(t, c.CreateRuntime(fixture.Context(t), resource.Runtime{
				Metadata: resource.Metadata{Name: "external"},
				Spec:     resource.RuntimeSpec{Type: "codex", Config: remote},
			}, &alias))
			var local resource.Runtime
			require.NoError(t, c.CreateRuntime(fixture.Context(t), resource.Runtime{
				Metadata: resource.Metadata{Name: "local"},
				Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{
					"launch": map[string]any{"executable": filepath.Join(path, "codex")},
				}},
			}, &local))
			stop()

			codexLog := installVersionCLI(t, path, "codex", "codex-cli 99.0.0", peer)
			fallbackLog := installVersionCLI(t, fallback, "codex", "codex-cli 98.0.0", peer)
			var excludedLogs []string
			for _, command := range []string{"agy", "pi", "opencode"} {
				excludedLogs = append(excludedLogs, installVersionCLI(t, path, command, "unused", ""))
			}
			c, url, stop = defaultRuntimeDaemon(t, backend, data, env)
			var original resource.Runtime
			runtimes := list()
			require.Len(t, runtimes, 3)
			require.Contains(t, runtimes, alias)
			require.Contains(t, runtimes, local)
			require.NoError(t, c.GetRuntime(fixture.Context(t), "codex", &original))
			assertDiscoveredRuntime(t, original, "codex")
			require.NoFileExists(t, filepath.Join(native, "wire.jsonl"))
			assertProbeCount(t, codexLog, 1)
			require.NoFileExists(t, fallbackLog)

			out, err := exec.CommandContext(fixture.Context(t), ctl, "--url", url, "-o", "json", "runtime", "update", "codex", "--executable", peer, "--permission-preset", "manualReview").CombinedOutput()
			require.NoError(t, err, string(out))
			var edited resource.Runtime
			require.NoError(t, json.Unmarshal(out, &edited))
			require.Equal(t, original.Metadata.UID, edited.Metadata.UID)
			require.Equal(t, agent.PermissionPresetManualReview, edited.Spec.PermissionPreset)
			require.Equal(t, peer, edited.Spec.Config["launch"].(map[string]any)["executable"])
			require.NoError(t, c.StartRuntime(fixture.Context(t), "codex", &resource.Runtime{}))
			require.NoError(t, c.StopRuntime(fixture.Context(t), "codex", &resource.Runtime{}))
			require.NoError(t, c.GetRuntime(fixture.Context(t), "codex", &edited))

			stop()

			claudeLog := installVersionCLI(t, path, "claude", clipeer.VersionOutput, "")
			c, url, stop = defaultRuntimeDaemon(t, backend, data, env)
			require.Len(t, list(), 4)
			var got resource.Runtime
			require.NoError(t, c.GetRuntime(fixture.Context(t), "claude", &got))
			assertDiscoveredRuntime(t, got, "claude")
			got = resource.Runtime{}
			require.NoError(t, c.GetRuntime(fixture.Context(t), "codex", &got))
			require.Equal(t, edited, got)
			assertProbeCount(t, codexLog, 1)
			assertProbeCount(t, claudeLog, 1)
			require.NoError(t, c.DeleteRuntime(fixture.Context(t), "claude"))
			var replacement resource.Runtime
			require.NoError(t, c.CreateRuntime(fixture.Context(t), resource.Runtime{
				Metadata: resource.Metadata{Name: "claude"},
				Spec:     resource.RuntimeSpec{Type: "codex", Config: remote},
			}, &replacement))
			require.NoError(t, c.DeleteRuntime(fixture.Context(t), "codex"))
			stop()

			c, _, stop = defaultRuntimeDaemon(t, backend, data, env)
			got = resource.Runtime{}
			require.NoError(t, c.GetRuntime(fixture.Context(t), "claude", &got))
			require.Equal(t, replacement, got)
			got = resource.Runtime{}
			require.NoError(t, c.GetRuntime(fixture.Context(t), "codex", &got))
			require.NotEqual(t, edited.Metadata.UID, got.Metadata.UID)
			require.Equal(t, original.Spec, got.Spec)
			assertDiscoveredRuntime(t, got, "codex")
			assertProbeCount(t, codexLog, 2)
			assertProbeCount(t, claudeLog, 1)
			require.NoFileExists(t, fallbackLog)
			for _, log := range excludedLogs {
				require.NoFileExists(t, log)
			}

			require.NoError(t, os.Remove(filepath.Join(path, "codex")))
			require.NoError(t, os.Remove(filepath.Join(fallback, "codex")))
			require.ErrorContains(t, c.StartRuntime(fixture.Context(t), "codex", nil), "agent_executable_unavailable")
			stop()
			c, url, stop = defaultRuntimeDaemon(t, backend, data, env)
			require.Contains(t, list(), got)
			require.NoError(t, c.DeleteRuntime(fixture.Context(t), "codex"))
			stop()

			_, url, _ = defaultRuntimeDaemon(t, backend, data, env)
			require.ElementsMatch(t, []resource.Runtime{alias, local, replacement}, list())
		})
	}
}

func installVersionCLI(t *testing.T, path, command, version, peer string) string {
	t.Helper()
	log := filepath.Join(path, command+".probes")
	business := "exit 79"
	if peer != "" {
		business = fmt.Sprintf("printf x >> '%s'\nexec '%s' \"$@\"", filepath.Join(path, command+".business"), peer)
	}
	source := fmt.Sprintf("#!/bin/sh\nif [ \"$#\" = 1 ] && [ \"$1\" = --version ]; then\n  printf x >> '%s'\n  printf '%%s\\n' '%s'\n  exit\nfi\n%s\n", log, version, business)
	require.NoError(t, os.WriteFile(filepath.Join(path, command), []byte(source), 0o700))
	return log
}

func TestDefaultRuntimeImplicitLaunchRechecksPATH(t *testing.T) {
	peer := fixtureBinary(t, "ticket14-recovery-peer")
	first, next, path := t.TempDir(), t.TempDir(), t.TempDir()
	firstLog := installVersionCLI(t, first, "codex", "codex-cli 99.0.0", peer)
	nextLog := installVersionCLI(t, next, "codex", "codex-cli 99.0.1", peer)
	link := filepath.Join(path, "codex")
	require.NoError(t, os.Symlink(filepath.Join(first, "codex"), link))
	env := []string{"HOME=" + t.TempDir(), "PATH=" + path, "PEER_KIND=codex", "PEER_DIR=" + t.TempDir()}
	c, _, _ := defaultRuntimeDaemon(t, "sqlite", t.TempDir(), env)
	assertProbeCount(t, firstLog, 1)
	require.NoFileExists(t, nextLog)
	replacement := link + ".next"
	require.NoError(t, os.Symlink(filepath.Join(next, "codex"), replacement))
	require.NoError(t, os.Rename(replacement, link))
	ctx := fixture.Context(t)
	require.NoError(t, c.StartRuntime(ctx, "codex", nil))
	require.ErrorContains(t, c.DeleteRuntime(ctx, "codex"), "conflict")
	require.NoError(t, c.StopRuntime(ctx, "codex", nil))
	assertProbeCount(t, filepath.Join(next, "codex.business"), 1)
	require.NoFileExists(t, filepath.Join(first, "codex.business"))
	require.NoFileExists(t, nextLog)

	explicit := filepath.Join(first, "codex")
	require.NoError(t, os.Chmod(explicit, 0o777))
	require.NoError(t, c.UpdateRuntime(ctx, "codex", resource.RuntimeSpec{
		Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": explicit}},
	}, nil))
	require.NoError(t, c.StartRuntime(ctx, "codex", nil))
	require.NoError(t, c.StopRuntime(ctx, "codex", nil))
	assertProbeCount(t, filepath.Join(first, "codex.business"), 1)
	assertProbeCount(t, firstLog, 1)
	require.NoFileExists(t, nextLog)
}

func assertProbeCount(t *testing.T, path string, count int) {
	t.Helper()
	probes, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("x", count), string(probes))
}

func assertDiscoveredRuntime(t *testing.T, item resource.Runtime, name string) {
	t.Helper()
	require.Equal(t, name, item.Metadata.Name)
	require.NotEmpty(t, item.Metadata.UID)
	require.Equal(t, resource.RuntimeSpec{
		Type: name, Config: runtime.Config{}, PermissionPreset: agent.PermissionPresetFullAccess,
	}, item.Spec)
	require.Equal(t, "stopped", item.Status.State)
}

func TestDefaultRuntimeSessionPermissions(t *testing.T) {
	peer := fixtureBinary(t, "ticket14-recovery-peer")
	for _, backend := range []string{"sqlite", "file"} {
		for _, scenario := range []struct {
			kind       string
			name       string
			preset     agent.PermissionPreset
			sdkDefault bool
		}{
			{kind: "claude", name: "inherited"},
			{kind: "claude", name: "sdk-default", sdkDefault: true},
			{kind: "codex", name: "inherited"},
			{kind: "codex", name: "sdk-default", sdkDefault: true},
			{kind: "codex", name: "manualReview", preset: agent.PermissionPresetManualReview},
		} {
			t.Run(backend+"/"+scenario.kind+"/"+scenario.name, func(t *testing.T) {
				kind := scenario.kind
				work, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				native, home, path := t.TempDir(), t.TempDir(), t.TempDir()
				version := clipeer.VersionOutput
				if kind == "codex" {
					version = "codex-cli 99.0.0"
				}
				installVersionCLI(t, path, kind, version, peer)
				config, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				project := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(work, "-"))
				require.NoError(t, os.MkdirAll(project, 0o700))
				env := []string{"HOME=" + home, "PATH=" + path, "PEER_DIR=" + native, "PEER_KIND=" + kind, "WORK_DIR=" + work}
				if kind == "claude" {
					env = append(env, "CLAUDE_CONFIG_DIR="+config, "SAVED_TRANSCRIPT_DIR="+project, "PEER_CLAUDE_FULL_ACCESS=1")
				}
				data := t.TempDir()
				c, _, stop := defaultRuntimeDaemon(t, backend, data, env)
				if scenario.sdkDefault {
					var r resource.Runtime
					require.NoError(t, c.GetRuntime(fixture.Context(t), kind, &r))
					r.Spec.PermissionPreset = ""
					require.NoError(t, c.UpdateRuntime(fixture.Context(t), kind, r.Spec, &r))
				}
				wire := filepath.Join(native, "wire.jsonl")
				require.NoFileExists(t, wire)
				spec := resource.SessionSpec{RuntimeRef: kind, Cwd: work}
				expected := agent.PermissionPresetFullAccess
				if scenario.preset != "" {
					spec.Config = &runtime.InitialSessionConfig{PermissionPreset: scenario.preset}
					expected = scenario.preset
				}
				input := runtime.PromptInput{Content: []events.ContentBlock{events.Text("seed native history")}}
				created, receipt, err := fixture.CreateThenPrompt(fixture.Context(t), c, resource.Session{
					Metadata: resource.Metadata{Namespace: "default", Name: "original"}, Spec: spec,
				}, input)
				require.NoError(t, err)
				require.NotEmpty(t, receipt.PromptID)
				if scenario.sdkDefault {
					require.Nil(t, created.Spec.Config)
				} else {
					require.NotNil(t, created.Spec.Config)
					require.Equal(t, expected, created.Spec.Config.PermissionPreset)
				}
				ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
				require.Eventually(t, func() bool {
					var page store.HistoryPage
					var current rpcwire.SessionV7
					return fixture.SaveResult(&page)(c.HistoryV7(fixture.Context(t), ref, store.HistoryQuery{Types: []string{"agent.message"}})) == nil && len(page.Events) == 1 &&
						fixture.SaveResult(&current)(c.GetSessionV7(fixture.Context(t), ref)) == nil && current.Status.State == events.Idle
				}, 5*time.Second, 10*time.Millisecond)
				require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
				require.NoError(t, c.StopRuntime(fixture.Context(t), kind, &resource.Runtime{}))

				var r resource.Runtime
				require.NoError(t, c.GetRuntime(fixture.Context(t), kind, &r))
				r.Spec.PermissionPreset = agent.PermissionPresetAutoReview
				if kind == "claude" {
					r.Spec.Config["launch"] = map[string]any{"env": testpeer.RuntimeEnv(map[string]string{"CLAUDE_CONFIG_DIR": config})}
				}
				require.NoError(t, c.UpdateRuntime(fixture.Context(t), kind, r.Spec, &r))
				stop()

				c, _, _ = defaultRuntimeDaemon(t, backend, data, env)
				var persisted, resumed rpcwire.SessionV7
				require.NoError(t, fixture.SaveResult(&persisted)(c.GetSessionV7(fixture.Context(t), ref)))
				require.Equal(t, created.Spec.Config, persisted.Spec.Config)
				require.NoError(t, fixture.SaveResult(&resumed)(c.ResumeSessionV7(fixture.Context(t), ref, resource.SessionResumeV7{})))
				require.Equal(t, ref.NativeID, resumed.Status.Agent.SessionID)
				require.Equal(t, created.Spec.Config, resumed.Spec.Config)
				require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))

				var methods []string
				for _, call := range fixture.ReadNativeCalls(t, wire) {
					if kind == "claude" && call.Method == "full_access" {
						require.Equal(t, created.Status.Agent.SessionID, call.Params["sessionId"])
						methods = append(methods, "full_access")
					}
					if kind == "codex" && (call.Method == "thread/start" || call.Method == "thread/resume") {
						methods = append(methods, call.Method)
						if expected == agent.PermissionPresetFullAccess {
							require.Equal(t, "never", call.Params["approvalPolicy"])
							require.Equal(t, "danger-full-access", call.Params["sandbox"])
						} else {
							require.Equal(t, "on-request", call.Params["approvalPolicy"])
							require.Equal(t, "user", call.Params["approvalsReviewer"])
							require.Equal(t, "workspace-write", call.Params["sandbox"])
						}
					}
				}
				if kind == "claude" {
					require.Equal(t, []string{"full_access", "full_access"}, methods)
				} else {
					require.Equal(t, []string{"thread/start", "thread/resume"}, methods)
				}
			})
		}
	}
}
