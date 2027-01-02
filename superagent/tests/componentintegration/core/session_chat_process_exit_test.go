package core_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestSessionChatResumesAfterCodexProcessExit(t *testing.T) {
	peer := corefixture.BuildNativeLifecyclePeer(t)
	coreBinary := corefixture.BuildCoreWithGates(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	instance, err := massd.Start(ctx, massd.Options{
		DataDir: t.TempDir(), ExplicitRuntimesOnly: true, Transport: transport.Options{WriteTimeout: time.Second},
	})
	require.NoError(t, err)
	server := httptest.NewServer(instance.Handler())
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), massd.ShutdownTimeout)
		defer cancel()
		defer server.Close()
		require.NoError(t, instance.Shutdown(shutdown))
	})
	rpc := fixture.NewRPCClient(t, server.URL, "", 32)
	pidPath := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, rpc.CreateRuntime(ctx, resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{
			"executable": peer,
			"env":        testpeer.RuntimeEnv(map[string]string{"PEER_PID": pidPath, "PEER_CONTROL": "external-resume"}),
		}}},
	}, nil))
	f, _ := corefixture.EventFixture(t, fixture.RPCEndpoint(server.URL))
	f.Executable = coreBinary
	process := f.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	message := corefixture.SubmitTriggerInput(t, process, f, corefixture.ConversationInput("exit-chat", "exit-chat"))
	route := corefixture.Decide(t, process, corefixture.RoleToken(t, f, router), corefixture.NewRoute("exit-chat", f.Dir, message))
	issue := corefixture.WaitBinding(t, process, "issue", route.Targets[0].IssueID, "ready")
	require.Eventually(t, func() bool {
		for _, event := range corefixture.WorkEvents(t, process, "routed_message") {
			if event.Status == "sent" {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	selected := resource.SessionRef{Namespace: issue.Namespace, Name: issue.Name}
	unselected := resource.SessionRef{Namespace: router.Namespace, Name: router.Name}
	require.NotEqual(t, selected, unselected)

	getSession := func(ref resource.SessionRef) rpcwire.SessionV7 {
		t.Helper()
		var current rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
		return current
	}
	getRuntime := func() resource.Runtime {
		t.Helper()
		var current resource.Runtime
		require.NoError(t, rpc.GetRuntime(ctx, "agent", &current))
		return current
	}
	selectedStatus := getSession(selected).Status
	selectedNativeID := selectedStatus.Agent.SessionID
	require.NotEmpty(t, selectedNativeID)
	require.Equal(t, issue.SessionID, selectedNativeID)
	waitIdle := func(ref resource.SessionRef) {
		t.Helper()
		require.Eventually(t, func() bool {
			var current rpcwire.SessionV7
			return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
		}, 5*time.Second, 10*time.Millisecond)
	}
	path := "/apis/core/v1/session-bindings/" + issue.ID + "/chat"
	chatHistory := func() chatHTTPHistory {
		t.Helper()
		status, data := corefixture.Request(t, http.MethodGet, process.Endpoint, path+"/history?order=asc", "", nil)
		require.Equal(t, http.StatusOK, status, string(data))
		var page chatHTTPHistory
		require.NoError(t, json.Unmarshal(data, &page))
		require.Empty(t, page.Next)
		return page
	}
	input := func(text string) runtime.PromptInput {
		return runtime.PromptInput{Content: []events.ContentBlock{events.Text(text)}}
	}
	audit := func() []fixture.NativeCall {
		t.Helper()
		return fixture.ReadNativeCalls(t, pidPath+".calls")
	}
	waitIdle(selected)
	require.NoError(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, selected, input("before exit").WithID(), nil)))
	waitIdle(selected)
	subscription, err := rpc.Subscribe(ctx, selected)
	require.NoError(t, err)
	var interrupted rpcwire.PromptReceipt
	require.NoError(t, fixture.SaveResult(&interrupted)(rpc.SendPromptV7(ctx, selected, input("hold after tool").WithID(), nil)))
	require.Equal(t, rpcwire.EvidenceYes, interrupted.Evidence.Sent)
	approvalCtx, cancelApproval := context.WithTimeout(ctx, 5*time.Second)
	defer cancelApproval()
	approval := ""
	lastFact := ""
	for approval == "" {
		event, err := subscription.Next(approvalCtx)
		if err != nil {
			t.Fatalf("waiting for approval: %v; peer calls: %v", err, audit())
		}
		if event.Persistent() {
			lastFact = event.EventID
		}
		if request, ok := event.Payload().(events.InteractionRequested); ok {
			approval = string(request.Interaction)
		}
	}
	require.NoError(t, subscription.Close())
	var before []chatHTTPEvent
	require.Eventually(t, func() bool {
		before = chatHistory().Events
		for _, event := range before {
			if event.EventID == lastFact {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	require.GreaterOrEqual(t, len(before), 2)
	for _, event := range before {
		require.NotEmpty(t, event.EventID)
	}
	calls := audit()
	require.Equal(t, "process/start", calls[0].Method)
	require.EqualValues(t, os.Getpid(), calls[0].Params["ppid"])
	require.Positive(t, calls[0].PID)
	var interruptedActions []string
	var starts int
	for _, call := range calls {
		if call.Method == "process/start" {
			starts++
		}
		if call.Method == "tool/executed" || call.Method == "approval/answer" ||
			call.Method == "turn/start" && call.Params["text"] == "hold after tool" {
			require.Equal(t, calls[0].PID, call.PID)
			interruptedActions = append(interruptedActions, call.Method)
		}
	}
	require.Equal(t, 1, starts)
	require.Equal(t, []string{"turn/start", "tool/executed"}, interruptedActions)
	require.NoError(t, syscall.Kill(calls[0].PID, syscall.SIGKILL))

	require.Eventually(t, func() bool {
		var current resource.Runtime
		return rpc.GetRuntime(ctx, "agent", &current) == nil && current.Status.State == "stopped"
	}, 5*time.Second, 10*time.Millisecond)
	for _, target := range []struct {
		ref      resource.SessionRef
		nativeID string
	}{{selected, issue.SessionID}, {unselected, router.SessionID}} {
		ref := target.ref
		state := getSession(ref).Status
		require.Equal(t, target.nativeID, state.Agent.SessionID)
		require.Equal(t, events.SessionState("offline"), state.State)
		require.Equal(t, resource.SessionReasonOwnerReleased, state.Reason)
	}
	var public *runtime.OperationError
	require.ErrorAs(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, selected, input("must not send").WithID(), nil)), &public)
	require.Equal(t, "session_resume_required", public.Reason)
	require.Equal(t, calls, audit(), "neither settlement nor rejected prompt starts or sends anything")
	afterExit := chatHistory().Events
	require.Len(t, afterExit, len(before)+1)
	require.Equal(t, before, afterExit[:len(before)])
	require.Equal(t, events.HistoryCoverageType, afterExit[len(before)].Type)
	require.JSONEq(t, encodeChatPayload(t, events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: "observation_interrupted"}), string(afterExit[len(before)].Payload))

	require.NoError(t, rpc.StartRuntime(ctx, "agent", nil))
	require.Equal(t, "running", getRuntime().Status.State)
	require.Equal(t, events.SessionState("offline"), getSession(selected).Status.State)
	notResumed := getSession(unselected)
	require.Equal(t, events.SessionState("offline"), notResumed.Status.State)
	afterStart := audit()
	require.Len(t, afterStart, len(calls)+1, "runtime start does not open or resume any Session")
	require.Equal(t, "process/start", afterStart[len(calls)].Method)
	require.NoError(t, rpc.StopRuntime(ctx, "agent", nil))
	require.Equal(t, "stopped", getRuntime().Status.State)

	status, data := corefixture.Request(t, http.MethodPost, process.Endpoint, path, "", map[string]any{"action": "prompt", "text": "new chat prompt", "target": chatFixtureTarget(issue)})
	require.Equal(t, http.StatusOK, status, string(data))
	var receipt rpcwire.PromptReceipt
	require.NoError(t, json.Unmarshal(data, &receipt))
	require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}, receipt.Evidence)
	waitIdle(selected)
	resumed := getSession(selected)
	require.Equal(t, issue.SessionID, resumed.Status.Agent.SessionID)
	require.Equal(t, issue.Namespace+"/"+issue.Name, resumed.Metadata.Namespace+"/"+resumed.Metadata.Name)
	require.Equal(t, "running", getRuntime().Status.State)
	require.Equal(t, notResumed, getSession(unselected))
	var after []chatHTTPEvent
	require.Eventually(t, func() bool {
		after = chatHistory().Events
		if len(after) <= len(afterExit) {
			return false
		}
		for _, event := range after[len(afterExit):] {
			if event.Type == "agent.message" {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	require.Len(t, after, len(afterExit)+1, "Codex does not synthesize a user row without native observation")
	require.Equal(t, before, after[:len(before)])
	gap := after[len(before)]
	require.Equal(t, afterExit[len(before)].ItemID, gap.ItemID)
	require.NotEqual(t, afterExit[len(before)].EventID, gap.EventID)
	require.Equal(t, events.HistoryCoverageType, gap.Type)
	require.JSONEq(t, encodeChatPayload(t, events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: "missing_initial_turns_page"}), string(gap.Payload))
	var reply events.AgentMessage
	require.NoError(t, json.Unmarshal(after[len(afterExit)].Payload, &reply))
	require.Equal(t, []events.ContentBlock{events.Text("reply: new chat prompt")}, reply.Content)

	require.ErrorAs(t, rpc.AnswerV7(ctx, rpcwire.SessionRefV7{Namespace: selected.Namespace, Name: selected.Name}, approval, map[string]any{"outcome": string(agent.PermissionCancelled)}, nil), &public)
	require.Equal(t, "operation_rejected", public.Reason)
	finalCalls := audit()
	require.GreaterOrEqual(t, len(finalCalls), len(afterStart))
	require.Equal(t, afterStart, finalCalls[:len(afterStart)])
	var recovery []fixture.NativeCall
	for _, call := range finalCalls[len(afterStart):] {
		if call.Method == "thread/inject_items" {
			require.Equal(t, "developer", call.Params["role"], "resume must not inject old user input")
			require.Equal(t, selectedNativeID, call.Params["threadId"])
			continue
		}
		recovery = append(recovery, call)
	}
	require.Len(t, recovery, 5)
	require.Equal(t, "process/start", recovery[0].Method)
	for i, method := range []string{"thread/read", "thread/resume", "thread/read", "turn/start"} {
		call := recovery[i+1]
		require.Equal(t, method, call.Method)
		require.Equal(t, recovery[0].PID, call.PID)
		require.Equal(t, selectedNativeID, call.Params["threadId"])
	}
	require.Equal(t, "new chat prompt", recovery[4].Params["text"])
}
