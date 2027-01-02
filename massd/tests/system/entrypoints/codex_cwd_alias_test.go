package entrypoints_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestFirstLocalHandoffKeepsSourceDirectory(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			binary := fixtureBinary(t, "live-config-peer")
			source := fixture.NewConfigNativePeer(t, binary, "codex")
			target := fixture.NewConfigNativePeerWithID(t, binary, kind, source.CWD, "target-thread")
			alias := filepath.Join(t.TempDir(), "workspace")
			alternate := filepath.Join(t.TempDir(), "same-directory")
			require.NoError(t, os.Symlink(source.CWD, alias))
			require.NoError(t, os.Symlink(source.CWD, alternate))
			pointAlias := func(dir string) {
				require.NoError(t, os.Remove(alias))
				require.NoError(t, os.Symlink(dir, alias))
			}
			daemon := ticket08Daemon(t)
			rpc := fixture.NewRPCClient(t, daemon.url, "")
			ctx := fixture.Context(t)
			registerHandoffPeer(t, rpc, "source", source)
			registerHandoffPeer(t, rpc, "target", target)
			var created rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&created)(rpc.CreateSessionV7(ctx, resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "handoff-workspace"},
				Spec:     resource.SessionSpec{RuntimeRef: "source", SessionSpec: runtime.SessionSpec{Cwd: alias}},
			})))
			ref := resource.SessionRef{Namespace: created.Metadata.Namespace, Name: created.Metadata.Name}
			require.Equal(t, source.CWD, codexCwdCalls(t, source, "thread/start")[0]["cwd"])
			seed := func(inputID, answer string) {
				sent := make(chan error, 1)
				go func() {
					sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, runtime.PromptInput{InputID: inputID, Content: []events.ContentBlock{events.Text("Work in the original project")}}, nil))
				}()
				prompt := source.Next(t)
				require.Equal(t, "turn/start", prompt.Method)
				require.Equal(t, source.ID, prompt.Params["threadId"])
				prompt.Respond(map[string]any{"turn": map[string]any{"id": "handoff-active", "status": "inProgress", "items": []any{}}})
				require.NoError(t, <-sent)
				handoffCodexMessage(prompt, source.ID, inputID, answer)
				prompt.Notify("turn/completed", map[string]any{
					"threadId": source.ID, "turn": map[string]any{"id": "handoff-active", "status": "completed", "items": []any{}},
				})
				prompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})
				waitHandoffHistoryContext(ctx, t, rpc, ref, answer)
				require.Eventually(t, func() bool {
					var current rpcwire.SessionV7
					return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
				}, 3*time.Second, 10*time.Millisecond)
			}
			const historyMarker = "Original workspace: first step finished"
			seed("workspace-seed", historyMarker)
			if kind == "claude" {
				require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
				require.True(t, daemon.daemon.stop(t, ""))
				require.True(t, daemon.daemon.checkReleased(t))
				daemon.startDaemon("")
				rpc = fixture.NewRPCClient(t, daemon.url, "")
			}
			var before rpcwire.SessionV7
			var originalHistory store.HistoryPage
			require.NoError(t, fixture.SaveResult(&before)(rpc.GetSessionV7(ctx, ref)))
			require.NoError(t, fixture.SaveResult(&originalHistory)(rpc.HistoryV7(ctx, ref, store.HistoryQuery{})))
			sourceTrace := source.Trace()
			pointAlias(t.TempDir())
			result, diagnostic, err := startHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "target")()
			require.Error(t, err, "handoff opened a different working directory: %#v", result.Spec)
			require.Contains(t, diagnostic, "local_workspace_mismatch")
			require.Empty(t, result.Status.Agent.SessionID)
			require.Equal(t, sourceTrace, source.Trace())
			require.Empty(t, codexCwdCalls(t, target, "thread/start"))
			require.Empty(t, codexCwdCalls(t, target, "turn/start"))
			require.NotContains(t, strings.Join(target.Trace(), "\n"), "--await-claim")
			require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)
			var after rpcwire.SessionV7
			var retainedHistory store.HistoryPage
			require.NoError(t, fixture.SaveResult(&after)(rpc.GetSessionV7(ctx, ref)))
			require.Equal(t, before, after)
			require.NoError(t, fixture.SaveResult(&retainedHistory)(rpc.HistoryV7(ctx, ref, store.HistoryQuery{})))
			require.Equal(t, originalHistory, retainedHistory)
			if kind == "codex" {
				seed("workspace-source-usable", "Original route is still usable")
			}

			pointAlias(alternate)
			result = runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "target")
			finish := startPromptCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--text", "Continue", "--input-id", "workspace-check")
			prompt := target.Next(t)
			if kind == "codex" {
				require.Equal(t, "turn/start", prompt.Method)
				require.Equal(t, source.CWD, codexCwdCalls(t, target, "thread/start")[0]["cwd"])
				text := prompt.Params["input"].([]any)[0].(map[string]any)["text"].(string)
				require.Contains(t, text, historyMarker)
				require.Contains(t, text, "Continue")
				prompt.Respond(map[string]any{"turn": map[string]any{"id": "handoff-active", "status": "inProgress", "items": []any{}}})
			} else {
				require.Equal(t, "user", prompt.Method)
				require.Contains(t, strings.Join(target.Trace(), "\n"), `"cwd":"`+source.CWD+`"`)
				text := prompt.Params["message"].(map[string]any)["content"].(string)
				require.Contains(t, text, historyMarker)
				require.Contains(t, text, "Continue")
			}
			receipt, diagnostic, err := finish()
			require.NoError(t, err, "%s", diagnostic)
			require.Equal(t, "workspace-check", receipt.PromptID)
			require.Equal(t, ref.Name, result.Metadata.Name)
			require.Equal(t, "target", result.Spec.RuntimeRef.Name)
			require.Equal(t, alias, result.Spec.Cwd)
		})
	}
}

func TestLocalHandoffFromVerifiedHistoryLoad(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			daemon, ref, _ := ticket08Loaded(t, kind, "")
			rpc := fixture.NewRPCClient(t, daemon.url, "")
			var loaded rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&loaded)(rpc.GetSessionV7(fixture.Context(t), ref)))
			target := fixture.NewConfigNativePeerWithID(t, fixtureBinary(t, "live-config-peer"), "codex", loaded.Spec.Cwd, "load-handoff-target")
			registerHandoffPeer(t, rpc, "target", target)
			result := runHandoffCLI(t, daemon.url, loaded.Metadata.Name, "-n", loaded.Metadata.Namespace, "--to", "target")
			require.Equal(t, loaded.Metadata.CreatedAt, result.Metadata.CreatedAt)
			require.Equal(t, target.ID, result.Status.Agent.SessionID)
			require.Equal(t, loaded.Spec.Cwd, result.Spec.Cwd)
			require.Equal(t, target.CWD, codexCwdCalls(t, target, "thread/start")[0]["cwd"])
		})
	}
}

func TestCodexCwdAliasLifecycle(t *testing.T) {
	binary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, binary, "codex")
	source.EchoResumeCWD.Store(true)
	source.FreshThreads.Store(true)
	target := fixture.NewConfigNativePeerWithID(t, binary, "codex", source.CWD, "target-thread")
	target.EchoResumeCWD.Store(true)
	other := t.TempDir()
	alias := filepath.Join(t.TempDir(), "workspace")
	require.NoError(t, os.Symlink(source.CWD, alias))
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "")
	ctx := fixture.Context(t)
	registerHandoffPeer(t, rpc, "source", source)
	registerHandoffPeer(t, rpc, "target", target)

	create := func(name, cwd string) resource.SessionRef {
		var created rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&created)(rpc.CreateSessionV7(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: "source", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
		})))
		require.Equal(t, cwd, created.Spec.Cwd)
		require.Equal(t, source.ID, created.Status.Agent.SessionID)
		require.Equal(t, name, created.Metadata.Name)
		return resource.SessionRef{Namespace: created.Metadata.Namespace, Name: created.Metadata.Name}
	}
	closeSession := func(ref resource.SessionRef) {
		var closed rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&closed)(rpc.CloseSessionV7(ctx, ref, nil)))
		require.Equal(t, events.SessionState("offline"), closed.Status.State)
	}
	resumeCommand := func(ref resource.SessionRef, flags ...string) *exec.Cmd {
		return exec.CommandContext(ctx, ctl, append([]string{"--url", daemon.url, "-o", "json", "session", "resume", ref.Name, "-n", ref.Namespace}, flags...)...)
	}
	assertIdentity := func(result rpcwire.SessionV7, ref resource.SessionRef, runtimeRef, nativeID string) {
		require.Equal(t, ref.Name, result.Metadata.Name)
		require.Equal(t, nativeID, result.Status.Agent.SessionID)
		require.Equal(t, runtimeRef, result.Spec.RuntimeRef.Name)
		require.Equal(t, alias, result.Spec.Cwd)
	}
	ref := create("aliased", alias)
	closeSession(ref)
	require.NoError(t, rpc.StopRuntime(ctx, "source", nil))

	raw, err := resumeCommand(ref).CombinedOutput()
	require.NoError(t, err, "%s", raw)
	var resumed rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(raw, &resumed))
	assertIdentity(resumed, ref, "source", source.ID)
	require.Empty(t, codexCwdCalls(t, source, "turn/start"))
	closeSession(ref)

	command := resumeCommand(ref, "--text", "continue in this directory", "--input-id", "cwd-prompt")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	require.NoError(t, command.Start())
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	prompt := source.Next(t)
	require.Equal(t, "turn/start", prompt.Method)
	require.Equal(t, source.ID, prompt.Params["threadId"])
	prompt.Respond(map[string]any{"turn": map[string]any{"id": "handoff-active", "status": "inProgress", "items": []any{}}})
	require.NoError(t, <-done, stderr.String())
	handoffCodexMessage(prompt, source.ID, "cwd-answer", "continued")
	prompt.Notify("turn/completed", map[string]any{
		"threadId": source.ID, "turn": map[string]any{"id": "handoff-active", "status": "completed", "items": []any{}},
	})
	prompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})
	var withPrompt rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &withPrompt))
	assertIdentity(withPrompt, ref, "source", source.ID)
	require.Contains(t, stderr.String(), `"promptId":"cwd-prompt"`)
	require.Contains(t, stderr.String(), `"accepted":"yes"`)
	waitHandoffHistory(t, rpc, ref, "continued")
	require.Len(t, codexCwdCalls(t, source, "turn/start"), 1)

	switched := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "target")
	assertIdentity(switched.SessionV7, ref, "target", target.ID)
	require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
	pointAlias := func(cwd string) {
		require.NoError(t, os.Remove(alias))
		require.NoError(t, os.Symlink(cwd, alias))
	}
	pointAlias(other)
	before := codexCwdCalls(t, source, "thread/resume")
	_, diagnostic, err := startHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "source")()
	require.Error(t, err, "%s", diagnostic)
	require.Contains(t, diagnostic, "local_workspace_mismatch")
	var current rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, switched.Spec, current.Spec)
	require.Equal(t, switched.Status.Agent.SessionID, current.Status.Agent.SessionID)
	require.Equal(t, switched.Metadata.Generation, current.Metadata.Generation)
	require.Equal(t, before, codexCwdCalls(t, source, "thread/resume"))
	require.Len(t, codexCwdCalls(t, source, "turn/start"), 1)

	pointAlias(source.CWD)
	returned := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "source")
	require.NotEqual(t, source.ID, returned.Status.Agent.SessionID)
	assertIdentity(returned.SessionV7, ref, "source", returned.Status.Agent.SessionID)
	require.Len(t, codexCwdCalls(t, source, "thread/start"), 2)
	require.Equal(t, source.CWD, codexCwdCalls(t, source, "thread/start")[0]["cwd"])
	targetStarts := codexCwdCalls(t, target, "thread/start")
	require.Len(t, targetStarts, 1)
	require.Equal(t, source.CWD, targetStarts[0]["cwd"])
	calls := codexCwdCalls(t, source, "thread/resume")
	require.Len(t, calls, 2)
	for _, params := range calls {
		require.Equal(t, source.CWD, params["cwd"])
		require.Equal(t, source.ID, params["threadId"])
	}

	closeSession(ref)
	pointAlias(other)
	raw, err = resumeCommand(ref, "--text", "must not resume").CombinedOutput()
	require.Error(t, err, "%s", raw)
	require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.Equal(t, returned.Status.Agent.SessionID, current.Status.Agent.SessionID)
	require.Equal(t, alias, current.Spec.Cwd)
	require.Equal(t, calls, codexCwdCalls(t, source, "thread/resume"))
	require.Len(t, codexCwdCalls(t, source, "turn/start"), 1)
}

func codexCwdCalls(t *testing.T, peer *fixture.ConfigNativePeer, method string) []map[string]any {
	t.Helper()
	var calls []map[string]any
	for _, raw := range peer.Trace() {
		if !strings.HasPrefix(raw, "{") {
			continue
		}
		var call fixture.ConfigNativeCall
		require.NoError(t, json.Unmarshal([]byte(raw), &call))
		if call.Method == method {
			calls = append(calls, call.Params)
		}
	}
	return calls
}
