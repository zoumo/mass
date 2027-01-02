package entrypoints_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os/exec"
	"strconv"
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
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

// The real daemon, CLI, Service, Drivers and pinned SDK use an owned native
// protocol peer. No model or external channel is called.
func injectDaemon(t *testing.T, kind string, version ...string) (*client.Client, string, *fixture.ConfigNativePeer, resource.SessionRef) {
	t.Helper()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), kind, version...)
	daemon := ticket08Daemon(t)
	c := fixture.NewRPCClient(t, daemon.url, "")
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	ref := openConfigDaemonSession(t, c, peer)
	return c, daemon.url, peer, ref
}

func openConfigDaemonSession(t *testing.T, c *client.Client, peer *fixture.ConfigNativePeer) resource.SessionRef {
	t.Helper()
	r := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: peer.Kind, Config: runtime.Config{"launch": map[string]any{"executable": peer.Executable, "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": t.TempDir()})}}}}
	require.NoError(t, c.CreateRuntime(fixture.Context(t), r, nil))
	var created rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&created)(c.CreateSessionV7(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "context"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: peer.CWD}}})))
	ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
	require.Eventually(t, func() bool {
		var v rpcwire.SessionV7
		err := fixture.SaveResult(&v)(c.GetSessionV7(fixture.Context(t), ref))
		return err == nil && v.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	return ref
}

type injectResult struct {
	receipt rpcwire.InjectReceipt
	err     error
}

func injectAsync(t *testing.T, c *client.Client, ref resource.SessionRef) <-chan injectResult {
	t.Helper()
	done := make(chan injectResult, 1)
	go func() {
		var r rpcwire.InjectReceipt
		err := c.InjectV7(fixture.Context(t), fixture.RefV7(ref), []events.ContentBlock{events.Text("context only")}, &r)
		if receipt, ok := errors.AsType[*client.ReceiptError](err); ok {
			r = *receipt.Receipt.(*rpcwire.InjectReceipt)
		}
		done <- injectResult{r, err}
	}()
	return done
}

func injectResultOf(t *testing.T, done <-chan injectResult) injectResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-fixture.Context(t).Done():
		t.Fatal("inject did not settle")
		return injectResult{}
	}
}

func injectProblem(t *testing.T, err error, code string) *runtime.OperationError {
	t.Helper()
	var p *runtime.OperationError
	require.ErrorAs(t, err, &p)
	require.Equal(t, code, p.Code)
	require.NotContains(t, p.Message, "SECRET")
	return p
}

func TestInjectNativeDaemonSuccess(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			c, url, peer, ref := injectDaemon(t, kind)
			for _, cli := range []bool{true, false} {
				var done <-chan injectResult
				var command *exec.Cmd
				var stdout, stderr bytes.Buffer
				var cliDone chan error
				if cli {
					command = exec.CommandContext(fixture.Context(t), ctl, "--url", url, "-o", "json", "session", "inject", "context", "-n", "one", "--input-file", "-")
					command.Stdin = strings.NewReader(`{"content":[{"type":"text","text":"context only"}]}`)
					command.Stdout = &stdout
					command.Stderr = &stderr
					cliDone = make(chan error, 1)
					go func() { cliDone <- command.Run() }()
				} else {
					done = injectAsync(t, c, ref)
				}
				call := peer.Next(t)
				expected := rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}
				if kind == "codex" {
					require.Equal(t, "thread/inject_items", call.Method)
					require.Equal(t, peer.ID, call.Params["threadId"])
					items := call.Params["items"].([]any)
					require.Len(t, items, 1)
					require.Equal(t, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "context only"}}}, items[0])
					call.Respond(map[string]any{})
					expected.Accepted = rpcwire.EvidenceYes
				} else {
					require.Equal(t, "user", call.Method)
					require.Equal(t, false, call.Params["shouldQuery"])
					require.NotContains(t, call.Params, "priority")
					require.NotContains(t, call.Params, "uuid")
					require.Equal(t, "context only", call.Params["message"].(map[string]any)["content"])
				}
				if cli {
					require.NoError(t, <-cliDone, stderr.String())
					var receipt rpcwire.InjectReceipt
					require.NoError(t, json.Unmarshal(stdout.Bytes(), &receipt))
					require.Equal(t, expected, receipt.Evidence)
					require.NotContains(t, stdout.String(), "submission")
				} else {
					result := injectResultOf(t, done)
					require.NoError(t, result.err)
					require.Equal(t, expected, result.receipt.Evidence)
				}
			}
			// No work identity was created, and no turn was implicitly requested.
			var canceled rpcwire.CancelReceipt
			require.NoError(t, c.CancelV7(fixture.Context(t), fixture.RefV7(ref), &canceled))
			require.Equal(t, "noActiveWork", canceled.Result)
			var current rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&current)(c.GetSessionV7(fixture.Context(t), ref)))
			require.Equal(t, events.Idle, current.Status.State)
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			r := injectResultOf(t, injectAsync(t, c, ref))
			injectProblem(t, r.err, "conflict")
			require.Equal(t, rpcwire.EvidenceNo, r.receipt.Evidence.Sent)
			trace := strings.Join(peer.Trace(), "\n")
			require.NotContains(t, trace, `"method":"turn/start"`)
			require.NotContains(t, trace, `"method":"turn/steer"`)
			t.Logf("synthetic %s native trace: %s", kind, trace)
		})
	}
}

func TestStructuredInputThroughNativeDaemon(t *testing.T) {
	const image = "iVBORw0KGgoAAAANSUhEUgAAACAAAAAgCAIAAAD8GO2jAAAAKElEQVR4nO3NsQ0AAAzCMP5/un0CNkuZ41wybXsHAAAAAAAAAAAAxR4yw/wuPL6QkAAAAABJRU5ErkJggg=="
	input := runtime.PromptInput{Content: []events.ContentBlock{
		events.Text("before"),
		{Image: &agent.ContentBlockImage{MIMEType: "image/png", Data: image}},
		events.Text("after"),
	}}
	for _, kind := range []string{"codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			c, _, peer, ref := injectDaemon(t, kind)
			injected := make(chan injectResult, 1)
			go func() {
				var receipt rpcwire.InjectReceipt
				err := c.InjectV7(fixture.Context(t), fixture.RefV7(ref), input.Content, &receipt)
				injected <- injectResult{receipt, err}
			}()
			call := peer.Next(t)
			expected := rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}
			claudeContent := []any{
				map[string]any{"type": "text", "text": "before"},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": image}},
				map[string]any{"type": "text", "text": "after"},
			}
			if kind == "codex" {
				require.Equal(t, "thread/inject_items", call.Method)
				require.Equal(t, []any{map[string]any{
					"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": "before"},
						map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + image, "detail": "high"},
						map[string]any{"type": "input_text", "text": "after"},
					},
				}}, call.Params["items"])
				call.Respond(map[string]any{})
				expected.Accepted = rpcwire.EvidenceYes
			} else {
				require.Equal(t, "user", call.Method)
				require.Equal(t, false, call.Params["shouldQuery"])
				require.Equal(t, claudeContent, call.Params["message"].(map[string]any)["content"])
			}
			result := injectResultOf(t, injected)
			require.NoError(t, result.err)
			require.Equal(t, expected, result.receipt.Evidence)
			var canceled rpcwire.CancelReceipt
			require.NoError(t, c.CancelV7(fixture.Context(t), fixture.RefV7(ref), &canceled))
			require.Equal(t, "noActiveWork", canceled.Result)

			prompted := make(chan error, 1)
			go func() {
				var receipt rpcwire.PromptReceipt
				prompted <- fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), ref, input.WithID(), nil))
			}()
			call = peer.Next(t)
			if kind == "codex" {
				require.Equal(t, "turn/start", call.Method)
				require.Equal(t, []any{
					map[string]any{"type": "text", "text": "before"},
					map[string]any{"type": "image", "url": "data:image/png;base64," + image},
					map[string]any{"type": "text", "text": "after"},
				}, call.Params["input"])
				call.Respond(map[string]any{"turn": map[string]any{"id": "structured-turn", "status": "inProgress", "items": []any{}}})
			} else {
				require.Equal(t, "user", call.Method)
				require.Equal(t, true, call.Params["shouldQuery"])
				require.Equal(t, claudeContent, call.Params["message"].(map[string]any)["content"])
			}
			require.NoError(t, <-prompted)
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
			require.Empty(t, peer.Calls)
		})
	}
}

func TestInjectNativeDaemonRejectionAndUnsupported(t *testing.T) {
	for _, code := range []int{-32601, -32602} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			c, url, peer, ref := injectDaemon(t, "codex")
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(fixture.Context(t), ctl, "--url", url, "-o", "json", "session", "inject", ref.NativeID, "--text", "context only")
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			done := make(chan error, 1)
			go func() { done <- cmd.Run() }()
			call := peer.Next(t)
			if code == -32602 {
				call.Reject()
			} else {
				call.RejectCode(code)
			}
			require.Error(t, <-done)
			var receipt rpcwire.InjectReceipt
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &receipt))
			require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
			require.Equal(t, rpcwire.EvidenceNo, receipt.Evidence.Accepted)
			var p runtime.OperationError
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &p))
			want := "native_rejected"
			if code == -32601 {
				want = "unsupported"
			}
			require.Equal(t, want, p.Code)
			require.NotContains(t, p.Message, "SECRET")
			// Explicit rejection leaves the input gate usable and never falls back.
			next := injectAsync(t, c, ref)
			peer.Next(t).Respond(map[string]any{})
			require.NoError(t, injectResultOf(t, next).err)
			require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		})
	}
	t.Run("claude_old_version", func(t *testing.T) {
		c, _, peer, ref := injectDaemon(t, "claude", "2.0.0")
		result := injectResultOf(t, injectAsync(t, c, ref))
		injectProblem(t, result.err, "unsupported")
		require.Equal(t, rpcwire.EvidenceNo, result.receipt.Evidence.Sent)
		require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
		require.Empty(t, peer.Calls)
	})
}

func TestInjectNativeDaemonConcurrencyAndClosing(t *testing.T) {
	c, _, peer, ref := injectDaemon(t, "codex")
	first := injectAsync(t, c, ref)
	call := peer.Next(t)
	second := injectResultOf(t, injectAsync(t, c, ref))
	p := injectProblem(t, second.err, "conflict")
	require.Equal(t, "input_in_flight", p.Reason)
	require.Equal(t, rpcwire.EvidenceNo, second.receipt.Evidence.Sent)
	var prompt rpcwire.PromptReceipt
	err := fixture.SaveResult(&prompt)(c.SendPromptV7(fixture.Context(t), ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("must not steer")}}).WithID(), nil))
	injectProblem(t, err, "conflict")
	closeDone := make(chan error, 1)
	go func() { closeDone <- fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)) }()
	require.Eventually(t, func() bool {
		var r rpcwire.SessionV7
		err := fixture.SaveResult(&r)(c.GetSessionV7(fixture.Context(t), ref))
		return err == nil && r.Status.State == events.SessionState("closing")
	}, time.Second, time.Millisecond)
	r := injectResultOf(t, injectAsync(t, c, ref))
	injectProblem(t, r.err, "conflict")
	require.Equal(t, rpcwire.EvidenceNo, r.receipt.Evidence.Sent)
	select {
	case err := <-closeDone:
		t.Fatalf("close settled before input: %v", err)
	default:
	}
	call.Respond(map[string]any{})
	require.NoError(t, injectResultOf(t, first).err)
	require.NoError(t, <-closeDone)
	require.Empty(t, peer.Calls)
}

func TestInjectNativeDaemonUnknown(t *testing.T) {
	c, _, peer, ref := injectDaemon(t, "codex")
	first := injectAsync(t, c, ref)
	call := peer.Next(t)
	require.Equal(t, "thread/inject_items", call.Method)
	require.Equal(t, peer.ID, call.Params["threadId"])
	call.AwaitWriteBarrier(t)
	call.Disconnect()
	result := injectResultOf(t, first)
	injectProblem(t, result.err, "outcome_unknown")
	require.Equal(t, rpcwire.EvidenceYes, result.receipt.Evidence.Sent)
	require.Equal(t, rpcwire.EvidenceUnknown, result.receipt.Evidence.Accepted)
	next := injectResultOf(t, injectAsync(t, c, ref))
	require.Error(t, next.err)
	require.Empty(t, peer.Calls, "unknown input must not be retried")
	t.Logf("unknown receipt=%+v error=%v; later input=%v", result.receipt, result.err, next.err)
}

func TestInjectNativeDaemonPromptExcludesInject(t *testing.T) {
	c, _, peer, ref := injectDaemon(t, "codex")
	done := make(chan error, 1)
	go func() {
		var r rpcwire.PromptReceipt
		done <- fixture.SaveResult(&r)(c.SendPromptV7(fixture.Context(t), ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("work")}}).WithID(), nil))
	}()
	call := peer.Next(t)
	require.Equal(t, "turn/start", call.Method)
	injected := injectResultOf(t, injectAsync(t, c, ref))
	p := injectProblem(t, injected.err, "conflict")
	require.Equal(t, "input_in_flight", p.Reason)
	require.Equal(t, rpcwire.EvidenceNo, injected.receipt.Evidence.Sent)
	call.Respond(map[string]any{"turn": map[string]any{"id": "turn-work", "status": "inProgress", "items": []any{}}})
	require.NoError(t, <-done)
	require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(fixture.Context(t), ref, nil)))
	require.Empty(t, peer.Calls)
}
