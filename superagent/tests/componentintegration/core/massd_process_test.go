package core_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	massstore "github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestStandaloneCoreRestartPreservesMASSHistory(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	_ = corefixture.BuildCoreWithGates(t)
	massdBin, relay := corefixture.BuildMASSD(t), corefixture.BuildCodexRelay(t)
	f, _ := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	saved, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	const external = "massd:\n  endpoint: ws://127.0.0.1:1\n"
	data := filepath.Join(f.Dir, "standalone-mass")
	endpoint, c, externalToken, _ := startStandaloneMassd(t, massdBin, data)
	peer.mass = c
	createNativeRuntime(t, c, relay, peer.listener.Addr().String())
	corefixture.WriteFile(t, filepath.Join(f.Dir, "external.token"), externalToken)
	corefixture.WriteFile(t, f.Config, strings.Replace(string(saved), external, "massd:\n  endpoint: "+endpoint+"\n  tokenFile: ./external.token\n", 1))

	gate := t.TempDir()
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE=internal_event_before_settlement", "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	liveCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	preview := "/apis/core/v1/session-bindings/" + router.ID
	req, err := http.NewRequestWithContext(liveCtx, http.MethodGet, p.Endpoint+preview+"/live", http.NoBody)
	require.NoError(t, err)
	httpClient := &http.Client{Timeout: 8 * time.Second}
	response, err := httpClient.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	frames := bufio.NewScanner(response.Body)
	require.True(t, frames.Scan(), "%v", frames.Err())
	require.JSONEq(t, `{"kind":"connected"}`, frames.Text())
	for _, view := range []string{"history", "live"} {
		status, head := corefixture.Request(t, http.MethodHead, p.Endpoint, preview+"/"+view, "", nil)
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, head)
	}

	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("external-mass-router"))
	first := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), first.session)
	decodeInternalBatch(t, first, receipt.EventID)
	first.answer <- nativeSubmitAnswer{workID: "external-mass-first", complete: true, final: "persisted before Core replacement"}
	waitWorkGate(t, gate, "internal_event_before_settlement")
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)
	require.True(t, frames.Scan(), "%v", frames.Err())
	var frame struct{ Kind string }
	require.NoError(t, json.Unmarshal(frames.Bytes(), &frame))
	require.Contains(t, []string{"preview", "history_changed"}, frame.Kind)
	cancel()
	// Scanner can still deliver frames it buffered before cancellation.
	for frames.Scan() {
	}
	require.ErrorIs(t, frames.Err(), context.Canceled)
	require.Eventually(t, func() bool {
		status, history := corefixture.Request(t, http.MethodGet, p.Endpoint, preview+"/history", "", nil)
		return status == http.StatusOK && bytes.Contains(history, []byte("persisted before Core replacement"))
	}, 5*time.Second, 25*time.Millisecond)

	_, err = massd.Start(t.Context(), massd.Options{DataDir: data, Transport: transport.Options{WriteTimeout: time.Second}})
	var conflict *runtime.OperationError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "data_directory_in_use", conflict.Reason)

	require.NoError(t, p.Cmd.Process.Signal(syscall.SIGTERM))
	waitCoreListenerClosed(t, p)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "released")
	p.WaitStopped(t, false)
	waitInternalEvent(t, f, receipt.EventID, "sent")
	ref := resource.SessionRef{Namespace: router.Namespace, Name: router.Name}
	var found rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&found)(c.GetSessionV7(t.Context(), ref)))
	require.Equal(t, router.SessionID, found.Status.Agent.SessionID)
	require.Equal(t, router.Namespace+"/"+router.Name, found.Metadata.Namespace+"/"+found.Metadata.Name)
	p = f.Start()
	rebound := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, rebound.ID)
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.Namespace+"/"+router.Name, rebound.Namespace+"/"+rebound.Name)
	require.Equal(t, bindingProfile(router), bindingProfile(rebound))
	peer.quiet(t, 300*time.Millisecond)
	status, history := corefixture.Request(t, http.MethodGet, p.Endpoint, preview+"/history", "", nil)
	require.Equal(t, http.StatusOK, status, string(history))
	require.Contains(t, string(history), "persisted before Core replacement")

	workspaceHistory := url.Values{
		"view": {"workspace"}, "sessionId": {router.SessionID}, "namespace": {router.Namespace},
		"name": {router.Name}, "bindingGeneration": {strconv.Itoa(router.Generation)},
	}
	readWorkspaceHistory := func(query massstore.HistoryQuery) string {
		t.Helper()
		workspaceHistory.Set("order", query.Order)
		workspaceHistory.Set("cursor", query.After)
		status, data := corefixture.Request(t, http.MethodGet, p.Endpoint, preview+"/history?"+workspaceHistory.Encode(), "", nil)
		require.Equal(t, http.StatusOK, status, string(data))
		var projected struct {
			Events      []struct{ ID string }
			ResumeAfter string
		}
		require.NoError(t, json.Unmarshal(data, &projected))
		direct, err := c.HistoryV7(t.Context(), ref, query)
		require.NoError(t, err)
		require.NotEmpty(t, projected.ResumeAfter)
		require.Equal(t, direct.ResumeAfter, projected.ResumeAfter)
		require.Len(t, projected.Events, len(direct.Events))
		for index, event := range projected.Events {
			require.Equal(t, direct.Events[index].EventID, event.ID)
		}
		return projected.ResumeAfter
	}
	checkpoint := readWorkspaceHistory(massstore.HistoryQuery{Order: massstore.HistoryOrderDesc, Limit: 50})

	receipt = corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("standalone-mass-router"))
	second := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), second.session)
	decodeInternalBatch(t, second, receipt.EventID)
	const standaloneMessage = "persisted after replacing Core"
	second.answer <- nativeSubmitAnswer{workID: "external-mass-second", complete: true, final: standaloneMessage}
	corefixture.WaitRouteStatus(t, p, receipt.EventID, "sent")
	requireBindingHistory(t, p, router.ID, standaloneMessage)
	resumed := readWorkspaceHistory(massstore.HistoryQuery{Order: massstore.HistoryOrderAsc, After: checkpoint, Limit: 50})
	require.NotEqual(t, checkpoint, resumed)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,state,body)
 SELECT 'stale-binding',role,owner_id,generation+10,created_at,'fixture-stale-binding-token','revoked',
 json_set(body,'$.id','stale-binding','$.generation',generation+10,'$.state','revoked','$.sessionUid','different-session-uid','$.retiredAt','then','$.retiredReason','replaced')
 FROM session_bindings WHERE id=?`, router.ID)
	require.NoError(t, err)
	for _, view := range []string{"history", "live"} {
		path := "/apis/core/v1/session-bindings/stale-binding/" + view
		status, body := corefixture.Request(t, http.MethodGet, p.Endpoint, path, "", nil)
		errorCode(t, status, body, http.StatusServiceUnavailable, "unavailable")
		status, body = corefixture.Request(t, http.MethodHead, p.Endpoint, path, "", nil)
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Empty(t, body)
	}
}

func TestToolContractCutover(t *testing.T) {
	const external = "massd:\n  endpoint: ws://127.0.0.1:1\n"
	peer := newNativeSubmitPeer(t)
	f, _ := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	saved, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	originalLine := "dataDir: " + f.Data + "\n"
	relay := corefixture.BuildCodexRelay(t)
	runtimeSpec := nativeSubmitRuntimeSpec(relay, peer.listener.Addr().String())
	createRuntime := func(c *client.Client) {
		var sessions rpcwire.SessionPageV7
		require.NoError(t, c.ListSessions(t.Context(), resource.SessionQuery{}, &sessions))
		require.Empty(t, sessions.Items)
		require.NoError(t, c.CreateRuntime(t.Context(), resource.Runtime{
			Metadata: resource.Metadata{Name: "agent"}, Spec: runtimeSpec,
		}, nil))
	}

	start := func(root, namespace string, fresh bool) (*corefixture.Process, *client.Client, func()) {
		f.Data = filepath.Join(root, "core")
		if fresh {
			require.NoDirExists(t, f.Data)
		}
		config := strings.Replace(string(saved), originalLine, "dataDir: "+f.Data+"\n", 1)
		config = strings.Replace(config, "sessions:\n", "sessions:\n  namespace: "+namespace+"\n", 1)
		var c *client.Client
		var stopMASS func()
		data := filepath.Join(root, "massd")
		if fresh {
			require.NoDirExists(t, data)
		}
		var endpoint, token string
		endpoint, c, token, stopMASS = startStandaloneMassd(t, corefixture.BuildMASSD(t), data)
		peer.mass = c
		if fresh {
			createRuntime(c)
		}
		tokenFile := filepath.Join(root, "massd.token")
		corefixture.WriteFile(t, tokenFile, token)
		config = strings.Replace(config, external, "massd:\n  endpoint: "+endpoint+"\n  tokenFile: "+tokenFile+"\n", 1)
		corefixture.WriteFile(t, f.Config, config)
		p := f.StartConfigured()
		f.Token = instanceToken(t, filepath.Join(f.Data, "credentials", "triggers.token"))
		return p, c, func() {
			p.Stop(t, false)
			require.NoError(t, c.Close())
			if stopMASS != nil {
				stopMASS()
			}
		}
	}

	originalRoot, newRoot := t.TempDir(), t.TempDir()
	p, c, stop := start(originalRoot, "original", true)
	original := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, "original-router", original.Namespace)
	var originalRuntime resource.Runtime
	require.NoError(t, c.GetRuntime(t.Context(), "agent", &originalRuntime))
	stop()

	p, c, stop = start(newRoot, "cutover", true)
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, "cutover-router", router.Namespace)
	require.NotEqual(t, original.ID, router.ID)
	require.NotEqual(t, original.Namespace+"/"+original.Name, router.Namespace+"/"+router.Name)
	require.NotEqual(t, original.SessionID, router.SessionID)
	require.Equal(t, 1, router.Generation)
	status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+original.ID, "", nil)
	require.Equal(t, http.StatusNotFound, status)
	err = rpcfixture.DiscardResult(c.GetSessionV7(t.Context(), resource.SessionRef{Namespace: original.Namespace, Name: original.Name}))
	var missing *runtime.OperationError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, "not_found", missing.Code)
	var newRuntime resource.Runtime
	require.NoError(t, c.GetRuntime(t.Context(), "agent", &newRuntime))
	require.NotEqual(t, originalRuntime.Metadata.UID, newRuntime.Metadata.UID)
	require.Equal(t, runtimeSpec.Tools, newRuntime.Spec.Tools)
	assertSessionProfile(t, c, peer, router, bindingProfile(router))

	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("fresh-tool-contract"))
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
	decodeInternalBatch(t, call, receipt.EventID)
	const output = "message in the new data directory"
	call.answer <- nativeSubmitAnswer{complete: true, final: output}
	corefixture.WaitRouteStatus(t, p, receipt.EventID, "sent")
	requireBindingHistory(t, p, router.ID, output)
	stop()

	p, c, stop = start(newRoot, "cutover", false)
	restarted := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, restarted.ID)
	require.Equal(t, router.Namespace+"/"+router.Name, restarted.Namespace+"/"+restarted.Name)
	require.Equal(t, router.SessionID, restarted.SessionID)
	var persisted resource.Runtime
	require.NoError(t, c.GetRuntime(t.Context(), "agent", &persisted))
	require.Equal(t, newRuntime.Metadata.UID, persisted.Metadata.UID)
	require.Equal(t, newRuntime.Spec.Tools, persisted.Spec.Tools)
	assertSessionProfile(t, c, peer, restarted, bindingProfile(router))
	requireBindingHistory(t, p, restarted.ID, output)
	require.FileExists(t, filepath.Join(originalRoot, "core", "core.sqlite"))
	stop()
}

func TestStandaloneCoreDispatchDuringShutdown(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, _, _, _, external, _ := nativeProcessFixture(t, peer)
	gate := t.TempDir()
	const stage = "after_session_input_admission"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")

	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("external-mass-shutdown"))
	waitWorkGate(t, gate, stage)
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)
	require.NoError(t, p.Cmd.Process.Signal(syscall.SIGTERM))
	waitCoreListenerClosed(t, p)
	var runtimes resource.RuntimePage
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, external.ListRuntimes(ctx, resource.RuntimeQuery{}, &runtimes))
	require.NotEmpty(t, runtimes.Items)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "released")
	const final = "native output from the dispatch admitted before shutdown"
	select {
	case call := <-peer.calls:
		require.Equal(t, "turn/start", call.method)
		require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
		decodeInternalBatch(t, call, receipt.EventID)
		call.answer <- nativeSubmitAnswer{workID: "shutdown-admitted", complete: true, final: final}
	case err := <-p.Done:
		p.Stopped = true
		t.Fatalf("Core exited with %v before native submission; event: %+v", err, internalRows(t, f, "event_id=?", receipt.EventID))
	case <-time.After(5 * time.Second):
		t.Fatal("native submission did not reach the peer during shutdown")
	}
	p.WaitStopped(t, false)
	require.NotEmpty(t, waitInternalEvent(t, f, receipt.EventID, "sent").SentAt)
	p = f.Start()
	rebound := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.Namespace+"/"+router.Name, rebound.Namespace+"/"+rebound.Name)
	requireBindingHistory(t, p, rebound.ID, final)
	peer.quiet(t, 300*time.Millisecond)
}

func TestStandaloneCoreRestartAfterLostSettlement(t *testing.T) {
	t.Run("core-only", func(t *testing.T) { testStandaloneCoreRestartAfterLostSettlement(t, false) })
	t.Run("core-and-massd", func(t *testing.T) { testStandaloneCoreRestartAfterLostSettlement(t, true) })
}

func testStandaloneCoreRestartAfterLostSettlement(t *testing.T, restartMASS bool) {
	t.Helper()
	peer := newNativeSubmitPeer(t)
	f, config, _, data, _, stopMASS := nativeProcessFixture(t, peer)
	gate := t.TempDir()
	const stage = "internal_event_before_settlement"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	nativeID := peer.nativeID(t, router.SessionID)
	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("external-mass-crash"))
	first := peer.next(t, "turn/start")
	require.Equal(t, nativeID, first.session)
	decodeInternalBatch(t, first, receipt.EventID)
	const original = "native output before Core settlement"
	firstAccepted := time.Now()
	first.answer <- nativeSubmitAnswer{workID: "before-crash", complete: true, final: original}
	waitWorkGate(t, gate, stage)
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)
	requireBindingHistory(t, p, router.ID, original)
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, true)
	if restartMASS {
		crashNativeMASS(t, peer, stopMASS)
		mass, _ := configureNativeMASS(t, f, config, data)
		requireUnconfirmedNativeSession(t, mass, router)
		peer.mass = mass
	}
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)

	p = f.Start()
	rebound := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, rebound.ID)
	require.Equal(t, router.Generation, rebound.Generation)
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.Namespace+"/"+router.Name, rebound.Namespace+"/"+rebound.Name)
	require.Equal(t, nativeID, peer.nativeID(t, rebound.SessionID))
	db := issueRecoveryDB(t, f)
	if restartMASS {
		require.True(t, rebound.PreviousOwnerUnknown)
		second := peer.next(t, "turn/start")
		require.Equal(t, nativeID, second.session)
		decodeInternalBatch(t, second, receipt.EventID)
		require.Equal(t, first.blocks, second.blocks)
		rows := internalRows(t, f, "event_id=?", receipt.EventID)
		require.Len(t, rows, 1)
		require.Equal(t, "dispatching", rows[0].Status)
		require.Empty(t, rows[0].SentAt, "a retry without a native response is not sent")
		second.answer <- nativeSubmitAnswer{workID: "after-crash", complete: true}
	}
	require.NotEmpty(t, waitInternalEvent(t, f, receipt.EventID, "sent").SentAt)
	promptID := requirePromptRetrySettlement(t, db, receipt.EventID, router)
	if !restartMASS {
		require.Less(t, time.Since(firstAccepted), 5*time.Minute, "Core-only retry must exercise the live MASS cache")
	}
	requireBindingHistory(t, p, rebound.ID, original)
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, false)

	p = f.Start()
	rebound = corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.Namespace+"/"+router.Name, rebound.Namespace+"/"+rebound.Name)
	require.NotEmpty(t, waitInternalEvent(t, f, receipt.EventID, "sent").SentAt)
	require.Equal(t, promptID, requirePromptRetrySettlement(t, db, receipt.EventID, router))
	requireBindingHistory(t, p, rebound.ID, original)
	peer.quiet(t, 400*time.Millisecond)
	t.Logf("Settled retry of Prompt %s on %s generation %d (massd restarted: %t)", promptID, nativeID, router.Generation, restartMASS)
}

func requirePromptRetrySettlement(t *testing.T, db *sql.DB, eventID string, target sessionpkg.SessionBinding) string {
	t.Helper()
	var attempts, generation int
	var outcome, promptID, originalPromptID, bindingID, sessionID, stableKey string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT json_array_length(attempts),
 attempts->>'$[#-1].outcome',attempts->>'$[#-1].promptId',attempts->>'$[0].promptId',attempts->>'$[#-1].bindingId',
 attempts->>'$[#-1].sessionId',attempts->>'$[#-1].sessionUid',attempts->>'$[#-1].bindingGeneration'
 FROM internal_events WHERE event_id=?`, eventID).Scan(&attempts, &outcome, &promptID, &originalPromptID, &bindingID, &sessionID, &stableKey, &generation))
	require.GreaterOrEqual(t, attempts, 2)
	require.Equal(t, "delivered", outcome)
	require.NotEmpty(t, promptID)
	require.Equal(t, originalPromptID, promptID)
	require.Equal(t, target.ID, bindingID)
	require.Equal(t, target.SessionID, sessionID)
	require.Equal(t, target.Namespace+"/"+target.Name, stableKey)
	require.Positive(t, generation)
	require.Equal(t, target.Generation, generation)
	return promptID
}

func nativeProcessFixture(t *testing.T, peer *nativeSubmitPeer) (*corefixture.Fixture, string, string, string, *client.Client, func(syscall.Signal) error) {
	t.Helper()
	f, operator := corefixture.EventFixture(t, corefixture.UnavailableFixtureMassd)
	raw, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	base := strings.Replace(string(raw), "massd:\n  endpoint: "+corefixture.UnavailableFixtureMassd+"\n", "", 1)
	data := filepath.Join(f.Dir, "standalone-mass")
	rpc, stop := configureNativeMASS(t, f, base, data)
	peer.mass = rpc
	createNativeRuntime(t, rpc, corefixture.BuildCodexRelay(t), peer.listener.Addr().String())
	return f, base, operator, data, rpc, stop
}

func configureNativeMASS(t *testing.T, f *corefixture.Fixture, base, data string) (*client.Client, func(syscall.Signal) error) {
	t.Helper()
	endpoint, rpc, token, stop := launchStandaloneMassd(t, corefixture.BuildMASSD(t), data)
	corefixture.WriteFile(t, filepath.Join(f.Dir, "external.token"), token)
	corefixture.WriteFile(t, f.Config, base+"massd:\n  endpoint: "+endpoint+"\n  tokenFile: ./external.token\n")
	return rpc, stop
}

func crashNativeMASS(t *testing.T, peer *nativeSubmitPeer, stop func(syscall.Signal) error) {
	t.Helper()
	require.NoError(t, stop(syscall.SIGKILL))
	require.Eventually(t, func() bool {
		released := true
		peer.active.Range(func(_, _ any) bool {
			released = false
			return false
		})
		return released
	}, 5*time.Second, 20*time.Millisecond, "native relay connections survived MASS SIGKILL and Wait")
}

func requireUnconfirmedNativeSession(t *testing.T, mass *client.Client, binding sessionpkg.SessionBinding) {
	t.Helper()
	var observed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&observed)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})))
	require.Equal(t, binding.SessionID, observed.Status.Agent.SessionID)
	require.Equal(t, binding.Name, observed.Metadata.Name)
	require.Equal(t, binding.Namespace, observed.Metadata.Namespace)
	require.Equal(t, events.Unknown, observed.Status.State)
	require.Equal(t, "state_unconfirmed_after_restart", observed.Status.Reason)
}

func requireBindingHistory(t *testing.T, p *corefixture.Process, bindingID string, messages ...string) {
	t.Helper()
	path := "/apis/core/v1/session-bindings/" + bindingID + "/history"
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		status, history := corefixture.Request(t, http.MethodGet, p.Endpoint, path, "", nil)
		assert.Equal(collect, http.StatusOK, status, string(history))
		for _, message := range messages {
			assert.Contains(collect, string(history), message)
		}
	}, 5*time.Second, 25*time.Millisecond)
}

func waitCoreListenerClosed(t *testing.T, p *corefixture.Process) {
	t.Helper()
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	require.Eventually(t, func() bool {
		conn, err := dialer.DialContext(t.Context(), "tcp", strings.TrimPrefix(p.Endpoint, "http://"))
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	}, 5*time.Second, 25*time.Millisecond)
}

func createNativeRuntime(t *testing.T, rpc *client.Client, relay, addr string) {
	t.Helper()
	require.NoError(t, rpc.CreateRuntime(t.Context(), resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"}, Spec: nativeSubmitRuntimeSpec(relay, addr),
	}, nil))
}

func startStandaloneMassd(t *testing.T, binary, data string) (string, *client.Client, string, func()) {
	t.Helper()
	endpoint, rpc, token, stop := launchStandaloneMassd(t, binary, data)
	return endpoint, rpc, token, func() {
		t.Helper()
		require.NoError(t, stop(syscall.SIGTERM))
	}
}

func launchStandaloneMassd(t *testing.T, binary, data string) (string, *client.Client, string, func(syscall.Signal) error) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "massd.yaml")
	token := strings.Repeat("E", 48)
	tokenFile := filepath.Join(dir, "massd.token")
	corefixture.WriteFile(t, tokenFile, token)
	corefixture.WriteFile(t, cfg, "{}")
	command := exec.CommandContext(context.WithoutCancel(t.Context()), binary, "--config", cfg, "--data", data, "--listen", "127.0.0.1:0", "--token-file", tokenFile)
	command.WaitDelay = 2 * time.Second
	command.Env = []string{"HOME=" + dir, "PATH=" + dir, corefixture.RaceEnv()}
	stdout, err := command.StdoutPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	require.NoError(t, command.Start())
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	var stopOnce sync.Once
	var stopErr error
	stop := func(signal syscall.Signal) error {
		stopOnce.Do(func() {
			signalErr := command.Process.Signal(signal)
			select {
			case err := <-done:
				if signal == syscall.SIGKILL {
					exit, killed := errors.AsType[*exec.ExitError](err)
					if killed {
						status, ok := exit.ProcessState.Sys().(syscall.WaitStatus)
						killed = ok && status.Signaled() && status.Signal() == syscall.SIGKILL
					}
					if signalErr != nil {
						stopErr = fmt.Errorf("signal standalone MASS: %w", signalErr)
					}
					if !killed {
						stopErr = errors.Join(stopErr, errors.New("standalone MASS did not exit via SIGKILL"), err)
					}
				} else if err != nil {
					stopErr = fmt.Errorf("standalone MASS exited with %w\n%s", err, stderr.String())
				}
				if strings.Contains(stderr.String(), "DATA RACE") {
					stopErr = errors.Join(stopErr, errors.New("standalone MASS reported a data race"))
				}
				t.Logf("standalone MASS process released pid=%d signal=%s", command.Process.Pid, signal)
			case <-time.After(20 * time.Second):
				_ = command.Process.Kill()
				stopErr = errors.New("standalone MASS did not settle")
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					stopErr = errors.New("standalone MASS was not reaped after forced cleanup")
				}
			}
		})
		return stopErr
	}
	t.Cleanup(func() { assert.NoError(t, stop(syscall.SIGTERM)) })
	startup := make(chan string, 1)
	go func() {
		var result struct{ URL string }
		_ = json.NewDecoder(stdout).Decode(&result)
		startup <- result.URL
	}()
	var endpoint string
	select {
	case endpoint = <-startup:
		require.NotEmpty(t, endpoint)
	case <-time.After(10 * time.Second):
		t.Fatal("standalone MASS did not report readiness")
	}
	c, err := client.New(endpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return endpoint, c, token, stop
}

func TestStandaloneCoreMASSConfigAndStartupFailure(t *testing.T) {
	f := corefixture.New(t)
	withoutMASS, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	for _, config := range []string{"null", "{}", "{tokenFile: ./external.token}", "{endpoint: http://127.0.0.1}", "{embedded: {dataDir: ./other}}"} {
		corefixture.WriteFile(t, f.Config, string(withoutMASS)+"massd: "+config+"\n")
		_, err := coreserver.LoadConfig(f.Config)
		require.Error(t, err, "%q", config)
	}
	corefixture.WriteFile(t, f.Config, string(withoutMASS))
	cfg, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	require.Nil(t, cfg.Massd)
	_, err = os.Lstat(cfg.DataDir)
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{})
	require.ErrorContains(t, err, "requires a massd connection")
	_, err = os.Lstat(cfg.DataDir)
	require.ErrorIs(t, err, os.ErrNotExist)
	// A bind failure must release Core state for a subsequent start.
	cfg.Massd = &coreserver.MassdConfig{Endpoint: corefixture.UnavailableFixtureMassd}
	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()
	cfg.Listen = occupied.Addr().String()
	_, err = coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{})
	require.ErrorContains(t, err, "cannot bind listen address")
	require.NoError(t, occupied.Close())
	s, err := coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.Serve() }()
	deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Shutdown(deadline))
	require.NoError(t, <-done)
}

func TestCoreRejectsDirectoryAliases(t *testing.T) {
	for _, name := range []string{"dataDir", "massd", "credentials"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			data := filepath.Join(dir, "data")
			alias := data
			if name != "dataDir" {
				require.NoError(t, os.Mkdir(data, 0o700))
				alias = filepath.Join(data, name)
			}
			target := t.TempDir()
			require.NoError(t, os.Symlink(target, alias))
			configPath := filepath.Join(dir, "core.yaml")
			corefixture.WriteFile(t, configPath, "dataDir: data\nmassd: {endpoint: ws://127.0.0.1:1}\n")
			cfg, err := coreserver.LoadConfig(configPath)
			require.NoError(t, err)
			_, err = coreserver.StartWithContext(t.Context(), cfg, coreserver.TelemetryOptions{})
			if name == "massd" {
				var rejection *model.Error
				require.ErrorAs(t, err, &rejection)
				require.Equal(t, "invalid_argument", rejection.Code)
				require.Equal(t, "Core cannot use an existing embedded MASS data directory", rejection.Message)
			} else {
				require.ErrorContains(t, err, name)
			}
			retainedTarget, err := os.Readlink(alias)
			require.NoError(t, err)
			require.Equal(t, target, retainedTarget)
			entries, err := os.ReadDir(target)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}
