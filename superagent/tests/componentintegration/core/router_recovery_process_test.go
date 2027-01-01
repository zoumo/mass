package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type routerMissingRecoveryMaterial struct {
	transport.API
	target         atomic.Pointer[string]
	resumes        atomic.Int32
	closeCalls     atomic.Int32
	closeCondition atomic.Pointer[resource.SessionClosePrecondition]
	changeNativeID bool
}

func (api *routerMissingRecoveryMaterial) targeted(ref resource.SessionRef) bool {
	key := api.target.Load()
	return key != nil && ref.Namespace+"/"+ref.Name == *key
}

func (api *routerMissingRecoveryMaterial) GetSession(ref resource.SessionRef) (resource.Session, error) {
	current, err := api.API.GetSession(ref)
	if err == nil && api.targeted(ref) && api.changeNativeID && api.resumes.Load() != 0 {
		current.Status.NativeID = "different-native-session-id"
	}
	return current, err
}

func (api *routerMissingRecoveryMaterial) ResumeSessionV7(ctx context.Context, ref resource.SessionRef, options resource.SessionResumeV7) (resource.Session, error) {
	if !api.targeted(ref) {
		return api.API.ResumeSessionV7(ctx, ref, options)
	}
	api.resumes.Add(1)
	return resource.Session{}, &runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonRecoveryMaterialMissing}
}

func (api *routerMissingRecoveryMaterial) CloseSessionWithPrecondition(ctx context.Context, ref resource.SessionRef, precondition *resource.SessionClosePrecondition) (resource.Session, error) {
	if api.targeted(ref) {
		api.closeCondition.Store(precondition)
		api.closeCalls.Add(1)
	}
	return api.API.CloseSessionWithPrecondition(ctx, ref, precondition)
}

func TestUnknownRouterPromptMissingRecoveryMaterial(t *testing.T) {
	for _, scenario := range []struct {
		name, runtimeType, state, reason string
		changeNativeID                   bool
	}{
		{name: "replace local Codex Router", runtimeType: "codex"},
		{name: "reject changed native Session ID", runtimeType: "codex", state: "blocked", reason: "session_configuration_conflict", changeNativeID: true},
		{name: "cannot isolate nonlocal Router", runtimeType: "fixture", state: "pending", reason: "session_writer_isolation_unconfirmed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			boundary := corefixture.NewRouteBoundaryWithRuntime(t, scenario.runtimeType)
			api := &routerMissingRecoveryMaterial{API: boundary.Svc, changeNativeID: scenario.changeNativeID}
			rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "router-missing-recovery-material"})
			require.NoError(t, err)
			upstream := httptest.NewServer(rpc)
			t.Cleanup(func() { rpc.Shutdown(); upstream.Close() })
			fixture, _ := corefixture.EventFixture(t, "ws"+strings.TrimPrefix(upstream.URL, "http")+"/jsonrpc")
			process := fixture.Start()
			original := corefixture.WaitBinding(t, process, "router", "", "ready")
			_, err = boundary.Svc.StopRuntime(t.Context(), original.RuntimeRef)
			require.NoError(t, err)
			ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
			unknown := boundary.MarkOwnershipUnconfirmed(t, ref, 0)
			key := original.Namespace + "/" + original.Name
			api.target.Store(&key)
			waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-missing-recovery-material"))
			t.Cleanup(func() {
				if t.Failed() {
					event := corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, process, "internal-events/"+waiting.EventID)
					t.Logf("event status=%s, binding state: %+v", event.Status, corefixture.Bindings(t, process))
				}
			})
			if scenario.state == "" {
				corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
				ready := corefixture.WaitBinding(t, process, "router", "", "ready")
				require.Equal(t, original.ID, ready.PreviousSessionBindingID)
				require.NotEqual(t, original.SessionID, ready.SessionID)
				require.NotEqual(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
				retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				require.Equal(t, original.Namespace+"/"+original.Name, retired.Namespace+"/"+retired.Name)
				require.Equal(t, "revoked", retired.State)
				require.NotNil(t, retired.Close)
				require.Equal(t, "conditional_close", retired.Close.Method)
				require.NotEqual(t, unknown.Metadata.ResourceVersion, retired.Close.ResourceVersion)
				require.EqualValues(t, 1, api.closeCalls.Load())
				require.Equal(t, &resource.SessionClosePrecondition{ResourceVersion: unknown.Metadata.ResourceVersion}, api.closeCondition.Load())
				require.Zero(t, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, original.SessionID), waiting.EventID))
				require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, ready.SessionID), waiting.EventID))
			} else {
				require.Eventually(t, func() bool {
					current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
					return current.State == scenario.state && current.LastError == scenario.reason
				}, 8*time.Second, 50*time.Millisecond)
				corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
				require.Len(t, corefixture.Bindings(t, process), 1)
				require.Zero(t, api.closeCalls.Load())
				require.Never(t, func() bool {
					return api.resumes.Load() > 1 || api.closeCalls.Load() != 0
				}, 2200*time.Millisecond, 50*time.Millisecond)
			}
			require.EqualValues(t, 1, api.resumes.Load())
		})
	}
}

func TestRouterPreparationReconcilesLostCreate(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.DropNextCreate.Store(true)
	fixture, _ := corefixture.EventFixture(t, boundary.URL)
	process := fixture.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	original, err := boundary.Svc.GetSession(resource.SessionRef{Namespace: router.Namespace, Name: router.Name})
	require.NoError(t, err)
	require.EqualValues(t, 1, boundary.Dropped.Load())
	require.Equal(t, original.Status.NativeID, router.SessionID)
	require.Equal(t, original.Metadata.Namespace+"/"+original.Metadata.Name, router.Namespace+"/"+router.Name)
	require.Equal(t, 1, router.Generation)
	require.Len(t, corefixture.Bindings(t, process), 1)
	message := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-lost-create"))
	corefixture.WaitRouteStatus(t, process, message.EventID, "sent")
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Equal(t, 1, boundary.Driver.Opens)
}

func TestRouterClosingSettlesAndResumesSameBinding(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	boundary.Driver.CloseGate = gate
	boundary.Driver.AllowResume = true
	fixture, _ := corefixture.EventFixture(t, boundary.URL)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	delivered := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("before-closing"))
	corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
	ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
	type result struct {
		session resource.Session
		err     error
	}
	done := make(chan result, 1)
	go func() {
		closed, err := boundary.Svc.CloseSession(t.Context(), ref)
		done <- result{closed, err}
	}()
	require.Eventually(t, func() bool {
		current, err := boundary.Svc.GetSession(ref)
		return err == nil && current.Status.State == "closing"
	}, time.Second, time.Millisecond)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("during-closing"))
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return current.State == "ready" && current.LastError == "session_not_ready"
	}, 10*time.Second, 25*time.Millisecond)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	release()
	select {
	case closed := <-done:
		require.NoError(t, closed.err)
		require.EqualValues(t, "offline", closed.session.Status.State)
	case <-time.After(5 * time.Second):
		t.Fatal("Router close did not settle")
	}
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.Generation, ready.Generation)
	require.Equal(t, original.SessionID, ready.SessionID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
	require.Len(t, corefixture.Bindings(t, process), 1)
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	for _, eventID := range []string{delivered.EventID, waiting.EventID} {
		count := 0
		for _, input := range boundary.Driver.Inputs[boundary.NativeID(t, original.SessionID)] {
			count += strings.Count(input.Content[0].Text.Text, `"event_id":"`+eventID+`"`)
		}
		require.Equal(t, 1, count, "deliveries for %s", eventID)
	}
}

func TestRouterPreparationRetriesUnavailableResume(t *testing.T) {
	t.Parallel()
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var unavailable atomic.Bool
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonRuntimeUnavailable, method == "session/resume" && unavailable.Load()
	}, nil)
	fixture, _ := routerClaudeFixture(t, proxy, workspace)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	delivered := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-outage"))
	requireClaudeRouterDispatch(t, fixture, native, delivered.EventID, original)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(project, massNativeID(t, mass, original.SessionID)+".jsonl"))
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)
	unavailable.Store(true)
	stopRouterRuntime(t, mass, original)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-during-outage"))
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return current.State == "pending" && current.LastError == "session_prepare_resume_conflict:"+runtime.ResumeReasonRuntimeUnavailable
	}, 10*time.Second, 50*time.Millisecond)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	require.Len(t, corefixture.Bindings(t, process), 1)
	unavailable.Store(false)
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionID, ready.SessionID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
	requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, ready)
	require.Equal(t, []string{massNativeID(t, mass, ready.SessionID)}, routerEventSessions(t, native, waiting.EventID))
	require.Equal(t, []string{massNativeID(t, mass, ready.SessionID)}, routerEventSessions(t, native, delivered.EventID))
}

func TestRouterPreparationDoesNotReplayDecidedRequest(t *testing.T) {
	t.Parallel()
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var holdResume, holdDispatch atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonRuntimeUnavailable, method == "session/resume" && holdResume.Load()
	}, func(method string) {
		if method == "session/get" && holdDispatch.Swap(false) {
			close(entered)
			<-release
		}
	})
	fixture, _ := routerClaudeFixture(t, proxy, workspace)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	delivered := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-replacement"))
	requireClaudeRouterDispatch(t, fixture, native, delivered.EventID, original)
	transcript := filepath.Join(project, massNativeID(t, mass, original.SessionID)+".jsonl")
	require.Eventually(t, func() bool {
		_, err := os.Stat(transcript)
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)
	// Pause dispatch before admission so the original Router can decide
	// from source history while it still owns the Session.
	holdDispatch.Store(true)
	decided := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-decided-before-delivery"))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Router dispatch did not reach Session verification")
	}
	corefixture.WaitRouteStatus(t, process, decided.EventID, "pending")
	token := corefixture.RoleToken(t, fixture, original)
	page := corefixture.RoleWork[model.Page](t, process, token, "list_trigger_messages", map[string]string{"threadId": decided.ThreadID})
	require.True(t, slices.ContainsFunc(page.Items, func(item json.RawMessage) bool {
		return strings.Contains(string(item), fmt.Sprintf(`"id":%q`, decided.MessageID))
	}))
	decision := corefixture.Decide(t, process, token, routing.RouteRequest{
		OperationID: "router-decided-before-delivery", Reason: "Already decided from source history",
		MessageIDs: []string{decided.MessageID}, RequestEventIDs: map[string]string{decided.MessageID: decided.EventID},
	})
	require.NotEmpty(t, decision.ID)
	decidedRecord := corefixture.ReadRecord[map[string]any](t, process, "trigger-messages/"+decided.MessageID)
	require.Equal(t, "ignored", decidedRecord["routing"].(map[string]any)["state"])

	unblock()
	holdResume.Store(true)
	stopRouterRuntime(t, mass, original)
	require.NoError(t, os.Remove(transcript))

	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-unseen-before-replacement"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	corefixture.WaitBinding(t, process, "router", "", "pending")
	holdResume.Store(false)
	replacement := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, replacement.PreviousSessionBindingID)
	requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, replacement)
	require.Equal(t, []string{massNativeID(t, mass, replacement.SessionID)}, routerEventSessions(t, native, waiting.EventID))
	require.Empty(t, routerEventSessions(t, native, decided.EventID))
	observation := corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, process, "internal-events/"+decided.EventID)
	require.Equal(t, "superseded", observation.Status)
	require.Equal(t, decidedRecord, corefixture.ReadRecord[map[string]any](t, process, "trigger-messages/"+decided.MessageID))
}

func TestRouterPreparationReplacesVerifiedSessionBeforeFirstReady(t *testing.T) {
	t.Run("successful receipt", func(t *testing.T) { testRouterReplacementBeforeReady(t, false) })
	t.Run("lost successful receipt", func(t *testing.T) { testRouterReplacementBeforeReady(t, true) })
}

func testRouterReplacementBeforeReady(t *testing.T, loseReceipt bool) {
	t.Helper()
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var holdReads atomic.Bool
	readGate := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "unavailable", "", method == "session/get" && holdReads.Load()
	}, nil)
	var drop atomic.Bool
	drop.Store(true)
	proxy := corefixture.DropRPCResponse(t, readGate, func(method string) bool {
		return method == "session/create" && drop.Swap(false)
	}, func() { holdReads.Store(true) })
	type promptExchange struct {
		params, response json.RawMessage
	}
	var exchangeMu sync.Mutex
	var exchanges []promptExchange
	var dropPrompt atomic.Bool
	dropPrompt.Store(loseReceipt)
	promptDropped := make(chan struct{})
	proxy = corefixture.ProxyRPCWithResponses(t, proxy, func(method string, _ json.RawMessage, _ func()) bool {
		return method == "session/prompt" && dropPrompt.Swap(false)
	}, func() { close(promptDropped) }, func(method string, params, response json.RawMessage) {
		if method == "session/prompt" {
			exchangeMu.Lock()
			exchanges = append(exchanges, promptExchange{params, response})
			exchangeMu.Unlock()
		}
	})
	fixture, _ := routerClaudeFixture(t, proxy, workspace)
	var startEnv []string
	gate := t.TempDir()
	if loseReceipt {
		startEnv = []string{"SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR=" + gate}
	}
	process := fixture.Start(startEnv...)
	if loseReceipt {
		t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	}
	binding := corefixture.WaitBinding(t, process, "router", "", "pending")
	require.Eventually(t, holdReads.Load, 10*time.Second, 50*time.Millisecond)
	ref := resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name}
	var original rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&original)(mass.GetSessionV7(t.Context(), ref)))
	require.Empty(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+binding.ID).SessionID)
	require.NoFileExists(t, filepath.Join(project, original.Status.Agent.SessionID+".jsonl"))
	stopRouterRuntime(t, mass, binding)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-first-ready"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	require.Empty(t, routerEventSessions(t, native, waiting.EventID))
	holdReads.Store(false)
	replacement := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, binding.Generation+1, replacement.Generation)
	require.Equal(t, binding.ID, replacement.PreviousSessionBindingID)
	require.NotEqual(t, original.Status.Agent.SessionID, replacement.SessionID)
	retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+binding.ID)
	require.Equal(t, "revoked", retired.State)
	require.Equal(t, original.Metadata.Namespace+"/"+original.Metadata.Name, retired.Namespace+"/"+retired.Name)
	require.Equal(t, original.Status.Agent.SessionID, retired.SessionID)
	require.NotNil(t, retired.Close)
	require.Equal(t, resource.SessionReasonRecoveryMissing, retired.Close.Method)
	replacementRef := rpcwire.SessionRefV7{Namespace: replacement.Namespace, Name: replacement.Name}
	require.NotEqual(t, ref.Namespace+"/"+ref.Name, replacementRef.Namespace+"/"+replacementRef.Name)
	assertExchanges := func(count int) string {
		t.Helper()
		exchangeMu.Lock()
		defer exchangeMu.Unlock()
		require.Len(t, exchanges, count)
		var firstPromptID string
		for _, exchange := range exchanges {
			var request struct {
				Ref          rpcwire.SessionRefV7       `json:"sessionRef"`
				PromptID     string                     `json:"promptId"`
				Precondition rpcwire.PromptPrecondition `json:"precondition"`
			}
			var response struct {
				Result *rpcwire.PromptReceipt `json:"result"`
				Error  json.RawMessage        `json:"error"`
			}
			require.NoError(t, json.Unmarshal(exchange.params, &request))
			require.NoError(t, json.Unmarshal(exchange.response, &response))
			require.Equal(t, replacementRef, request.Ref)
			require.Equal(t, rpcwire.PromptPrecondition{
				Namespace: replacement.Namespace, Name: replacement.Name,
				Agent: rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: replacement.RuntimeRef}, SessionID: replacement.SessionID},
			}, request.Precondition)
			require.Contains(t, string(exchange.params), waiting.EventID)
			require.Empty(t, response.Error)
			require.NotNil(t, response.Result)
			require.NotEmpty(t, request.PromptID)
			require.Equal(t, request.PromptID, response.Result.PromptID)
			require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}, response.Result.Evidence)
			if firstPromptID == "" {
				firstPromptID = request.PromptID
			}
			require.Equal(t, firstPromptID, request.PromptID)
		}
		return firstPromptID
	}
	require.Eventually(t, func() bool {
		return slices.Equal(routerEventSessions(t, native, waiting.EventID), []string{replacement.SessionID})
	}, 10*time.Second, 50*time.Millisecond)
	expectedExchanges := 1
	if loseReceipt {
		select {
		case <-promptDropped:
		case <-time.After(10 * time.Second):
			t.Fatal("MASS did not return a successful Prompt receipt to drop")
		}
		waitWorkGate(t, gate, "internal_event_before_settlement")
		firstPromptID := assertExchanges(1)
		require.Empty(t, waitInternalEvent(t, fixture, waiting.EventID, "dispatching").SentAt)
		process.Stop(t, true)
		process = fixture.Start()
		reopened := corefixture.WaitBinding(t, process, "router", "", "ready")
		require.Equal(t, replacement.ID, reopened.ID)
		require.Equal(t, firstPromptID, requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, replacement))
		require.Equal(t, firstPromptID, requirePromptRetrySettlement(t, issueRecoveryDB(t, fixture), waiting.EventID, replacement))
		expectedExchanges = 2
	}
	promptID := requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, replacement)
	require.Equal(t, promptID, assertExchanges(expectedExchanges))
	process.Stop(t, false)
	process = fixture.Start()
	reopened := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, replacement.ID, reopened.ID)
	require.Equal(t, promptID, requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, replacement))
	require.Equal(t, promptID, assertExchanges(expectedExchanges))
	require.NoFileExists(t, filepath.Join(project, original.Status.Agent.SessionID+".jsonl"))
}

func TestRouterPreparationRechecksRecoveryEvidenceAfterRestart(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name    string
		restore bool
	}{
		{name: "restored transcript", restore: true},
		{name: "still missing transcript"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
			var holdResume atomic.Bool
			proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
				return "conflict", runtime.ResumeReasonRuntimeUnavailable, method == "session/resume" && holdResume.Load()
			}, nil)
			fixture, _ := routerClaudeFixture(t, proxy, workspace)
			process := fixture.Start()
			original := corefixture.WaitBinding(t, process, "router", "", "ready")
			delivered := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-restart"))
			requireClaudeRouterDispatch(t, fixture, native, delivered.EventID, original)
			transcript := filepath.Join(project, massNativeID(t, mass, original.SessionID)+".jsonl")
			require.Eventually(t, func() bool {
				_, err := os.Stat(transcript)
				return err == nil
			}, 5*time.Second, 25*time.Millisecond)
			process.Stop(t, false)
			stopRouterRuntime(t, mass, original)
			require.NoError(t, os.Rename(transcript, transcript+".saved"))
			ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
			var stale rpcwire.SessionV7
			var missing *runtime.OperationError
			require.ErrorAs(t, rpcfixture.DiscardResult(mass.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})), &missing)
			require.Equal(t, "conflict", missing.Code)
			require.Equal(t, resource.SessionReasonRecoveryMissing, missing.Reason)
			require.NoError(t, rpcfixture.SaveResult(&stale)(mass.GetSessionV7(t.Context(), ref)))
			require.Equal(t, resource.SessionReasonRecoveryMissing, stale.Status.Reason)
			require.False(t, stale.Spec.DisableNativeEvents)
			raw, err := os.ReadFile(fixture.Config)
			require.NoError(t, err)
			restartConfig := strings.Replace(string(raw), "  router:\n", "  router:\n    disableNativeEvents: true\n", 1)
			require.NotEqual(t, string(raw), restartConfig)
			if scenario.restore {
				conflict := strings.Replace(restartConfig, "    model: router-model\n", "    model: conflicting-model\n", 1)
				require.NotEqual(t, restartConfig, conflict)
				corefixture.WriteFile(t, fixture.Config, conflict)
				fixture.Fails("sessions configuration differs from persisted Router binding")
				require.NoError(t, os.Rename(transcript+".saved", transcript))
			}

			holdResume.Store(true)
			corefixture.WriteFile(t, fixture.Config, restartConfig)
			process = fixture.Start()
			var waitingBinding sessionpkg.SessionBinding
			require.Eventually(t, func() bool {
				waitingBinding = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				return waitingBinding.LastError != "" || waitingBinding.State == "revoked"
			}, 8*time.Second, 50*time.Millisecond)
			require.Equal(t, "pending", waitingBinding.State)
			require.Equal(t, "session_prepare_resume_conflict:"+runtime.ResumeReasonRuntimeUnavailable, waitingBinding.LastError)
			require.Len(t, corefixture.Bindings(t, process), 1)
			waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-after-restart"))
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")

			holdResume.Store(false)
			ready := corefixture.WaitBinding(t, process, "router", "", "ready")
			var active rpcwire.SessionV7
			require.NoError(t, rpcfixture.SaveResult(&active)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: ready.Namespace, Name: ready.Name})))
			require.Equal(t, !scenario.restore, active.Spec.DisableNativeEvents)
			if scenario.restore {
				require.Equal(t, original.ID, ready.ID)
				require.Equal(t, original.SessionID, ready.SessionID)
				require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
				require.Len(t, corefixture.Bindings(t, process), 1)
			} else {
				require.Equal(t, original.ID, ready.PreviousSessionBindingID)
				require.Equal(t, original.Generation+1, ready.Generation)
				require.NotEqual(t, original.SessionID, ready.SessionID)
				require.Len(t, corefixture.Bindings(t, process), 2)
				retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				require.Equal(t, "revoked", retired.State)
				require.NotNil(t, retired.Close)
				var released rpcwire.SessionV7
				require.NoError(t, rpcfixture.SaveResult(&released)(mass.GetSessionV7(t.Context(), ref)))
				require.Equal(t, original.Namespace+"/"+original.Name, released.Metadata.Namespace+"/"+released.Metadata.Name)
				require.Equal(t, "offline", string(released.Status.State))
				require.Equal(t, resource.SessionReasonRecoveryMissing, released.Status.Reason)
				require.False(t, released.Spec.DisableNativeEvents)
				require.Equal(t, released.Metadata.ResourceVersion, retired.Close.ResourceVersion)
				require.NotEqual(t, stale.Metadata.ResourceVersion, retired.Close.ResourceVersion)
			}
			requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, ready)
			corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
			require.Equal(t, []string{massNativeID(t, mass, ready.SessionID)}, routerEventSessions(t, native, waiting.EventID))
			require.Equal(t, []string{massNativeID(t, mass, original.SessionID)}, routerEventSessions(t, native, delivered.EventID))
		})
	}
}

func TestRouterDecidedDuringUnsettledDispatchSurvivesRestart(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, _, massData, _, stopMASS := nativeProcessFixture(t, peer)
	gate := t.TempDir()
	const stage = "internal_event_before_settlement"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	source := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("decided-in-flight"))
	call := peer.next(t, "turn/start")
	decodeInternalBatch(t, call, source.EventID)
	call.answer <- nativeSubmitAnswer{complete: true}
	waitWorkGate(t, gate, stage)
	corefixture.Decide(t, p, corefixture.RoleToken(t, f, router), routing.RouteRequest{
		OperationID: "decide-in-flight", Reason: "No action required",
		MessageIDs: []string{source.MessageID}, RequestEventIDs: map[string]string{source.MessageID: source.EventID},
	})
	corefixture.WaitRouteStatus(t, p, source.EventID, "dispatching")
	p.Stop(t, true)
	require.NoError(t, stopMASS(syscall.SIGTERM))
	peer.mass, _ = configureNativeMASS(t, f, config, massData)
	p = f.Start()
	next := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-decision"))
	call = peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
	decodeInternalBatch(t, call, next.EventID)
	call.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, next.EventID, "sent")
	corefixture.WaitRouteStatus(t, p, source.EventID, "superseded")
	peer.quiet(t, 300*time.Millisecond)
}

func TestRouterPreparationRetainsUnknownInput(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		replace bool
	}{{name: "same verified target"}, {name: "replacement", replace: true}} {
		t.Run(scenario.name, func(t *testing.T) {
			endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
			var drop atomic.Bool
			drop.Store(true)
			dropped := make(chan struct{}, 1)
			proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
				return method == "session/prompt" && drop.Swap(false)
			}, func() { dropped <- struct{}{} })
			fixture, operatorFile := routerClaudeFixture(t, proxy, workspace)
			gate := t.TempDir()
			process := fixture.Start("SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+gate)
			t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
			original := corefixture.WaitBinding(t, process, "router", "", "ready")
			unknown := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-unknown-input"))
			select {
			case <-dropped:
			case <-time.After(10 * time.Second):
				t.Fatal("MASS did not return an input receipt to drop")
			}
			waitWorkGate(t, gate, "internal_event_before_settlement")
			lost := corefixture.WaitRouteStatus(t, process, unknown.EventID, "dispatching")
			if !scenario.replace {
				process.Stop(t, true)
				process = fixture.Start()
				ready := corefixture.WaitBinding(t, process, "router", "", "ready")
				require.Equal(t, original.ID, ready.ID)
				requireClaudeRouterDispatch(t, fixture, native, unknown.EventID, original)
				requirePromptRetrySettlement(t, issueRecoveryDB(t, fixture), unknown.EventID, original)
				require.Len(t, corefixture.Bindings(t, process), 1)
				process.Stop(t, true)
				process = fixture.Start()
				require.Equal(t, original.ID, corefixture.WaitBinding(t, process, "router", "", "ready").ID)
				requireClaudeRouterDispatch(t, fixture, native, unknown.EventID, original)
				return
			}
			waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-behind-unknown"))
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
			process.Stop(t, true)
			stopRouterRuntime(t, mass, original)
			require.NoError(t, os.Remove(filepath.Join(project, massNativeID(t, mass, original.SessionID)+".jsonl")))
			process = fixture.Start()
			ready := corefixture.WaitBinding(t, process, "router", "", "ready")
			require.Equal(t, original.ID, ready.PreviousSessionBindingID)
			inspection := inspectRoleBinding(t, process, operatorFile, original.ID)
			require.Equal(t, "revoked", inspection.SessionBinding.State)
			require.Equal(t, "offline", inspection.SessionState)
			lost.Status = "superseded"
			require.Equal(t, lost, corefixture.WaitRouteStatus(t, process, unknown.EventID, "superseded"))
			requireClaudeRouterDispatch(t, fixture, native, waiting.EventID, ready)
			require.Equal(t, []string{massNativeID(t, mass, original.SessionID)}, routerEventSessions(t, native, unknown.EventID))
			require.Equal(t, []string{massNativeID(t, mass, ready.SessionID)}, routerEventSessions(t, native, waiting.EventID))
			require.Len(t, corefixture.Bindings(t, process), 2)
		})
	}
}

func requireClaudeRouterDispatch(t *testing.T, fixture *corefixture.Fixture, native, eventID string, binding sessionpkg.SessionBinding) string {
	t.Helper()
	db := issueRecoveryDB(t, fixture)
	var status, promptID, target, stableKey, outcome, reason string
	var sentAt *string
	var sent, accepted *bool
	var attempts int
	require.Eventually(t, func() bool {
		err := db.QueryRowContext(t.Context(), `SELECT delivery_status, sent_at, json_array_length(attempts),
 coalesce(attempts->>'$[#-1].promptId',''), coalesce(attempts->>'$[#-1].sessionId',''),
 coalesce(attempts->>'$[#-1].sessionUid',''),
 coalesce(attempts->>'$[#-1].outcome',''), coalesce(attempts->>'$[#-1].errorReason',''),
 attempts->>'$[#-1].acceptance.sent', attempts->>'$[#-1].acceptance.nativeAccepted'
 FROM internal_events WHERE event_id=?`, eventID).Scan(&status, &sentAt, &attempts, &promptID, &target, &stableKey, &outcome, &reason, &sent, &accepted)
		require.NoError(t, err)
		return status == "sent" && len(routerEventSessions(t, native, eventID)) != 0
	}, 15*time.Second, 50*time.Millisecond)
	require.NotNil(t, sentAt)
	require.Positive(t, attempts)
	require.NotEmpty(t, promptID)
	require.Equal(t, binding.SessionID, target)
	require.Equal(t, binding.Namespace+"/"+binding.Name, stableKey)
	require.NotEqual(t, target, stableKey)
	require.Equal(t, "delivered", outcome)
	require.Empty(t, reason)
	require.Equal(t, new(true), sent)
	require.Nil(t, accepted)
	require.Equal(t, []string{binding.SessionID}, routerEventSessions(t, native, eventID))
	return promptID
}

func TestRouterPreparationResumesUnknownOwner(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	fixture, config, operatorFile, massData, _, stopMASS := nativeProcessFixture(t, peer)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	process.Stop(t, true)
	require.NoError(t, stopMASS(syscall.SIGTERM))
	peer.mass, _ = configureNativeMASS(t, fixture, config, massData)
	process = fixture.Start()
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionID, ready.SessionID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
	inspection := inspectRoleBinding(t, process, operatorFile, original.ID)
	require.Equal(t, "completed", inspection.SessionBinding.Recovery.Status)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-unconfirmed-owner"))
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ready.SessionID), call.session)
	decodeInternalBatch(t, call, waiting.EventID)
	call.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	peer.quiet(t, 400*time.Millisecond)
	require.Len(t, corefixture.Bindings(t, process), 1)
}

func TestRouterMissingIdentityAcceptsNextTask(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	f, config, _, massData, _, stopMASS := nativeProcessFixture(t, peer)
	p := f.Start()
	old := corefixture.WaitBinding(t, p, "router", "", "ready")
	oldToken := corefixture.RoleToken(t, f, old)
	issue, source := nativeWorkIssue(t, f, p, peer, startRoleMCP(t, f, old), "router-before-loss")
	decided := corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+source.MessageID)
	p.Stop(t, true)
	require.NoError(t, stopMASS(syscall.SIGTERM))
	token := strings.Repeat("R", 48)
	endpoint, mass, factory := startRecoveryMASS(t, massData, token, nil)
	peer.mass = mass
	factory.markMissing(t, mass, old)
	path := f.SeedToken("massd-router.token", token)
	corefixture.WriteFile(t, f.Config, config+fmt.Sprintf("massd:\n  endpoint: %s\n  tokenFile: %s\n", endpoint, path))
	p = f.Start()
	ready := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, old.ID, ready.PreviousSessionBindingID)
	require.NotEqual(t, old.SessionID, ready.SessionID)
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "get_trigger_message", oldToken, map[string]string{"messageId": source.MessageID})
	errorCode(t, status, data, http.StatusConflict, "stale_binding")
	recovery := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, ready.SessionID), recovery.session)
	batch := decodeInternalBatch(t, recovery)
	require.Len(t, batch, 1)
	require.Equal(t, "binding_recovered", batch[0].Kind)
	recovery.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, p, batch[0].ID, "sent")
	corefixture.WaitBinding(t, p, "issue", issue.OwnerID, "ready")
	routeNextIssueTask(t, f, p, peer, issue)
	require.Equal(t, decided, corefixture.ReadRecord[map[string]any](t, p, "trigger-messages/"+source.MessageID))
}

func TestRouterPersistentFailureBacksOffAcrossRestart(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	f, config, _, massData, _, stopMASS := nativeProcessFixture(t, peer)
	p := f.Start()
	old := corefixture.WaitBinding(t, p, "router", "", "ready")
	p.Stop(t, true)
	crashNativeMASS(t, peer, stopMASS)
	endpoint, mass, token, _ := startStandaloneMassd(t, corefixture.BuildMASSD(t), massData)
	requireUnconfirmedNativeSession(t, mass, old)
	var calls atomic.Int32
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		if method == "session/resume" {
			calls.Add(1)
			return "conflict", runtime.ResumeReasonCapacity, true
		}
		return "", "", false
	}, nil)
	path := f.SeedToken("massd-router.token", token)
	corefixture.WriteFile(t, f.Config, config+fmt.Sprintf("massd:\n  endpoint: %s\n  tokenFile: %s\n", proxy, path))
	p = f.Start()
	var current sessionpkg.SessionBinding
	require.Eventually(t, func() bool {
		current = corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+old.ID)
		return strings.Contains(current.LastError, "operator_review_required")
	}, 18*time.Second, 50*time.Millisecond)
	require.Equal(t, "pending", current.State)
	due, err := time.Parse(time.RFC3339Nano, current.NextAttemptAt)
	require.NoError(t, err)
	require.Greater(t, time.Until(due), 12*time.Second)
	count := calls.Load()
	require.Greater(t, count, int32(1))
	require.LessOrEqual(t, count, int32(7))
	p.Stop(t, true)
	p = f.Start()
	pending := corefixture.WaitBinding(t, p, "router", "", "pending")
	require.Equal(t, current.Recovery.ID, pending.Recovery.ID)
	require.Equal(t, current.NextAttemptAt, pending.NextAttemptAt)
	require.Never(t, func() bool { return calls.Load() != count }, 2300*time.Millisecond, 50*time.Millisecond)
	require.Len(t, corefixture.Bindings(t, p), 1)
}

func routerClaudeFixture(t *testing.T, endpoint, workspace string) (*corefixture.Fixture, string) {
	t.Helper()
	fixture, operatorFile := corefixture.EventFixture(t, endpoint)
	raw, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	fixtureWorkspace, err := filepath.EvalSymlinks(fixture.Dir)
	require.NoError(t, err)
	corefixture.WriteFile(t, fixture.Config, strings.Replace(string(raw), fmt.Sprintf("workspace: %q", fixtureWorkspace), fmt.Sprintf("workspace: %q", workspace), 1))
	return fixture, operatorFile
}

func stopRouterRuntime(t *testing.T, mass *client.Client, binding sessionpkg.SessionBinding) {
	t.Helper()
	var stopped resource.Runtime
	require.NoError(t, mass.StopRuntime(t.Context(), binding.RuntimeRef, &stopped))
	require.Equal(t, "stopped", stopped.Status.State)
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})))
	require.Equal(t, "offline", string(session.Status.State))
	require.Equal(t, resource.SessionReasonOwnerReleased, session.Status.Reason)
}

func routerEventSessions(t *testing.T, native, eventID string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(native, "wire.jsonl"))
	require.NoError(t, err)
	var sessions []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		var row struct {
			Method string
			Params struct {
				SessionID string
				Text      string
			}
		}
		if json.Unmarshal([]byte(line), &row) == nil && row.Method == "input" && strings.Contains(row.Params.Text, eventID) {
			sessions = append(sessions, row.Params.SessionID)
		}
	}
	return sessions
}

func TestArchivedRouterResumesOnInput(t *testing.T) {
	for _, scenario := range []string{"restart", "internal event"} {
		t.Run(scenario, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			var resumes atomic.Int32
			proxy := corefixture.ControlRPC(t, boundary.URL, nil, func(method string) {
				if method == "session/resume" {
					resumes.Add(1)
				}
			})
			fixture, _ := corefixture.EventFixture(t, proxy)
			process := fixture.Start()
			original := corefixture.WaitBinding(t, process, "router", "", "ready")
			ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
			if scenario == "restart" {
				process.Stop(t, false)
			}
			_, err := boundary.Svc.ArchiveSession(ref)
			require.NoError(t, err)
			if scenario == "restart" {
				process = fixture.Start()
			}
			waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("archived-router"))
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
			ready := corefixture.WaitBinding(t, process, "router", "", "ready")
			require.Equal(t, original.ID, ready.ID)
			require.Equal(t, original.SessionID, ready.SessionID)
			require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
			require.Len(t, corefixture.Bindings(t, process), 1)
			require.EqualValues(t, 1, resumes.Load())
			boundary.Driver.Mu.Lock()
			defer boundary.Driver.Mu.Unlock()
			inputs := boundary.Driver.Inputs[boundary.NativeID(t, original.SessionID)]
			require.Len(t, inputs, 1)
			require.Contains(t, inputs[0].Content[0].Text.Text, waiting.EventID)
		})
	}
}

func TestRouterArchiveDuringResumeWithInput(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	arrived, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var requests atomic.Int32
	proxy := corefixture.ControlRPC(t, boundary.URL, nil, func(method string) {
		if method == "session/resume" && requests.Add(1) == 1 {
			close(arrived)
			<-release
		}
	})
	fixture, _ := corefixture.EventFixture(t, proxy)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
	_, err := boundary.Svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("archive-in-flight"))
	select {
	case <-arrived:
	case <-time.After(8 * time.Second):
		t.Fatal("automatic resume did not reach the proxy")
	}
	_, err = boundary.Svc.ArchiveSession(ref)
	require.NoError(t, err)
	unblock()
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
	resumed, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, original.SessionID, resumed.Status.NativeID)
	require.Equal(t, original.Namespace+"/"+original.Name, resumed.Metadata.Namespace+"/"+resumed.Metadata.Name)
	require.False(t, resumed.Spec.Archived)
	require.EqualValues(t, 1, requests.Load())
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Len(t, boundary.Driver.Inputs[resumed.Status.NativeID], 1)
}

func TestRouterNativeArchiveResumesOnInput(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	peer.autoCompleteInputs.Store(true)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, mass, _ := startRecoveryMASS(t, t.TempDir(), "", &spec)
	fixture, _ := corefixture.EventFixture(t, endpoint)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(mass.GetSessionV7(t.Context(), ref)))
	nativeID := session.Status.Agent.SessionID
	require.NoError(t, rpcfixture.DiscardResult(mass.CloseSessionV7(t.Context(), ref, nil)))
	peer.archived.Store(nativeID, true)

	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("native-archive"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
	_, archived := peer.archived.Load(nativeID)
	require.False(t, archived)
	call := peer.next(t, "")
	require.Equal(t, nativeID, call.session)
	require.Contains(t, call.text, waiting.EventID)
	require.Empty(t, peer.calls)
	var restores []string
	for len(peer.trace) > 0 {
		if method := <-peer.trace; method == "thread/unarchive" || method == "thread/resume" {
			restores = append(restores, method)
		}
	}
	require.Equal(t, []string{"thread/unarchive", "thread/resume"}, restores)
}

func TestV7ArchivedRouterPromptRecovery(t *testing.T) {
	for _, lostMethod := range []string{"session/resume", "session/prompt"} {
		t.Run(lostMethod, func(t *testing.T) {
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			replied, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var armed atomic.Bool
			var promptCalls atomic.Int32
			proxy := corefixture.DropRPCResponse(t, boundary.URL, func(method string) bool {
				if method == "session/prompt" {
					promptCalls.Add(1)
				}
				return method == lostMethod && armed.Swap(false)
			}, func() {
				close(replied)
				<-release
			})
			f, _ := corefixture.EventFixture(t, proxy)
			p := f.Start()
			original := corefixture.WaitBinding(t, p, "router", "", "ready")
			ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
			archived, err := boundary.Svc.ArchiveSession(ref)
			require.NoError(t, err)
			armed.Store(true)
			input := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("restart-after-"+strings.TrimPrefix(lostMethod, "session/")))
			select {
			case <-replied:
			case <-time.After(10 * time.Second):
				t.Fatal("missing dropped response")
			}
			nativeID := archived.Status.NativeID
			if lostMethod == "session/resume" {
				require.Zero(t, reconciliationDeliveryCount(boundary.Driver, nativeID, input.EventID))
				require.Zero(t, promptCalls.Load())
			} else {
				require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, nativeID, input.EventID))
			}
			p.Stop(t, true)
			unblock()
			require.Empty(t, waitInternalEvent(t, f, input.EventID, "dispatching").SentAt)

			p = f.Start()
			corefixture.WaitRouteStatus(t, p, input.EventID, "sent")
			ready := corefixture.WaitBinding(t, p, "router", "", "ready")
			require.Equal(t, original.ID, ready.ID)
			require.Equal(t, original.SessionID, ready.SessionID)
			require.Equal(t, original.Generation, ready.Generation)
			require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, nativeID, input.EventID))
			require.GreaterOrEqual(t, promptCalls.Load(), int32(1))
			db := issueRecoveryDB(t, f)
			var first, last, outcome string
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT attempts->>'$[0].promptId',
 attempts->>'$[#-1].promptId',attempts->>'$[#-1].outcome' FROM internal_events WHERE event_id=?`, input.EventID).Scan(&first, &last, &outcome))
			require.NotEmpty(t, first)
			require.Equal(t, first, last)
			require.Equal(t, "delivered", outcome)
			t.Logf("%s response discarded, Core restarted, prompt RPCs=%d native dispatches=%d", lostMethod, promptCalls.Load(), reconciliationDeliveryCount(boundary.Driver, nativeID, input.EventID))
		})
	}
}

func TestArchivedRouterRecoveryDeadlineStartsOnInput(t *testing.T) {
	for _, scenario := range []string{"idle", "read-outage", "first-read-outage", "capacity-timeout"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			testArchivedRouterRecoveryDeadline(t, scenario)
		})
	}
}

func testArchivedRouterRecoveryDeadline(t *testing.T, scenario string) {
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "codex")
	boundary.Driver.AllowResume = true
	var attempts atomic.Int32
	var unavailable, failReads atomic.Bool
	var failures atomic.Int32
	unavailable.Store(true)
	proxy := corefixture.ControlRPC(t, boundary.URL, func(method string) (string, string, bool) {
		if method == "session/get" && failReads.Load() {
			failures.Add(1)
			return "unavailable", "", true
		}
		if method == "session/resume" {
			attempts.Add(1)
			return "conflict", runtime.ResumeReasonCapacity, unavailable.Load()
		}
		return "", "", false
	}, nil)
	f, _ := corefixture.EventFixture(t, proxy)
	p := f.Start()
	b := corefixture.WaitBinding(t, p, "router", "", "ready")
	p.Stop(t, false)
	archived, err := boundary.Svc.ArchiveSession(resource.SessionRef{Namespace: b.Namespace, Name: b.Name})
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonOwnerReleased, archived.Status.Reason)
	failReads.Store(scenario == "first-read-outage")
	p = f.Start()
	read := func() sessionpkg.SessionBinding {
		return corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+b.ID)
	}
	if !failReads.Load() {
		require.Eventually(t, func() bool { return read().LastError == "session_archived" }, 5*time.Second, 50*time.Millisecond)
	}
	if scenario == "read-outage" || scenario == "first-read-outage" {
		failReads.Store(true)
		require.Eventually(t, func() bool {
			return read().LastError == "session_prepare_read_unavailable"
		}, 5*time.Second, 50*time.Millisecond)
	}
	if scenario != "capacity-timeout" {
		time.Sleep(13 * time.Second)
	}
	before := read()
	require.NotNil(t, before.Recovery)
	require.Empty(t, before.Recovery.ResumeStartedAt)
	if failReads.Load() {
		require.Greater(t, failures.Load(), int32(1))
	}
	require.Zero(t, attempts.Load())
	submitted := time.Now()
	input := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("after-long-archive"))
	failReads.Store(false)
	var pending sessionpkg.SessionBinding
	require.Eventually(t, func() bool {
		pending = read()
		return pending.State == "revoked" || pending.Recovery != nil && pending.Recovery.Resume != nil && pending.Recovery.Resume.Classification == "temporarily_unavailable"
	}, 6*time.Second, 25*time.Millisecond)
	require.Equal(t, "pending", pending.State)
	require.Equal(t, b.Namespace+"/"+b.Name, pending.Namespace+"/"+pending.Name)
	require.Equal(t, before.Recovery.CreatedAt, pending.Recovery.CreatedAt)
	started, err := time.Parse(time.RFC3339Nano, pending.Recovery.ResumeStartedAt)
	require.NoError(t, err)
	require.False(t, started.Before(submitted))
	require.NotContains(t, pending.LastError, "operator_review_required")
	p.Stop(t, false)
	unavailable.Store(scenario == "capacity-timeout")
	p = f.Start()
	if scenario == "capacity-timeout" {
		var retired sessionpkg.SessionBinding
		require.Eventually(t, func() bool {
			retired = read()
			return retired.State == "revoked"
		}, 20*time.Second, 50*time.Millisecond)
		require.Equal(t, pending.Recovery.ResumeStartedAt, retired.Recovery.ResumeStartedAt)
		require.Equal(t, pending.Recovery.ID, retired.Recovery.ID)
		closed, err := time.Parse(time.RFC3339Nano, retired.Close.At)
		require.NoError(t, err)
		require.GreaterOrEqual(t, closed.Sub(started), 12*time.Second)
		require.Equal(t, resource.SessionReasonOwnerReleased, retired.Close.Method)
		require.Greater(t, attempts.Load(), int32(1))
		corefixture.WaitRouteStatus(t, p, input.EventID, "sent")
		ready := corefixture.WaitBinding(t, p, "router", "", "ready")
		require.Equal(t, retired.Recovery.ReplacementSessionBindingID, ready.ID)
		require.NotEqual(t, b.Namespace+"/"+b.Name, ready.Namespace+"/"+ready.Name)
		return
	}
	corefixture.WaitRouteStatus(t, p, input.EventID, "sent")
	ready := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, b.Namespace+"/"+b.Name, ready.Namespace+"/"+ready.Name)
	require.Equal(t, pending.Recovery.ID, ready.Recovery.ID)
	require.Equal(t, pending.Recovery.ResumeStartedAt, ready.Recovery.ResumeStartedAt)
	require.EqualValues(t, 2, attempts.Load())
}
