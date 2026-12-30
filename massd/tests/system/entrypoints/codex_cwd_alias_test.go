package entrypoints_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestCodexCwdAliasLifecycle(t *testing.T) {
	binary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, binary, "codex")
	source.EchoResumeCWD.Store(true)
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
		var created resource.Session
		require.NoError(t, rpc.CreateSession(ctx, resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: "source", SessionSpec: runtime.SessionSpec{Cwd: cwd}},
		}, &created))
		require.Equal(t, cwd, created.Spec.Cwd)
		require.Equal(t, source.ID, created.Status.NativeID)
		require.NotEqual(t, source.ID, created.Status.SessionID)
		return resource.SessionRef{SessionID: created.Status.SessionID}
	}
	closeSession := func(ref resource.SessionRef) {
		var closed resource.Session
		require.NoError(t, rpc.CloseSession(ctx, ref, &closed))
		require.Equal(t, events.SessionState("offline"), closed.Status.State)
	}
	resumeCommand := func(ref resource.SessionRef, flags ...string) *exec.Cmd {
		return exec.CommandContext(ctx, ctl, append([]string{"--url", daemon.url, "-o", "json", "session", "resume", ref.SessionID}, flags...)...)
	}
	assertIdentity := func(result resource.SessionTransition, ref resource.SessionRef, runtimeRef, nativeID string) {
		require.Equal(t, ref.SessionID, result.Status.SessionID)
		require.Equal(t, nativeID, result.Status.NativeID)
		require.Equal(t, runtimeRef, result.Spec.RuntimeRef)
		require.Equal(t, alias, result.Spec.Cwd)
	}
	ref := create("aliased", alias)
	closeSession(ref)
	require.NoError(t, rpc.StopRuntime(ctx, "source", nil))

	raw, err := resumeCommand(ref).CombinedOutput()
	require.NoError(t, err, "%s", raw)
	var resumed resource.SessionTransition
	require.NoError(t, json.Unmarshal(raw, &resumed))
	assertIdentity(resumed, ref, "source", source.ID)
	require.Nil(t, resumed.PromptReceipt)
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
	var withPrompt resource.SessionTransition
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &withPrompt))
	assertIdentity(withPrompt, ref, "source", source.ID)
	require.NotNil(t, withPrompt.PromptReceipt)
	require.Equal(t, "cwd-prompt", withPrompt.PromptReceipt.InputID)
	require.Equal(t, runtime.Bool(true), withPrompt.PromptReceipt.Acceptance.NativeAccepted)
	waitHandoffHistory(t, rpc, ref, "continued")
	require.Len(t, codexCwdCalls(t, source, "turn/start"), 1)

	switched := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "target", "--without-history")
	assertIdentity(switched, ref, "target", target.ID)
	require.NoError(t, rpc.StopRuntime(ctx, "source", nil))
	pointAlias := func(cwd string) {
		require.NoError(t, os.Remove(alias))
		require.NoError(t, os.Symlink(cwd, alias))
	}
	pointAlias(other)
	before := codexCwdCalls(t, source, "thread/resume")
	_, diagnostic, err := startHandoffInputCLI(t, daemon.url, "", ref.SessionID, "--to", "source", "--without-history", "--text", "must not switch")()
	require.Error(t, err, "%s", diagnostic)
	require.Contains(t, diagnostic, "codex_resume_directory_mismatch")
	var current resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, switched.Spec, current.Spec)
	require.Equal(t, switched.Status.NativeID, current.Status.NativeID)
	require.Equal(t, switched.Metadata.Generation, current.Metadata.Generation)
	require.Equal(t, before, codexCwdCalls(t, source, "thread/resume"))
	require.Len(t, codexCwdCalls(t, source, "turn/start"), 1)

	pointAlias(source.CWD)
	returned := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "source", "--without-history")
	assertIdentity(returned, ref, "source", source.ID)
	require.Len(t, codexCwdCalls(t, source, "thread/start"), 1)
	require.Equal(t, source.CWD, codexCwdCalls(t, source, "thread/start")[0]["cwd"])
	targetStarts := codexCwdCalls(t, target, "thread/start")
	require.Len(t, targetStarts, 1)
	require.Equal(t, source.CWD, targetStarts[0]["cwd"])
	calls := codexCwdCalls(t, source, "thread/resume")
	require.Len(t, calls, 3)
	for _, params := range calls {
		require.Equal(t, source.CWD, params["cwd"])
		require.Equal(t, source.ID, params["threadId"])
	}

	closeSession(ref)
	pointAlias(other)
	raw, err = resumeCommand(ref, "--text", "must not resume").CombinedOutput()
	require.Error(t, err, "%s", raw)
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.Equal(t, source.ID, current.Status.NativeID)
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
