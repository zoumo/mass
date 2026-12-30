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
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type routerMissingRecoveryMaterial struct {
	transport.API
	target         atomic.Pointer[string]
	withInput      atomic.Int32
	withoutInput   atomic.Int32
	closeCalls     atomic.Int32
	closeCondition atomic.Pointer[resource.SessionClosePrecondition]
	changeUID      bool
}

func (api *routerMissingRecoveryMaterial) targeted(ref resource.SessionRef) bool {
	id := api.target.Load()
	return id != nil && ref.SessionID == *id
}

func (api *routerMissingRecoveryMaterial) GetSession(ref resource.SessionRef) (resource.Session, error) {
	current, err := api.API.GetSession(ref)
	if err == nil && api.targeted(ref) && api.changeUID && api.withInput.Load() != 0 {
		current.Metadata.UID = "different-session-uid"
	}
	return current, err
}

func (api *routerMissingRecoveryMaterial) ResumeSessionWithOptions(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (resource.SessionResumed, error) {
	if !api.targeted(ref) {
		return api.API.ResumeSessionWithOptions(ctx, ref, options)
	}
	if options.InitialInput == nil {
		api.withoutInput.Add(1)
	} else {
		api.withInput.Add(1)
	}
	return resource.SessionResumed{}, &runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonRecoveryMaterialMissing}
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
		changeUID                        bool
	}{
		{name: "replace local Codex Router", runtimeType: "codex"},
		{name: "reject changed Session UID", runtimeType: "codex", state: "blocked", reason: "session_configuration_conflict", changeUID: true},
		{name: "cannot isolate nonlocal Router", runtimeType: "fixture", state: "pending", reason: "session_writer_isolation_unconfirmed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			boundary := corefixture.NewRouteBoundaryWithRuntime(t, scenario.runtimeType)
			api := &routerMissingRecoveryMaterial{API: boundary.Svc, changeUID: scenario.changeUID}
			rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "router-missing-recovery-material"})
			require.NoError(t, err)
			upstream := httptest.NewServer(rpc)
			t.Cleanup(func() { rpc.Shutdown(); upstream.Close() })
			fixture, _ := corefixture.EventFixture(t, "ws"+strings.TrimPrefix(upstream.URL, "http")+"/jsonrpc")
			process := fixture.Start()
			original := corefixture.WaitBinding(t, process, "router", "", "ready")
			_, err = boundary.Svc.StopRuntime(t.Context(), original.RuntimeRef)
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: original.SessionID}
			unknown := boundary.MarkOwnershipUnconfirmed(t, ref, 0)
			api.target.Store(&original.SessionID)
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
				require.NotEqual(t, original.SessionUID, ready.SessionUID)
				retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				require.Equal(t, original.SessionUID, retired.SessionUID)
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
					return api.withInput.Load() > 1 || api.withoutInput.Load() != 0 || api.closeCalls.Load() != 0
				}, 2200*time.Millisecond, 50*time.Millisecond)
			}
			require.EqualValues(t, 1, api.withInput.Load())
			require.Zero(t, api.withoutInput.Load())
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
	require.Equal(t, original.Status.SessionID, router.SessionID)
	require.Equal(t, original.Metadata.UID, router.SessionUID)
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
	ref := resource.SessionRef{SessionID: original.SessionID}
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
	require.Equal(t, original.SessionUID, ready.SessionUID)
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
	corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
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
	require.Equal(t, original.SessionUID, ready.SessionUID)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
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
	corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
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
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	require.Equal(t, []string{massNativeID(t, mass, replacement.SessionID)}, routerEventSessions(t, native, waiting.EventID))
	require.Empty(t, routerEventSessions(t, native, decided.EventID))
	observation := corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, process, "internal-events/"+decided.EventID)
	require.Equal(t, "superseded", observation.Status)
	require.Equal(t, decidedRecord, corefixture.ReadRecord[map[string]any](t, process, "trigger-messages/"+decided.MessageID))
}

func TestRouterPreparationReplacesVerifiedSessionBeforeFirstReady(t *testing.T) {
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
	fixture, _ := routerClaudeFixture(t, proxy, workspace)
	process := fixture.Start()
	binding := corefixture.WaitBinding(t, process, "router", "", "pending")
	require.Eventually(t, holdReads.Load, 10*time.Second, 50*time.Millisecond)
	ref := resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name}
	var original resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &original))
	require.Empty(t, corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+binding.ID).SessionID)
	require.NoFileExists(t, filepath.Join(project, original.Status.NativeID+".jsonl"))
	stopRouterRuntime(t, mass, sessionpkg.SessionBinding{RuntimeRef: binding.RuntimeRef, SessionID: original.Status.SessionID})
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-first-ready"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	holdReads.Store(false)
	replacement := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, binding.Generation+1, replacement.Generation)
	require.Equal(t, binding.ID, replacement.PreviousSessionBindingID)
	require.NotEqual(t, original.Status.SessionID, replacement.SessionID)
	retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+binding.ID)
	require.Equal(t, "revoked", retired.State)
	require.Equal(t, original.Metadata.UID, retired.SessionUID)
	require.Equal(t, original.Status.SessionID, retired.SessionID)
	require.NotNil(t, retired.Close)
	require.Equal(t, resource.SessionReasonRecoveryMissing, retired.Close.Method)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	require.Equal(t, []string{massNativeID(t, mass, replacement.SessionID)}, routerEventSessions(t, native, waiting.EventID))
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
			corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
			transcript := filepath.Join(project, massNativeID(t, mass, original.SessionID)+".jsonl")
			require.Eventually(t, func() bool {
				_, err := os.Stat(transcript)
				return err == nil
			}, 5*time.Second, 25*time.Millisecond)
			process.Stop(t, false)
			stopRouterRuntime(t, mass, original)
			require.NoError(t, os.Rename(transcript, transcript+".saved"))
			ref := resource.SessionRef{SessionID: original.SessionID}
			var stale resource.Session
			var missing *runtime.OperationError
			require.ErrorAs(t, mass.ResumeSession(t.Context(), ref, nil), &missing)
			require.Equal(t, "conflict", missing.Code)
			require.Equal(t, resource.SessionReasonRecoveryMissing, missing.Reason)
			require.NoError(t, mass.GetSession(t.Context(), ref, &stale))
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
			var active resource.Session
			require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: ready.SessionID}, &active))
			require.Equal(t, !scenario.restore, active.Spec.DisableNativeEvents)
			if scenario.restore {
				require.Equal(t, original.ID, ready.ID)
				require.Equal(t, original.SessionID, ready.SessionID)
				require.Equal(t, original.SessionUID, ready.SessionUID)
				require.Len(t, corefixture.Bindings(t, process), 1)
			} else {
				require.Equal(t, original.ID, ready.PreviousSessionBindingID)
				require.Equal(t, original.Generation+1, ready.Generation)
				require.NotEqual(t, original.SessionID, ready.SessionID)
				require.Len(t, corefixture.Bindings(t, process), 2)
				retired := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				require.Equal(t, "revoked", retired.State)
				require.NotNil(t, retired.Close)
				var released resource.Session
				require.NoError(t, mass.GetSession(t.Context(), ref, &released))
				require.Equal(t, original.SessionUID, released.Metadata.UID)
				require.Equal(t, "offline", string(released.Status.State))
				require.Equal(t, resource.SessionReasonRecoveryMissing, released.Status.Reason)
				require.False(t, released.Spec.DisableNativeEvents)
				require.Equal(t, released.Metadata.ResourceVersion, retired.Close.ResourceVersion)
				require.NotEqual(t, stale.Metadata.ResourceVersion, retired.Close.ResourceVersion)
			}
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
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
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-behind-unknown"))
	pending := corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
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
	require.Equal(t, "pending", pending.Status)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	require.Equal(t, []string{massNativeID(t, mass, original.SessionID)}, routerEventSessions(t, native, unknown.EventID))
	require.Equal(t, []string{massNativeID(t, mass, ready.SessionID)}, routerEventSessions(t, native, waiting.EventID))
	require.Len(t, corefixture.Bindings(t, process), 2)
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
	require.Equal(t, original.SessionUID, ready.SessionUID)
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
	var session resource.Session
	require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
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
			ref := resource.SessionRef{SessionID: original.SessionID}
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
			require.Equal(t, original.SessionUID, ready.SessionUID)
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
	ref := resource.SessionRef{SessionID: original.SessionID}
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
	require.Equal(t, original.SessionUID, ready.SessionUID)
	resumed, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, original.SessionID, resumed.Status.SessionID)
	require.Equal(t, original.SessionUID, resumed.Metadata.UID)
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
	ref := resource.SessionRef{SessionID: original.SessionID}
	var session resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &session))
	nativeID := session.Status.NativeID
	require.NoError(t, mass.CloseSession(t.Context(), ref, nil))
	peer.archived.Store(nativeID, true)

	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("native-archive"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionUID, ready.SessionUID)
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

type routerRetryBoundary struct {
	transport.API
	observeIdle  func(resource.Session)
	readEvidence func(resource.SessionRef, string) (runtime.InputEvidence, error)
}

func (api routerRetryBoundary) InputEvidence(ref resource.SessionRef, id string) (runtime.InputEvidence, error) {
	return api.readEvidence(ref, id)
}

func (api routerRetryBoundary) ResumeSessionWithOptions(ctx context.Context, ref resource.SessionRef, options resource.SessionResume) (resource.SessionResumed, error) {
	resumed, err := api.API.ResumeSessionWithOptions(ctx, ref, options)
	if err == nil && options.InitialInput == nil {
		api.observeIdle(resumed.Session)
	}
	return resumed, err
}

func TestArchivedRouterReconcilesLostResumeInputAfterRestart(t *testing.T) {
	for _, scenario := range []string{"automatic-history", "operator-history", "operator-empty-history", "operator-retry-response-lost"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			testArchivedRouterLostResume(t, scenario)
		})
	}
}

func testArchivedRouterLostResume(t *testing.T, scenario string) {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	var evidenceID atomic.Pointer[string]
	api := routerRetryBoundary{API: boundary.Svc, readEvidence: func(ref resource.SessionRef, id string) (runtime.InputEvidence, error) {
		available := evidenceID.Load()
		if available == nil || *available != id {
			return runtime.InputEvidence{}, store.ErrNotFound
		}
		return boundary.Svc.InputEvidence(ref, id)
	}, observeIdle: func(session resource.Session) {
		observeFixtureIdle(t, boundary, sessionpkg.SessionBinding{
			Namespace: session.Metadata.Namespace, Name: session.Metadata.Name, SessionID: session.Status.SessionID,
		})
	}}
	rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "router-retry-boundary"})
	require.NoError(t, err)
	upstream := httptest.NewServer(rpc)
	t.Cleanup(func() { rpc.Shutdown(); upstream.Close() })
	resumed, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var resumes atomic.Int32
	proxy := corefixture.DropRPCResponse(t, "ws"+strings.TrimPrefix(upstream.URL, "http")+"/jsonrpc", func(method string) bool {
		return method == "session/resume" && resumes.Add(1) == 1
	}, func() {
		close(resumed)
		<-release
	})
	if scenario == "operator-retry-response-lost" {
		proxy = corefixture.DropRPCResponse(t, proxy, func(method string) bool { return method == "session/prompt" }, func() {})
	}
	var historyUnavailable atomic.Bool
	proxy = corefixture.ControlRPC(t, proxy, func(method string) (string, string, bool) {
		if method != "session/inputEvidence" {
			return "", "", false
		}
		if historyUnavailable.Load() {
			return "unavailable", "", true
		}
		return "", "", false
	}, nil)
	f, operatorFile := corefixture.EventFixture(t, proxy)
	p := f.Start()
	original := corefixture.WaitBinding(t, p, "router", "", "ready")
	ref := resource.SessionRef{SessionID: original.SessionID}
	_, err = boundary.Svc.ArchiveSession(ref)
	require.NoError(t, err)
	input := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("restart-after-resume"))
	select {
	case <-resumed:
	case <-time.After(10 * time.Second):
		t.Fatal("missing Resume response")
	}
	p.Stop(t, true)
	unblock()
	current, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, current.Spec.Archived)
	boundary.Driver.Mu.Lock()
	delivered := slices.Clone(boundary.Driver.Inputs[current.Status.NativeID])
	boundary.Driver.Mu.Unlock()
	require.Len(t, delivered, 1)
	require.NotEmpty(t, delivered[0].InputID)
	require.Contains(t, delivered[0].Content[0].Text.Text, input.EventID)
	p = f.Start()
	corefixture.WaitRouteStatus(t, p, input.EventID, "dispatching")
	waitForDispatchError := func(code string) {
		t.Helper()
		require.Eventually(t, func() bool {
			b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, p, "session-bindings/"+original.ID)
			return b.LastError == code
		}, 8*time.Second, 20*time.Millisecond)
	}
	waitForDispatchError("dispatch_effect_unconfirmed")
	deliveryCount := func() int {
		return reconciliationDeliveryCount(boundary.Driver, current.Status.NativeID, input.EventID)
	}
	require.Never(t, func() bool { return deliveryCount() != 1 }, 1300*time.Millisecond, 25*time.Millisecond)
	operatorRetry := scenario != "automatic-history"
	if operatorRetry {
		historyUnavailable.Store(true)
		waitForDispatchError("dispatch_history_unavailable")
	}
	if scenario == "automatic-history" || scenario == "operator-history" {
		evidenceID.Store(&delivered[0].InputID)
	}
	expectedResumes, expectedInputs := int32(1), 1
	if operatorRetry {
		operator, err := os.ReadFile(operatorFile)
		require.NoError(t, err)
		path := "/apis/core/v1/session-bindings/" + original.ID + "/recoveries"
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, data := corefixture.Request(t, http.MethodPost, p.Endpoint, path, strings.TrimSpace(string(operator)), map[string]any{
				"operationId": "review-resume", "mode": "retry", "acceptPossibleDuplicate": true, "reconciliation": "reviewed",
			})
			if status == http.StatusConflict && strings.Contains(string(data), "in flight") && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
				continue
			}
			require.Equal(t, http.StatusOK, status, "%s", data)
			var receipt sessionpkg.Recovery
			require.NoError(t, json.Unmarshal(data, &receipt))
			require.Equal(t, "completed", receipt.Status)
			require.Equal(t, original.SessionUID, receipt.SessionUID)
			break
		}
		waitForDispatchError("dispatch_history_unavailable")
		require.Equal(t, 1, deliveryCount())
		historyUnavailable.Store(false)
		expectedResumes++
		if scenario == "operator-empty-history" || scenario == "operator-retry-response-lost" {
			expectedInputs++
		}
	}
	if scenario == "operator-retry-response-lost" {
		require.Eventually(t, func() bool { return deliveryCount() == 2 }, 8*time.Second, 25*time.Millisecond)
		waitForDispatchError("dispatch_effect_unconfirmed")
		require.Never(t, func() bool { return deliveryCount() != 2 }, 1300*time.Millisecond, 25*time.Millisecond)
		boundary.Driver.Mu.Lock()
		retryID := boundary.Driver.Inputs[current.Status.NativeID][1].InputID
		boundary.Driver.Mu.Unlock()
		require.NotEmpty(t, retryID)
		require.NotEqual(t, delivered[0].InputID, retryID)
		evidenceID.Store(&retryID)
	}
	corefixture.WaitRouteStatus(t, p, input.EventID, "sent")
	ready := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, original.SessionUID, ready.SessionUID)
	require.Equal(t, original.Generation, ready.Generation)
	require.Equal(t, expectedResumes, resumes.Load())
	require.Equal(t, expectedInputs, deliveryCount())
	db := issueRecoveryDB(t, f)
	var raw string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT attempts FROM internal_events WHERE event_id=?", input.EventID).Scan(&raw))
	var attempts []struct {
		ID            string `json:"id"`
		RetryApproved bool   `json:"retryApproved"`
		ConfirmedBy   string `json:"confirmedBy"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &attempts))
	require.Len(t, attempts, expectedInputs)
	require.Equal(t, operatorRetry, attempts[0].RetryApproved)
	boundary.Driver.Mu.Lock()
	allInputs := slices.Clone(boundary.Driver.Inputs[current.Status.NativeID])
	boundary.Driver.Mu.Unlock()
	require.Len(t, allInputs, expectedInputs)
	for index, attempt := range attempts {
		require.Equal(t, allInputs[index].InputID, attempt.ID)
		want := ""
		if allowed := evidenceID.Load(); allowed != nil && *allowed == attempt.ID {
			want = "input_evidence"
		}
		require.Equal(t, want, attempt.ConfirmedBy)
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
	archived, err := boundary.Svc.ArchiveSession(resource.SessionRef{SessionID: b.SessionID})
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
	require.Equal(t, b.SessionUID, pending.SessionUID)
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
		require.NotEqual(t, b.SessionUID, ready.SessionUID)
		return
	}
	corefixture.WaitRouteStatus(t, p, input.EventID, "sent")
	ready := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, b.SessionUID, ready.SessionUID)
	require.Equal(t, pending.Recovery.ID, ready.Recovery.ID)
	require.Equal(t, pending.Recovery.ResumeStartedAt, ready.Recovery.ResumeStartedAt)
	require.EqualValues(t, 2, attempts.Load())
}
