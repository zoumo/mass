package core_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type remoteCodexStream struct {
	*websocket.Conn
	frame bytes.Reader
}

func (stream *remoteCodexStream) Read(output []byte) (int, error) {
	if stream.frame.Len() == 0 {
		_, payload, err := stream.ReadMessage()
		if err != nil {
			return 0, err
		}
		stream.frame.Reset(append(payload, '\n'))
	}
	return stream.frame.Read(output)
}

func (stream *remoteCodexStream) Write(payload []byte) (int, error) {
	if err := stream.WriteMessage(websocket.TextMessage, payload); err != nil {
		return 0, err
	}
	return len(payload), nil
}

func remoteCodexEndpoint(t *testing.T, peer *nativeSubmitPeer) string {
	t.Helper()
	var serving sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.Add(1)
		defer serving.Done()
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("accept native connection: %v", err)
			return
		}
		defer conn.Close()
		peer.serve(&remoteCodexStream{Conn: conn})
	}))
	t.Cleanup(func() {
		server.Close()
		serving.Wait()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func TestRemoteCodexCannotIsolateReplacement(t *testing.T) {
	for _, scenario := range []struct {
		name, legacyClose        string
		stop, changeSpec, manual bool
	}{
		{name: "stopped-connect", stop: true},
		{name: "stopped-after-spec-change", stop: true, changeSpec: true},
		{name: "legacy-runtime-stop", legacyClose: "runtime_stopped"},
		{name: "legacy-uid-stop", legacyClose: "runtime_stopped_uid:"},
		{name: "manual-connect", manual: true},
		{name: "manual-connect-with-launch-spec", manual: true, changeSpec: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			peer := newNativeSubmitPeer(t)
			nativeEndpoint := remoteCodexEndpoint(t, peer)
			endpoint, mass, _ := corefixture.StartNativeMASSD(t, corefixture.BuildMASSD(t), resource.RuntimeSpec{
				Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": nativeEndpoint}},
			})
			peer.mass = mass
			var missRecovery atomic.Bool
			var resumeCalls atomic.Int32
			proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
				if method == "session/resume" && missRecovery.Load() {
					resumeCalls.Add(1)
					return "conflict", resource.SessionReasonRecoveryMissing, true
				}
				return "", "", false
			}, nil)
			fixture, operatorFile := corefixture.EventFixture(t, proxy)
			operator, err := os.ReadFile(operatorFile)
			require.NoError(t, err)
			process := fixture.Start()
			router := corefixture.WaitBinding(t, process, "router", "", "ready")
			original, source := nativeWorkIssue(t, fixture, process, peer, startRoleMCP(t, fixture, router), "remote-replacement")
			oldEvent := corefixture.WaitDelivered(t, process, source.MessageID, "issue", original.OwnerID)
			ref := resource.SessionRef{Namespace: original.Namespace, Name: original.Name}
			require.Eventually(t, func() bool {
				var value rpcwire.SessionV7
				return rpcfixture.SaveResult(&value)(mass.GetSessionV7(t.Context(), ref)) == nil && value.Status.State == "idle"
			}, 5*time.Second, 50*time.Millisecond)
			var applied resource.Runtime
			require.NoError(t, mass.GetRuntime(t.Context(), original.RuntimeRef, &applied))
			require.Positive(t, applied.Status.AppliedGeneration)
			require.Contains(t, applied.Spec.Config, "connect")
			if scenario.changeSpec {
				var desired resource.Runtime
				require.NoError(t, mass.UpdateRuntime(t.Context(), original.RuntimeRef, resource.RuntimeSpec{
					Type: "codex", Config: runtime.Config{},
				}, &desired))
				require.Greater(t, desired.Metadata.Generation, desired.Status.AppliedGeneration)
				require.Equal(t, applied.Status.AppliedGeneration, desired.Status.AppliedGeneration)
			}
			requestReplacement := func(stopRuntime bool) {
				t.Helper()
				path := "/apis/core/v1/session-bindings/" + original.ID + "/recoveries"
				input := map[string]any{
					"operationId": "manual-isolation", "mode": "replace", "acceptPossibleDuplicate": true,
					"reconciliation": "reviewed previous writer", "stopRuntime": stopRuntime,
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					status, reply := corefixture.Request(t, http.MethodPost, process.Endpoint, path, strings.TrimSpace(string(operator)), input)
					if time.Now().Before(deadline) && corefixture.RecoveryContention(status, reply) != "" {
						time.Sleep(50 * time.Millisecond)
						continue
					}
					errorCode(t, status, reply, http.StatusConflict, "failed_precondition")
					require.Contains(t, string(reply), "session_writer_isolation_unconfirmed")
					break
				}
				current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				require.Empty(t, current.RetiredAt)
				require.Len(t, corefixture.Bindings(t, process), 2)
			}
			if scenario.manual {
				requestReplacement(true)
				var running resource.Runtime
				require.NoError(t, mass.GetRuntime(t.Context(), original.RuntimeRef, &running))
				require.Equal(t, "running", running.Status.State)
				require.Equal(t, applied.Status.AppliedGeneration, running.Status.AppliedGeneration)
				return
			}
			process.Stop(t, false)
			closeReleasedIssueSession(t, mass, original)
			var released rpcwire.SessionV7
			require.NoError(t, rpcfixture.SaveResult(&released)(mass.GetSessionV7(t.Context(), ref)))
			db := issueRecoveryDB(t, fixture)
			if scenario.legacyClose != "" {
				method := scenario.legacyClose
				if strings.HasSuffix(method, ":") {
					method += applied.Metadata.UID
				}
				_, err := db.ExecContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.close',json_object(
 'method',?2,'resourceVersion',?3,'at',?4)) WHERE id=?1`, original.ID, method, released.Metadata.ResourceVersion, model.Now())
				require.NoError(t, err)
			}
			if scenario.stop {
				var stopped resource.Runtime
				require.NoError(t, mass.StopRuntime(t.Context(), original.RuntimeRef, &stopped))
				require.Equal(t, "stopped", stopped.Status.State)
				require.Equal(t, applied.Metadata.UID, stopped.Metadata.UID)
				require.Zero(t, stopped.Status.AppliedGeneration)
				probe, response, err := websocket.DefaultDialer.DialContext(t.Context(), nativeEndpoint, nil)
				if err != nil && response != nil {
					_ = response.Body.Close()
				}
				require.NoError(t, err)
				defer probe.Close()
				require.NoError(t, probe.SetReadDeadline(time.Now().Add(3*time.Second)))
				require.Equal(t, peer.nativeID(t, original.SessionID), released.Status.Agent.SessionID)
				require.NoError(t, probe.WriteJSON(map[string]any{"id": 1, "method": "thread/read", "params": map[string]any{"threadId": released.Status.Agent.SessionID}}))
				_, reply, err := probe.ReadMessage()
				require.NoError(t, err)
				require.Contains(t, string(reply), released.Status.Agent.SessionID, "stopping MASS did not remove A from the external service")
				require.Contains(t, string(reply), original.Workspace)
			}
			const pending = "evt-remote-replacement"
			result, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs,attempts)
 SELECT ?1,kind,sender_kind,sender_id,receiver_kind,receiver_id,?2,1,'pending',content,refs,'[]'
 FROM internal_events WHERE event_id=?3`, pending, model.Now(), oldEvent)
			require.NoError(t, err)
			changed, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, changed)
			missRecovery.Store(true)
			process = fixture.Start()
			require.Eventually(t, func() bool {
				current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
				return current.LastError == "session_writer_isolation_unconfirmed" || current.State == "revoked"
			}, 12*time.Second, 50*time.Millisecond)
			current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
			require.Equal(t, "session_writer_isolation_unconfirmed", current.LastError)
			require.Empty(t, current.RetiredAt)
			require.Positive(t, resumeCalls.Load())
			require.Len(t, corefixture.Bindings(t, process), 2)
			waitInternalEvent(t, fixture, pending, "pending")
			if scenario.legacyClose != "" {
				requestReplacement(false)
			}
			if scenario.stop && !scenario.changeSpec {
				missRecovery.Store(false)
				var resumed rpcwire.SessionV7
				require.NoError(t, rpcfixture.SaveResult(&resumed)(mass.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})))
				require.Equal(t, original.Namespace+"/"+original.Name, resumed.Metadata.Namespace+"/"+resumed.Metadata.Name)
				var ready sessionpkg.SessionBinding
				require.Eventually(t, func() bool {
					ready = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
					return ready.State == "ready"
				}, 28*time.Second, 100*time.Millisecond)
				require.Equal(t, original.ID, ready.ID)
				require.Equal(t, original.SessionID, ready.SessionID)
				require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
				require.Len(t, corefixture.Bindings(t, process), 2)
			}
		})
	}
}

func TestRemoteCodexRouterTimeoutCannotReplace(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, mass, _ := corefixture.StartNativeMASSD(t, corefixture.BuildMASSD(t), resource.RuntimeSpec{
		Type: "codex", Config: runtime.Config{"connect": map[string]any{"url": remoteCodexEndpoint(t, peer)}},
	})
	peer.mass = mass
	var holdResume atomic.Bool
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "conflict", runtime.ResumeReasonRuntimeUnavailable, method == "session/resume" && holdResume.Load()
	}, nil)
	fixture, _ := corefixture.EventFixture(t, proxy)
	process := fixture.Start()
	original := corefixture.WaitBinding(t, process, "router", "", "ready")
	process.Stop(t, false)
	stopRouterRuntime(t, mass, original)
	holdResume.Store(true)
	process = fixture.Start()
	queued := corefixture.SubmitTriggerInput(t, process, fixture, corefixture.TriggerInput("remote-router-timeout"))
	require.Eventually(t, func() bool {
		binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return strings.HasPrefix(binding.LastError, "session_writer_isolation_unconfirmed") || binding.State == "revoked"
	}, 22*time.Second, 100*time.Millisecond)
	binding := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
	require.True(t, strings.HasPrefix(binding.LastError, "session_writer_isolation_unconfirmed"), "%s", binding.LastError)
	require.Empty(t, binding.RetiredAt)
	corefixture.WaitRouteStatus(t, process, queued.EventID, "pending")
	require.Len(t, corefixture.Bindings(t, process), 1)
	holdResume.Store(false)
	var ready sessionpkg.SessionBinding
	require.Eventually(t, func() bool {
		ready = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
		return ready.State == "ready"
	}, 23*time.Second, 100*time.Millisecond)
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, original.SessionID), call.session)
	decodeInternalBatch(t, call, queued.EventID)
	call.answer <- nativeSubmitAnswer{complete: true}
	corefixture.WaitRouteStatus(t, process, queued.EventID, "sent")
	require.Equal(t, original.ID, ready.ID)
	require.Equal(t, original.Namespace+"/"+original.Name, ready.Namespace+"/"+ready.Name)
}
