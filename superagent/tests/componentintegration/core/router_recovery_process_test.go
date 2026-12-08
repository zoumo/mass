package core_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestRouterPreparationRetriesUnavailableResume(t *testing.T) {
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var unavailable atomic.Bool
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonRuntimeUnavailable, method == "session.resume" && unavailable.Load()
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

func TestRouterPreparationReplacesVerifiedSessionBeforeFirstReady(t *testing.T) {
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var holdReads atomic.Bool
	readGate := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "unavailable", "", method == "session.get" && holdReads.Load()
	}, nil)
	var drop atomic.Bool
	drop.Store(true)
	proxy := corefixture.DropRPCResponse(t, readGate, func(method string) bool {
		return method == "session.create" && drop.Swap(false)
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

func TestRouterPreparationRetainsUnknownInput(t *testing.T) {
	endpoint, mass, native, _, workspace, project := startClaudeBindingPeer(t)
	var drop atomic.Bool
	drop.Store(true)
	dropped := make(chan struct{}, 1)
	proxy := corefixture.DropRPCResponse(t, endpoint, func(method string) bool {
		return method == "session.prompt" && drop.Swap(false)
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
