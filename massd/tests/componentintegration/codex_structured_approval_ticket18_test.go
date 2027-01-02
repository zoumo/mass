package componentintegration_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	rpcclient "github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestTicket18StructuredApproval(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ticket18-peer")
	linkFixture(t, bin, "ticket18-approval-peer")
	binary, err := os.ReadFile(bin)
	require.NoError(t, err)
	t.Logf("owned peer artifact sha256=%x", sha256.Sum256(binary))
	decision := `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf","ticket18-safe"]}}`
	t.Run("execpolicy", func(t *testing.T) {
		ticket18Roundtrip(t, bin, `["accept",`+decision+`,"cancel"]`, decision, "Allow command prefix", events.PermissionAllow, events.PermissionScopeAlways)
	})
	for _, scenario := range []struct {
		name, decision, label string
		kind                  events.PermissionOptionKind
		scope                 events.PermissionScope
	}{
		{"network-allow", `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow"}}}`, "Allow network access to", events.PermissionAllow, events.PermissionScopeAlways},
		{"network-deny", `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"deny"}}}`, "Deny network access to", events.PermissionReject, events.PermissionScopeAlways},
		{"accept-string", `"accept"`, "Allow once", events.PermissionAllow, events.PermissionScopeOnce},
		{"session-string", `"acceptForSession"`, "Allow for this session", events.PermissionAllow, events.PermissionScopeSession},
		{"decline-string", `"decline"`, "Reject once", events.PermissionReject, events.PermissionScopeOnce},
		{"cancel-string", `"cancel"`, "Cancel", events.PermissionCancel, ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			first := `"accept"`
			if scenario.decision == `"accept"` {
				first = `"decline"`
			}
			ticket18Roundtrip(t, bin, `[`+first+`,`+scenario.decision+`]`, scenario.decision, scenario.label, scenario.kind, scenario.scope)
		})
	}
	// Distinct amendments of the same variant must not overwrite each other or
	// collide with the backward-compatible string option IDs.
	t.Run("structured-only", func(t *testing.T) {
		ticket18Roundtrip(t, bin, `[{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"deny","host":"safe.example.test"}}},`+decision+`]`, decision, "Allow command prefix", events.PermissionAllow, events.PermissionScopeAlways)
	})
	t.Run("distinct-amendments", func(t *testing.T) {
		other := `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf","other-scope"]}}`
		ticket18Roundtrip(t, bin, `[`+other+`,`+decision+`,"accept","acceptForSession","decline","cancel"]`, decision, "Allow command prefix", events.PermissionAllow, events.PermissionScopeAlways)
	})
	for _, scenario := range []struct {
		name, choices, decision, label string
		kind                           events.PermissionOptionKind
		scope                          events.PermissionScope
	}{
		{"unknown-member", `["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf"],"futureScope":true}}]`, `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf"],"futureScope":true}}`, "Allow command prefix", events.PermissionAllow, events.PermissionScopeAlways},
		{"unknown-outer-member", `["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf"]},"futureScope":true}]`, `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf"]},"futureScope":true}`, "Allow command prefix", events.PermissionAllow, events.PermissionScopeAlways},
		{"unknown-policy-member", `["accept",{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow","futureScope":true}}}]`, `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow","futureScope":true}}}`, "Allow network access to", events.PermissionAllow, events.PermissionScopeAlways},
		{"unknown-network-body-member", `["accept",{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow"},"futureScope":true}}]`, `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow"},"futureScope":true}}`, "Allow network access to", events.PermissionAllow, events.PermissionScopeAlways},
		{"unknown-network-outer-member", `["accept",{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow"}},"futureScope":true}]`, `{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow"}},"futureScope":true}`, "Allow network access to", events.PermissionAllow, events.PermissionScopeAlways},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ticket18Roundtrip(t, bin, scenario.choices, scenario.decision, scenario.label, scenario.kind, scenario.scope)
		})
	}
	for _, scenario := range []struct{ name, choices, reason string }{
		{"unknown-string", `["accept","futureApprove"]`, "permission_option_unsupported"},
		{"unknown-variant", `["accept",{"futureApproval":{}}]`, "permission_option_unsupported"},
		{"unknown-action", `["accept",{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"future"}}}]`, "permission_option_unsupported"},
		{"missing-amendment", `["accept",{"acceptWithExecpolicyAmendment":{}}]`, "invalid_native_request"},
		{"null-amendment", `["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":null}}]`, "invalid_native_request"},
		{"wrong-type", `["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":[1]}}]`, "invalid_native_request"},
		{"null-element", `["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":[null]}}]`, "invalid_native_request"},
		{"missing-host", `["accept",{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"allow"}}}]`, "invalid_native_request"},
		{"null-host", `["accept",{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"allow","host":null}}}]`, "invalid_native_request"},
		{"ambiguous-variant", `[{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":[]},"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"allow","host":"safe.example.test"}}}]`, "invalid_native_request"},
		{"empty", `[]`, "permission_option_unsupported"},
		{"invalid-kind", `["accept",true]`, "invalid_native_request"},
		{"null-choice", `["accept",null]`, "invalid_native_request"},
		{"duplicate-string", `["accept","accept"]`, "permission_option_unsupported"},
		{"duplicate-structured", `[` + decision + `,` + decision + `]`, "permission_option_unsupported"},
		{"duplicate-reordered-policy", `[{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"allow","host":"safe.example.test"}}},{"applyNetworkPolicyAmendment":{"network_policy_amendment":{"host":"safe.example.test","action":"allow"}}}]`, "permission_option_unsupported"},
		{"duplicate-json-member", `[{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf"],"execpolicy_amendment":["other"]}}]`, "invalid_native_request"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ticket18Rejected(t, bin, scenario.choices, scenario.reason)
		})
	}
}

func ticket18Roundtrip(t *testing.T, bin, choices, decision, name string, kind events.PermissionOptionKind, scope events.PermissionScope) {
	t.Helper()
	ticket18RoundtripCase(t, bin, choices, decision, name, kind, scope, "")
}

func ticket18Rejected(t *testing.T, bin, choices, reason string) {
	t.Helper()
	ticket18RoundtripCase(t, bin, choices, "", "", "", "", reason)
}

func ticket18RoundtripCase(t *testing.T, bin, choices, decision, name string, kind events.PermissionOptionKind, scope events.PermissionScope, rejectReason string) {
	t.Helper()
	dir := t.TempDir()
	st, err := massdtest.OpenFileStores(filepath.Join(dir, "store"), false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	reg := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}})
	svc := service.NewWithOptions(
		st.Meta, st.Events, reg,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	// Independent finalizers: a failed shutdown assertion must not skip store close
	// or process readback, including on the deliberately failing RED run.
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, stopErr := svc.StopRuntime(stopCtx, "agent")
		stopCancel()
		assert.NoError(t, stopErr)
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		assert.NoError(t, svc.Shutdown(shutdownCtx))
		shutdownCancel()
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pid, readErr := os.ReadFile(filepath.Join(dir, "pid"))
		if assert.NoError(t, readErr) {
			out, psErr := exec.CommandContext(cleanup, "ps", "-p", strings.TrimSpace(string(pid)), "-o", "pid=,lstart=,state=,args=").Output()
			var exitErr *exec.ExitError
			// Only a completed ps no-match proves absence; observation failure does not.
			reaped := cleanup.Err() == nil && errors.As(psErr, &exitErr) && exitErr.ExitCode() == 1 && len(out) == 0
			assert.True(t, reaped, "owned peer must be reaped, not merely signaled: ps err=%v context=%v output=%q", psErr, cleanup.Err(), out)
			t.Logf("owned peer pid=%s reaped=%t", pid, reaped)
		}
	})
	t.Cleanup(func() {
		for _, receipt := range []string{"child-receipt", "root-receipt"} {
			assert.NoError(t, os.WriteFile(filepath.Join(dir, receipt), nil, 0o600))
		}
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"EVIDENCE": dir, "CHOICES": choices})}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	config := &runtime.InitialSessionConfig{PermissionPreset: agent.PermissionPresetAutoReview}
	opened, err := svc.CreateSession(fixture.Context(t), resource.Session{
		Metadata: resource.Metadata{Namespace: "ticket18", Name: "approval"},
		Spec: resource.SessionSpec{
			RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: cwd, Config: config},
		},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: opened.Status.SessionID}
	wireRef := resource.SessionRef{NativeID: opened.Status.NativeID}
	pid, err := os.ReadFile(filepath.Join(dir, "pid"))
	require.NoError(t, err)
	identity, err := exec.CommandContext(fixture.Context(t), "ps", "-p", strings.TrimSpace(string(pid)), "-o", "pid=,lstart=,state=,args=").Output()
	require.NoError(t, err)
	require.Contains(t, string(identity), bin)
	t.Logf("owned live peer identity: %s", identity)
	handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "synthetic"}))
	require.NoError(t, err)
	t.Cleanup(handler.Shutdown)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	// The peer can publish state changes and all four approval requests before
	// SendPrompt returns and the observer starts draining the subscription.
	client, err := rpcclient.New(fixture.RPCEndpoint(server.URL), "synthetic", rpcclient.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 32,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	watch, err := client.Subscribe(fixture.Context(t), wireRef)
	require.NoError(t, err)
	t.Cleanup(func() { _ = watch.Close() })
	_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("authored offline approval")}})
	require.NoError(t, err)
	answered := false
	childAnswered := false
	terminal := false
	var interaction string
	expectRejected := rejectReason != ""
	var childRejected, childNotice, wrongWorkRejected, retiredSeen bool
	seenInteractions := map[string]bool{}
	codexMeta := func(e events.SessionEvent) map[string]any {
		meta, _ := e.Meta["codex"].(map[string]any)
		return meta
	}
approvalLoop:
	for {
		e, err := watch.Next(fixture.Context(t))
		require.NoError(t, err)
		meta := codexMeta(e)
		if e.Type() == "session.native_event" && meta["method"] == "thread/started" && meta["sourceThreadId"] == "approval-child" {
			require.NotNil(t, e.Native)
			require.Equal(t, "codex", e.Native.AgentType)
			require.Contains(t, string(e.Native.Raw), `"id":"approval-child"`)
			require.False(t, e.Persistent())
			require.False(t, childNotice)
			childNotice = true
			continue
		}
		if p, ok := e.Payload().(events.SessionError); ok {
			meta := codexMeta(e)
			itemID, _ := meta["itemId"].(string)
			switch {
			case expectRejected && itemID == "foreign-request":
				require.Equal(t, "foreign_thread_request", p.Reason)
				require.Equal(t, true, meta["requestRejected"])
				continue
			case expectRejected && (itemID == "child-request" || itemID == "wrong-work-request" || itemID == "approval-request"):
				require.Equal(t, rejectReason, p.Reason)
				require.Equal(t, true, meta["requestRejected"])
				switch itemID {
				case "child-request":
					require.False(t, childRejected)
					childRejected = true
					continue
				case "wrong-work-request":
					require.False(t, wrongWorkRejected)
					wrongWorkRejected = true
					continue
				case "approval-request":
					require.True(t, childRejected)
					require.True(t, wrongWorkRejected)
					require.True(t, childNotice)
					require.False(t, seenInteractions["child-request"], "rejected choices must not expose the child request")
					require.False(t, seenInteractions["approval-request"], "rejected choices must not expose the root request")
					_, statErr := os.Stat(filepath.Join(dir, "answer.json"))
					require.ErrorIs(t, statErr, os.ErrNotExist, "rejected choices must not dispatch any native answer")
					require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(fixture.Context(t), wireRef, nil)))
					return
				}
			case !expectRejected && p.Reason == "stale_native_request" && itemID == "wrong-work-request":
				require.Equal(t, true, meta["requestRejected"])
				wrongWorkRejected = true
				continue
			case !expectRejected && p.Reason == "stale_native_request" && itemID == "retired-request":
				require.True(t, terminal, "retired request is ordered after native terminal settlement")
				require.Equal(t, true, meta["requestRejected"])
				retiredSeen = true
				require.True(t, childAnswered, "confirmed child approval must be answerable through its root session")
				require.True(t, childNotice, "known child-thread notification gap must be surfaced")
				require.True(t, wrongWorkRejected, "wrong-work request must be rejected")
				require.False(t, seenInteractions["foreign-request"], "foreign request must not be exposed")
				require.False(t, seenInteractions["retired-request"], "retired request must not be exposed")
				break approvalLoop
			}
			t.Fatalf("unexpected session error: %+v item=%s meta=%+v", p, itemID, meta)
		}
		if p, ok := e.Payload().(events.InteractionRequested); ok {
			require.False(t, seenInteractions[p.Request.ToolCallID], "interaction must be exposed once")
			seenInteractions[p.Request.ToolCallID] = true
			if p.Request.ToolCallID == "child-request" {
				require.False(t, childAnswered)
				require.NotEmpty(t, decision, "invalid offered choices must fail closed as a whole, not expose a filtered subset")
				require.Equal(t, "approval-child", codexMeta(e)["sourceThreadId"])
				require.Equal(t, "approval-session", codexMeta(e)["parentThreadId"])
				require.Equal(t, "child-turn", codexMeta(e)["turnId"])
				var receipt rpcwire.AnswerReceipt
				childAnswer := map[string]any{"outcome": "selected", "optionId": p.Request.Options[0].OptionID}
				require.NoError(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(wireRef), string(p.Interaction), childAnswer, &receipt))
				require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "child-receipt"), nil, 0o600))
				childAnswered = true
				continue
			}
			require.Equal(t, "approval-request", p.Request.ToolCallID, "foreign, stale and retired requests must not gain session authority")
			require.NotEmpty(t, decision, "invalid offered choices must fail closed as a whole, not expose a filtered subset")
			require.False(t, answered)
			interaction = string(p.Interaction)
			var offered []json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(choices), &offered))
			require.Len(t, p.Request.Options, len(offered))
			ids := map[string]bool{}
			for _, option := range p.Request.Options {
				require.False(t, ids[option.OptionID], "every offered choice needs distinct authority")
				ids[option.OptionID] = true
			}
			require.Contains(t, p.Request.Options[1].Name, name)
			require.Equal(t, kind, p.Request.Options[1].Kind)
			require.Equal(t, scope, p.Request.Options[1].Scope)
			if !ids["allow-once"] {
				require.Error(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(wireRef), string(p.Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"}, nil), "no default accept may be invented when only structured decisions were offered")
			}
			_, err := os.Stat(filepath.Join(dir, "answer.json"))
			require.ErrorIs(t, err, os.ErrNotExist, "publishing an option must never auto-approve it")
			var receipt rpcwire.AnswerReceipt
			valid := map[string]any{"outcome": "selected", "optionId": p.Request.Options[1].OptionID}
			for _, invalid := range []map[string]any{
				{"outcome": "selected", "optionId": "not-offered"},
				{"outcome": "selected", "optionId": p.Request.Options[1].OptionID, "updatedInput": map[string]any{"command": "widened"}},
				{"outcome": "selected", "optionId": p.Request.Options[1].OptionID, "decision": "accept"},
				{"outcome": "cancelled", "optionId": p.Request.Options[1].OptionID}, //nolint:misspell // Public permission protocol spelling.
			} {
				require.Error(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(wireRef), string(p.Interaction), invalid, nil))
			}
			require.Error(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(resource.SessionRef{NativeID: "foreign-session"}), string(p.Interaction), valid, nil))
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, client.AnswerV7(canceled, fixture.RefV7(wireRef), string(p.Interaction), valid, nil), context.Canceled)
			require.NoError(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(wireRef), string(p.Interaction), valid, &receipt))
			require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
			require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "root-receipt"), nil, 0o600))
			require.Error(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(wireRef), string(p.Interaction), valid, nil), "consumed authority cannot answer twice")
			answered = true
		}
		if p, ok := e.Payload().(events.StateUpdate); ok && p.State == events.Idle && answered {
			terminal = true
		}
	}
	require.True(t, retiredSeen)
	answer, err := os.ReadFile(filepath.Join(dir, "answer.json"))
	require.NoError(t, err)
	require.JSONEq(t, `{"decision":`+decision+`}`, string(answer), "native response must preserve the exact original typed decision and scope")
	var original map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(answer, &original))
	require.Len(t, original, 1)
	require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(fixture.Context(t), wireRef, nil)))
	require.Error(t, client.AnswerV7(fixture.Context(t), fixture.RefV7(wireRef), interaction, map[string]any{"outcome": "selected", "optionId": "allow-once"}, nil), "close must not resurrect old authority")
}
