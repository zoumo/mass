package core_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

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
		current := corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
		return current.State == "pending" && current.LastError == "session_prepare_readiness_unavailable"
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
		for _, input := range boundary.Driver.Inputs[original.SessionID] {
			count += strings.Count(input.Content[0].Text.Text, `"event_id":"`+eventID+`"`)
		}
		require.Equal(t, 1, count, "deliveries for %s", eventID)
	}
}

func TestRouterPreparationRetriesUnavailableResume(t *testing.T) {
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
		_, err := os.Stat(filepath.Join(project, original.SessionID+".jsonl"))
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)
	unavailable.Store(true)
	stopRouterRuntime(t, mass, original)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-during-outage"))
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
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
	require.Equal(t, []string{ready.SessionID}, routerEventSessions(t, native, waiting.EventID))
	require.Equal(t, []string{ready.SessionID}, routerEventSessions(t, native, delivered.EventID))
}

func TestRouterPreparationDoesNotReplayDecidedRequest(t *testing.T) {
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var holdResume atomic.Bool
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonRuntimeUnavailable, method == "session/resume" && holdResume.Load()
	}, nil)
	fixture, _ := routerClaudeFixture(t, proxy, workspace)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	delivered := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-replacement"))
	corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
	transcript := filepath.Join(project, original.SessionID+".jsonl")
	require.Eventually(t, func() bool {
		_, err := os.Stat(transcript)
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)
	holdResume.Store(true)
	stopRouterRuntime(t, mass, original)
	require.NoError(t, os.Remove(transcript))

	decided := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-decided-before-delivery"))
	corefixture.WaitRouteStatus(t, process, decided.EventID, "pending")
	token := corefixture.RoleToken(t, fixture, original)
	page := corefixture.RoleWork[core.Page](t, process, token, "list_trigger_messages", map[string]string{"threadId": decided.ThreadID})
	require.True(t, slices.ContainsFunc(page.Items, func(item json.RawMessage) bool {
		return strings.Contains(string(item), fmt.Sprintf(`"id":%q`, decided.MessageID))
	}))
	decision := corefixture.Decide(t, process, token, core.RouteRequest{
		OperationID: "router-decided-before-delivery", Reason: "Already decided from source history",
		MessageIDs: []string{decided.MessageID}, RequestEventIDs: map[string]string{decided.MessageID: decided.EventID},
	})
	require.NotEmpty(t, decision.ID)
	decidedRecord := corefixture.ReadRecord[map[string]any](t, process, "trigger-messages/"+decided.MessageID)
	require.Equal(t, "ignored", decidedRecord["routing"].(map[string]any)["state"])

	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-unseen-before-replacement"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	corefixture.WaitBinding(t, process, "router", "", "pending")
	holdResume.Store(false)
	replacement := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, replacement.PreviousSessionBindingID)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	require.Equal(t, []string{replacement.SessionID}, routerEventSessions(t, native, waiting.EventID))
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
	require.Empty(t, corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+binding.ID).SessionID)
	require.NoFileExists(t, filepath.Join(project, original.Status.SessionID+".jsonl"))
	stopRouterRuntime(t, mass, core.SessionBinding{ExecutionProfile: binding.ExecutionProfile, SessionID: original.Status.SessionID})
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-first-ready"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	holdReads.Store(false)
	replacement := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, binding.Generation+1, replacement.Generation)
	require.Equal(t, binding.ID, replacement.PreviousSessionBindingID)
	require.NotEqual(t, original.Status.SessionID, replacement.SessionID)
	retired := corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+binding.ID)
	require.Equal(t, "revoked", retired.State)
	require.Equal(t, original.Metadata.UID, retired.SessionUID)
	require.Equal(t, original.Status.SessionID, retired.SessionID)
	require.NotNil(t, retired.Close)
	require.Equal(t, resource.SessionReasonRecoveryMissing, retired.Close.Method)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	require.Equal(t, []string{replacement.SessionID}, routerEventSessions(t, native, waiting.EventID))
}

func TestRouterPreparationRechecksRecoveryEvidenceAfterRestart(t *testing.T) {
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
			require.False(t, original.DisableNativeEvents)
			delivered := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-before-restart"))
			corefixture.WaitRouteStatus(t, process, delivered.EventID, "sent")
			transcript := filepath.Join(project, original.SessionID+".jsonl")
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
			var waitingBinding core.SessionBinding
			require.Eventually(t, func() bool {
				waitingBinding = corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
				return waitingBinding.LastError != "" || waitingBinding.State == "revoked"
			}, 8*time.Second, 50*time.Millisecond)
			require.Equal(t, "pending", waitingBinding.State)
			require.Equal(t, "session_prepare_resume_conflict:"+runtime.ResumeReasonRuntimeUnavailable, waitingBinding.LastError)
			require.Len(t, corefixture.Bindings(t, process), 1)
			waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-after-restart"))
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")

			holdResume.Store(false)
			ready := corefixture.WaitBinding(t, process, "router", "", "ready")
			require.Equal(t, !scenario.restore, ready.DisableNativeEvents)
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
				retired := corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
				require.Equal(t, "revoked", retired.State)
				require.False(t, retired.DisableNativeEvents)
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
			require.Equal(t, []string{ready.SessionID}, routerEventSessions(t, native, waiting.EventID))
			require.Equal(t, []string{original.SessionID}, routerEventSessions(t, native, delivered.EventID))
		})
	}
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
	require.NoError(t, os.Remove(filepath.Join(project, original.SessionID+".jsonl")))
	process = fixture.Start()
	blocked := corefixture.WaitBinding(t, process, "router", "", "blocked")
	require.Equal(t, original.ID, blocked.ID)
	require.Equal(t, "router_input_outcome_unknown", blocked.LastError)
	inspection := inspectRoleBinding(t, process, operatorFile, original.ID)
	require.Equal(t, "router_input_outcome_unknown", inspection.SessionBinding.LastError)
	require.Equal(t, "offline", inspection.SessionState)
	require.Equal(t, lost, corefixture.WaitRouteStatus(t, process, unknown.EventID, "dispatching"))
	require.Equal(t, pending, corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending"))
	require.Equal(t, []string{original.SessionID}, routerEventSessions(t, native, unknown.EventID))
	require.Empty(t, routerEventSessions(t, native, waiting.EventID))
	require.Len(t, corefixture.Bindings(t, process), 1)
}

func TestRouterPreparationRetainsUnknownOwner(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	fixture, config, operatorFile := embeddedProcessFixture(t, peer)
	corefixture.WriteFile(t, fixture.Config, config)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	process.Stop(t, true)
	process = fixture.Start()
	blocked := corefixture.WaitBinding(t, process, "router", "", "blocked")
	require.Equal(t, original.ID, blocked.ID)
	require.Equal(t, original.SessionID, blocked.SessionID)
	require.Equal(t, original.SessionUID, blocked.SessionUID)
	inspection := inspectRoleBinding(t, process, operatorFile, original.ID)
	require.Equal(t, "session_native_owner_unknown", inspection.SessionBinding.LastError)
	require.Equal(t, "unknown", inspection.SessionState)
	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("router-unconfirmed-owner"))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	peer.quiet(t, 400*time.Millisecond)
	require.Len(t, corefixture.Bindings(t, process), 1)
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

func stopRouterRuntime(t *testing.T, mass *client.Client, binding core.SessionBinding) {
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

func TestArchivedRouterWaitsForExplicitResume(t *testing.T) {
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
			var binding core.SessionBinding
			require.Eventually(t, func() bool {
				binding = corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
				return binding.LastError == "session_archived" || resumes.Load() > 0
			}, 8*time.Second, 25*time.Millisecond)
			require.Zero(t, resumes.Load())
			require.Equal(t, "pending", binding.State)
			require.NotEmpty(t, binding.NextAttemptAt)
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
			current, err := boundary.Svc.GetSession(ref)
			require.NoError(t, err)
			require.True(t, current.Spec.Archived)

			_, err = boundary.Svc.ResumeSession(t.Context(), ref)
			require.NoError(t, err)
			corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
			ready := corefixture.WaitBinding(t, process, "router", "", "ready")
			require.Equal(t, original.ID, ready.ID)
			require.Equal(t, original.SessionID, ready.SessionID)
			require.Equal(t, original.SessionUID, ready.SessionUID)
			require.Len(t, corefixture.Bindings(t, process), 1)
			require.Zero(t, resumes.Load())
			boundary.Driver.Mu.Lock()
			defer boundary.Driver.Mu.Unlock()
			require.Len(t, boundary.Driver.Inputs[original.SessionID], 1)
			require.Contains(t, boundary.Driver.Inputs[original.SessionID][0].Content[0].Text.Text, waiting.EventID)
		})
	}
}

func TestRouterArchiveWinsWhileAutomaticResumeInFlight(t *testing.T) {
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
	archived, err := boundary.Svc.ArchiveSession(ref)
	require.NoError(t, err)
	unblock()
	var binding core.SessionBinding
	require.Eventually(t, func() bool {
		binding = corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
		return binding.State == "ready" || strings.Contains(binding.LastError, "session_archived")
	}, 5*time.Second, 25*time.Millisecond)
	current, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.True(t, current.Spec.Archived)
	require.Equal(t, archived.Metadata.ResourceVersion, current.Metadata.ResourceVersion)
	require.Equal(t, "pending", binding.State)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	_, err = boundary.Svc.ResumeSession(t.Context(), ref)
	require.NoError(t, err)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionUID, ready.SessionUID)
	require.EqualValues(t, 1, requests.Load())
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	require.Len(t, boundary.Driver.Inputs[original.SessionID], 1)
}

func TestRouterNativeArchiveWaitsForExplicitResume(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	peer.autoCompleteInputs.Store(true)
	spec := nativeSubmitRuntimeSpec(corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	endpoint, mass, _ := startRecoveryMASS(t, t.TempDir(), "", &spec)
	fixture, _ := corefixture.EventFixture(t, endpoint)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	ref := resource.SessionRef{SessionID: original.SessionID}
	require.NoError(t, mass.CloseSession(t.Context(), ref, nil))
	peer.archived.Store(original.SessionID, true)

	waiting := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("native-archive"))
	var binding core.SessionBinding
	require.Eventually(t, func() bool {
		binding = corefixture.ReadRecord[core.SessionBinding](t, process, "session-bindings/"+original.ID)
		return strings.Contains(binding.LastError, "session_archived") || len(peer.calls) > 0
	}, 10*time.Second, 25*time.Millisecond)
	_, archived := peer.archived.Load(original.SessionID)
	require.True(t, archived, "automatic resume cleared native archive, business inputs=%d", len(peer.calls))
	require.Empty(t, peer.calls)
	require.Equal(t, "pending", binding.State)
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "pending")
	var current resource.Session
	require.NoError(t, mass.GetSession(t.Context(), ref, &current))
	require.False(t, current.Spec.Archived)
	require.EqualValues(t, "offline", current.Status.State)
	for len(peer.trace) > 0 {
		require.NotContains(t, []string{"thread/unarchive", "thread/resume", "turn/start", "thread/inject_items"}, <-peer.trace)
	}

	require.NoError(t, mass.ResumeSession(t.Context(), ref, nil))
	corefixture.WaitRouteStatus(t, process, waiting.EventID, "sent")
	ready := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.SessionUID, ready.SessionUID)
	_, archived = peer.archived.Load(original.SessionID)
	require.False(t, archived)
	call := peer.next(t, "")
	require.Equal(t, original.SessionID, call.session)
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
