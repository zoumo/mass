package core_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	massstore "github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestEmbeddedMASSProcessAndStandaloneHandoff(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	_ = corefixture.BuildCoreWithGates(t)
	massdBin, relay := corefixture.BuildMASSD(t), corefixture.BuildCodexRelay(t)
	f, _ := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	saved, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	const external = "massd:\n  endpoint: ws://127.0.0.1:1\n"
	data := filepath.Join(f.Data, "massd")
	corefixture.WriteFile(t, f.Config, strings.Replace(string(saved), external, "", 1))
	seedEmbeddedRuntime(t, data, relay, peer.listener.Addr().String())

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

	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("embedded-mass-router"))
	first := peer.next(t, "turn/start")
	require.Equal(t, router.SessionID, first.session)
	decodeInternalBatch(t, first, receipt.EventID)
	first.answer <- nativeSubmitAnswer{workID: "embedded-mass-first", complete: true, final: "embedded persisted message"}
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
		return status == http.StatusOK && bytes.Contains(history, []byte("embedded persisted message"))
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
	endpoint, c, externalToken, _ := startStandaloneMassd(t, massdBin, data)
	ref := resource.SessionRef{SessionID: router.SessionID}
	var found resource.Session
	require.NoError(t, c.GetSession(t.Context(), ref, &found))
	require.Equal(t, router.SessionID, found.Status.SessionID)
	require.Equal(t, router.SessionUID, found.Metadata.UID)
	corefixture.WriteFile(t, filepath.Join(f.Dir, "external.token"), externalToken)
	corefixture.WriteFile(t, f.Config, strings.Replace(string(saved), external, "massd:\n  endpoint: "+endpoint+"\n  tokenFile: ./external.token\n", 1))
	p = f.Start()
	rebound := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, rebound.ID)
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.SessionUID, rebound.SessionUID)
	require.Equal(t, router.ExecutionProfile, rebound.ExecutionProfile)
	peer.quiet(t, 300*time.Millisecond)
	status, history := corefixture.Request(t, http.MethodGet, p.Endpoint, preview+"/history", "", nil)
	require.Equal(t, http.StatusOK, status, string(history))
	require.Contains(t, string(history), "embedded persisted message")

	workspaceHistory := url.Values{
		"view": {"workspace"}, "sessionId": {router.SessionID}, "sessionUid": {router.SessionUID},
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
		var direct massstore.HistoryPage
		require.NoError(t, c.History(t.Context(), ref, query, &direct))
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
	require.Equal(t, router.SessionID, second.session)
	decodeInternalBatch(t, second, receipt.EventID)
	const standaloneMessage = "persisted after switching to standalone MASS"
	second.answer <- nativeSubmitAnswer{workID: "embedded-mass-second", complete: true, final: standaloneMessage}
	corefixture.WaitRouteStatus(t, p, receipt.EventID, "sent")
	requireBindingHistory(t, p, router.ID, standaloneMessage)
	resumed := readWorkspaceHistory(massstore.HistoryQuery{Order: massstore.HistoryOrderAsc, After: checkpoint, Limit: 50})
	require.NotEqual(t, checkpoint, resumed)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 SELECT 'stale-binding',role,owner_id,generation+10,created_at,'fixture-stale-binding-token',spec,'revoked',
 json_set(body,'$.id','stale-binding','$.state','revoked','$.sessionUid','different-session-uid')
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
	for _, mode := range []string{"embedded", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			peer := newNativeSubmitPeer(t)
			f, _ := corefixture.EventFixture(t, "ws://127.0.0.1:1")
			saved, err := os.ReadFile(f.Config)
			require.NoError(t, err)
			originalLine := "dataDir: " + f.Data + "\n"
			relay := corefixture.BuildCodexRelay(t)
			runtimeSpec := nativeSubmitRuntimeSpec(relay, peer.listener.Addr().String())
			createRuntime := func(c *client.Client) {
				var sessions resource.SessionPage
				require.NoError(t, c.ListSessions(t.Context(), resource.SessionQuery{}, &sessions))
				require.Empty(t, sessions.Items)
				require.NoError(t, c.CreateRuntime(t.Context(), resource.Runtime{
					Metadata: resource.Metadata{Name: "agent"}, Spec: runtimeSpec,
				}, nil))
			}

			start := func(root string, fresh bool) (*corefixture.Process, *client.Client, func()) {
				f.Data = filepath.Join(root, "core")
				if fresh {
					require.NoDirExists(t, f.Data)
				}
				config := strings.Replace(string(saved), originalLine, "dataDir: "+f.Data+"\n", 1)
				var c *client.Client
				var stopMASS func()
				if mode == "embedded" {
					config = strings.Replace(config, external, "", 1)
				} else {
					data := filepath.Join(root, "massd")
					if fresh {
						require.NoDirExists(t, data)
					}
					var endpoint, token string
					endpoint, c, token, stopMASS = startStandaloneMassd(t, corefixture.BuildMASSD(t), data)
					if fresh {
						createRuntime(c)
					}
					tokenFile := filepath.Join(root, "massd.token")
					corefixture.WriteFile(t, tokenFile, token)
					config = strings.Replace(config, external, "massd:\n  endpoint: "+endpoint+"\n  tokenFile: "+tokenFile+"\n", 1)
				}
				corefixture.WriteFile(t, f.Config, config)
				p := f.StartConfigured()
				f.Token = instanceToken(t, filepath.Join(f.Data, "credentials", "triggers.token"))
				if mode == "embedded" {
					token := instanceToken(t, filepath.Join(f.Data, "credentials", "admin.token"))
					c = mountedMASSClient(t, p.MASSDEndpoint, token, 8)
					if fresh {
						createRuntime(c)
					}
				}
				return p, c, func() {
					p.Stop(t, false)
					require.NoError(t, c.Close())
					if stopMASS != nil {
						stopMASS()
					}
				}
			}

			originalRoot, newRoot := t.TempDir(), t.TempDir()
			p, c, stop := start(originalRoot, true)
			original := corefixture.WaitBinding(t, p, "router", "", "ready")
			var originalRuntime resource.Runtime
			require.NoError(t, c.GetRuntime(t.Context(), "agent", &originalRuntime))
			stop()

			p, c, stop = start(newRoot, true)
			router := corefixture.WaitBinding(t, p, "router", "", "ready")
			require.NotEqual(t, original.ID, router.ID)
			require.NotEqual(t, original.SessionUID, router.SessionUID)
			require.NotEqual(t, original.SessionID, router.SessionID)
			require.Equal(t, 1, router.Generation)
			status, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/session-bindings/"+original.ID, "", nil)
			require.Equal(t, http.StatusNotFound, status)
			err = c.GetSession(t.Context(), resource.SessionRef{SessionID: original.SessionID}, nil)
			var missing *runtime.OperationError
			require.ErrorAs(t, err, &missing)
			require.Equal(t, "not_found", missing.Code)
			var newRuntime resource.Runtime
			require.NoError(t, c.GetRuntime(t.Context(), "agent", &newRuntime))
			require.NotEqual(t, originalRuntime.Metadata.UID, newRuntime.Metadata.UID)
			require.Equal(t, runtimeSpec.Tools, newRuntime.Spec.Tools)
			assertSessionProfile(t, c, peer, router, router.ExecutionProfile)

			receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("fresh-tool-contract"))
			call := peer.next(t, "turn/start")
			require.Equal(t, router.SessionID, call.session)
			decodeInternalBatch(t, call, receipt.EventID)
			const output = "message in the new data directory"
			call.answer <- nativeSubmitAnswer{complete: true, final: output}
			corefixture.WaitRouteStatus(t, p, receipt.EventID, "sent")
			requireBindingHistory(t, p, router.ID, output)
			stop()

			p, c, stop = start(newRoot, false)
			restarted := corefixture.WaitBinding(t, p, "router", "", "ready")
			require.Equal(t, router.ID, restarted.ID)
			require.Equal(t, router.SessionUID, restarted.SessionUID)
			require.Equal(t, router.SessionID, restarted.SessionID)
			var persisted resource.Runtime
			require.NoError(t, c.GetRuntime(t.Context(), "agent", &persisted))
			require.Equal(t, newRuntime.Metadata.UID, persisted.Metadata.UID)
			require.Equal(t, newRuntime.Spec.Tools, persisted.Spec.Tools)
			assertSessionProfile(t, c, peer, restarted, router.ExecutionProfile)
			requireBindingHistory(t, p, restarted.ID, output)
			require.FileExists(t, filepath.Join(originalRoot, "core", "core.sqlite"))
			stop()
		})
	}
}

func TestEmbeddedMASSDispatchDuringShutdown(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, adminFile := embeddedProcessFixture(t, peer)
	token, err := core.ReadOperatorToken(adminFile)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, config)
	gate := t.TempDir()
	const stage = "after_session_input_admission"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	mount := "ws" + strings.TrimPrefix(p.Endpoint, "http") + "/apis/massd"
	external, err := client.New(mount, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, external.Close()) })
	require.NoError(t, external.Initialize(t.Context(), nil, nil))

	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("embedded-mass-shutdown"))
	waitWorkGate(t, gate, stage)
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)
	require.NoError(t, p.Cmd.Process.Signal(syscall.SIGTERM))
	waitCoreListenerClosed(t, p)
	var runtimes []resource.Runtime
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var admission *runtime.OperationError
	require.ErrorAs(t, external.ListRuntimes(ctx, resource.RuntimeQuery{}, &runtimes), &admission)
	require.Equal(t, "not_ready", admission.Reason)
	corefixture.WriteFile(t, filepath.Join(gate, "release"), "released")
	const final = "native output from the dispatch admitted before shutdown"
	select {
	case call := <-peer.calls:
		require.Equal(t, "turn/start", call.method)
		require.Equal(t, router.SessionID, call.session)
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
	require.Equal(t, router.SessionUID, rebound.SessionUID)
	requireBindingHistory(t, p, rebound.ID, final)
	peer.quiet(t, 300*time.Millisecond)
}

func TestEmbeddedMASSRestartAfterLostSettlement(t *testing.T) {
	peer := newNativeSubmitPeer(t)
	f, config, operatorFile := embeddedProcessFixture(t, peer)
	corefixture.WriteFile(t, f.Config, config)
	gate := t.TempDir()
	const stage = "internal_event_before_settlement"
	p := f.Start("SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { corefixture.WriteFile(t, filepath.Join(gate, "release"), "released") })
	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	receipt := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("embedded-mass-crash"))
	first := peer.next(t, "turn/start")
	require.Equal(t, router.SessionID, first.session)
	decodeInternalBatch(t, first, receipt.EventID)
	const original = "native output before Core settlement"
	first.answer <- nativeSubmitAnswer{workID: "before-crash", complete: true, final: original}
	waitWorkGate(t, gate, stage)
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)
	requireBindingHistory(t, p, router.ID, original)
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, true)
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)

	p = f.Start()
	blocked := corefixture.WaitBinding(t, p, "router", "", "blocked")
	require.Equal(t, router.ID, blocked.ID)
	require.Equal(t, router.SessionID, blocked.SessionID)
	require.Equal(t, router.SessionUID, blocked.SessionUID)
	require.Equal(t, "session_native_owner_unknown", blocked.LastError)
	requireBindingHistory(t, p, blocked.ID, original)
	require.Empty(t, waitInternalEvent(t, f, receipt.EventID, "dispatching").SentAt)
	peer.quiet(t, 400*time.Millisecond)

	recovery := corefixture.RecoverRoleBinding(t, p, operatorFile, corefixture.RecoveryFor("retry-embedded-crash", "retry", router.ID))
	require.Equal(t, router.SessionID, recovery.SessionID)
	require.Equal(t, router.SessionUID, recovery.SessionUID)
	require.NotEmpty(t, recovery.ResumedResource)
	require.Empty(t, recovery.ClosedResource)
	rebound := corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.ID, rebound.ID)
	require.True(t, rebound.PreviousOwnerUnknown)
	retry := peer.next(t, "turn/start")
	require.Equal(t, first.session, retry.session)
	require.Equal(t, first.text, retry.text)
	const recovered = "native output from the recovered dispatch"
	retry.answer <- nativeSubmitAnswer{workID: "after-crash", complete: true, final: recovered}
	require.NotEmpty(t, waitInternalEvent(t, f, receipt.EventID, "sent").SentAt)
	requireBindingHistory(t, p, rebound.ID, original, recovered)
	peer.quiet(t, 300*time.Millisecond)
	p.Stop(t, false)

	p = f.Start()
	rebound = corefixture.WaitBinding(t, p, "router", "", "ready")
	require.Equal(t, router.SessionID, rebound.SessionID)
	require.Equal(t, router.SessionUID, rebound.SessionUID)
	require.NotEmpty(t, waitInternalEvent(t, f, receipt.EventID, "sent").SentAt)
	requireBindingHistory(t, p, rebound.ID, original, recovered)
	peer.quiet(t, 400*time.Millisecond)
	t.Log("Observed two native submissions of the same event on one Session, including one operator-authorized retry after the crash")
}

func embeddedProcessFixture(t *testing.T, peer *nativeSubmitPeer) (*corefixture.Fixture, string, string) {
	t.Helper()
	relay := corefixture.BuildCodexRelay(t)
	f, operatorFile := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	config, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	seedEmbeddedRuntime(t, filepath.Join(f.Data, "massd"), relay, peer.listener.Addr().String())
	return f, strings.Replace(string(config), "massd:\n  endpoint: ws://127.0.0.1:1\n", "", 1), operatorFile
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

func seedEmbeddedRuntime(t *testing.T, data, relay, addr string) {
	t.Helper()
	instance, err := massd.Start(t.Context(), massd.Options{DataDir: data, Transport: transport.Options{WriteTimeout: time.Second}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
	c, err := client.NewInProcess(instance.Handler().Connect, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	var runtimes []resource.Runtime
	require.NoError(t, c.ListRuntimes(t.Context(), resource.RuntimeQuery{}, &runtimes))
	require.Len(t, runtimes, 2)
	require.NoError(t, c.CreateRuntime(t.Context(), resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{
			"executable": relay, "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": addr}),
		}}},
	}, nil))
	require.NoError(t, c.Close())
	require.NoError(t, instance.Shutdown(t.Context()))
}

func startStandaloneMassd(t *testing.T, binary, data string) (string, *client.Client, string, func()) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "massd.yaml")
	token := strings.Repeat("E", 48)
	tokenFile := filepath.Join(dir, "massd.token")
	corefixture.WriteFile(t, tokenFile, token)
	corefixture.WriteFile(t, cfg, "{}")
	command := exec.CommandContext(context.Background(), binary, "--config", cfg, "--data", data, "--listen", "127.0.0.1:0", "--token-file", tokenFile)
	command.Env = []string{"HOME=" + dir, "PATH=" + dir}
	stdout, err := command.StdoutPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	require.NoError(t, command.Start())
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	stop := sync.OnceFunc(func() {
		_ = command.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			// A fatal assertion inside OnceFunc would panic during cleanup.
			if err != nil {
				t.Errorf("standalone MASS exited with %v\n%s", err, stderr.String())
			}
		case <-time.After(20 * time.Second):
			_ = command.Process.Kill()
			<-done
			t.Error("standalone MASS did not settle")
		}
		t.Logf("standalone MASS process released pid=%d", command.Process.Pid)
	})
	t.Cleanup(stop)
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

func TestEmbeddedMASSConfigAndStartupFailure(t *testing.T) {
	f, _ := corefixture.EventFixture(t, "ws://127.0.0.1:1")
	saved, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	const external = "massd:\n  endpoint: ws://127.0.0.1:1\n"
	embedded := strings.Replace(string(saved), external, "", 1)
	for _, config := range []string{"null", "{}", "{tokenFile: ./external.token}", "{endpoint: http://127.0.0.1}", "{embedded: {dataDir: ./other}}"} {
		corefixture.WriteFile(t, f.Config, embedded+"massd: "+config+"\n")
		_, err := core.LoadConfig(f.Config)
		require.Error(t, err, "%q", config)
	}
	corefixture.WriteFile(t, f.Config, embedded)
	cfg, err := core.LoadConfig(f.Config)
	require.NoError(t, err)
	require.Nil(t, cfg.Massd)

	// Fail after MASS prepared but before Core became ready, then reuse both stores.
	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()
	cfg.Listen = occupied.Addr().String()
	_, err = core.StartWithContext(t.Context(), cfg, core.TelemetryOptions{})
	require.ErrorContains(t, err, "cannot bind listen address")
	require.NoError(t, occupied.Close())
	s, err := core.StartWithContext(t.Context(), cfg, core.TelemetryOptions{})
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
			cfg, err := core.LoadComposeConfig(filepath.Join(dir, "stack.yaml"), strings.NewReader("dataDir: data\n"))
			require.NoError(t, err)
			_, err = core.StartWithContext(t.Context(), cfg, core.TelemetryOptions{})
			require.ErrorContains(t, err, name)
			entries, err := os.ReadDir(target)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}
