package transport

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestV7CutoverHandshakeAndMethodSurface(t *testing.T) {
	server, err := New(nil, Options{WriteTimeout: time.Second})
	require.NoError(t, err)
	endpoint := httptest.NewServer(server)
	t.Cleanup(endpoint.Close)
	t.Cleanup(server.Shutdown)

	legacy, response, err := websocket.DefaultDialer.Dial(observeV7URL(endpoint), nil)
	if response != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = legacy.Close() })
	rejected := callPromptV7Test(t, legacy, "initialize", `{"protocolVersion":"6"}`)
	require.NotNil(t, rejected.Error)
	require.Equal(t, rpcwire.CodeProtocolState, rejected.Error.Code)
	require.NotNil(t, rejected.Error.Data)
	require.JSONEq(t, `{"reason":"unsupported_protocol_version"}`, string(rejected.Error.Data))
	require.NoError(t, legacy.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err = legacy.ReadMessage()
	require.Error(t, err)
	require.False(t, isTimeout(err), "server must close the incompatible connection")

	current := dialPromptV7Test(t, observeV7URL(endpoint))
	methods := []string{
		"runtime/create", "runtime/get", "runtime/list", "runtime/update", "runtime/start", "runtime/stop",
		"runtime/delete", "runtime/listModels", "session/create", "session/import", "session/get", "session/unarchive",
		"session/list", "session/resume", "session/handoff", "session/close", "session/archive", "session/prompt",
		"session/inject", "session/answer", "session/cancel", "session/setConfig", "session/history", "session/subscribe",
		"session/unsubscribe",
	}
	require.Len(t, methods, 25)
	require.Equal(t, "7", rpcwire.Version)
	require.Equal(t, "initialize", rpcMethod("initialize"))
	seenIDs := make(map[string]struct{}, len(methods))
	for _, method := range methods {
		require.Equal(t, method, rpcMethod(method))
		reply := callPromptV7Test(t, current, method, `{"obsolete":true}`)
		require.NotNil(t, reply.Error, method)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code, method)
		require.NotContains(t, seenIDs, string(reply.ID), "request ID reused on the v7 connection")
		seenIDs[string(reply.ID)] = struct{}{}
	}
	for _, method := range []string{"session/load", "session/cancelLoad", "session/inputEvidence", "session/promptEvidence", "session/event", "subscription/closed"} {
		require.Equal(t, "_OTHER", rpcMethod(method))
		reply := callPromptV7Test(t, current, method, `{}`)
		require.NotNil(t, reply.Error, method)
		require.EqualValues(t, rpc2.CodeMethodNotFound, reply.Error.Code, method)
	}

	for method, params := range map[string]string{
		"runtime/create":  `{"input":{"metadata":{"name":"agent"},"spec":{"type":"codex","config":{}}}}`,
		"runtime/get":     `{"runtimeRef":"agent"}`,
		"session/get":     `{"session":{"sessionId":"original"}}`,
		"session/create":  `{"input":{"metadata":{"namespace":"demo","name":"review"},"spec":{"cwd":"/work","runtimeRef":"agent"}}}`,
		"session/resume":  `{"sessionRef":{"sessionId":"original"},"prompt":{"content":[{"type":"text","text":"obsolete"}]}}`,
		"session/handoff": `{"sessionRef":{"sessionId":"original"},"target":{"runtimeRef":{"name":"agent"}},"withoutHistory":true}`,
	} {
		reply := callPromptV7Test(t, current, method, params)
		require.NotNil(t, reply.Error, method)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code, method)
	}
}

func isTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

func TestV7CutoverRejectsUnfinishedLoad(t *testing.T) {
	dir := t.TempDir()
	driver := newPromptV7TestDriver("original")
	factories := map[string]runtime.CoreFactory{"agent": promptV7TestFactory{driver}}
	before, metadata, shutdown := openSessionV7Service(t, dir, factories)
	addPromptV7TestRuntime(t, before.api, "agent", "agent")
	load := &resource.HistoryLoadStatus{LoadID: "old-load", Phase: "replaying", NativeVerified: true, NativeResumed: true}
	record, err := metadata.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		Status: resource.SessionStatus{
			SessionID: uuid.NewString(), NativeID: "original", State: "offline", HistoryLoad: load,
		},
	})
	require.NoError(t, err)
	shutdown()

	reopened, _, _ := openSessionV7Service(t, dir, factories)
	socket := dialPromptV7Test(t, observeV7URL(serveV7Fixture(t, reopened.api)))
	ref := `{"sessionRef":{"namespace":"demo","name":"review"}}`
	read := callPromptV7Test(t, socket, "session/get", ref)
	require.Nil(t, read.Error)
	require.NotContains(t, string(read.Result), record.Metadata.UID)
	require.NotContains(t, string(read.Result), load.LoadID)
	var snapshot rpcwire.SessionV7
	require.NoError(t, rpcwire.DecodeFixed(read.Result, &snapshot))
	require.Equal(t, events.Unknown, snapshot.Status.State)
	require.Equal(t, record.Status.NativeID, snapshot.Status.Agent.SessionID)

	for method, params := range map[string]string{
		"session/resume":  ref,
		"session/handoff": ref[:len(ref)-1] + `,"target":{"runtimeRef":{"name":"agent"}}}`,
	} {
		failed := callPromptV7Test(t, socket, method, params)
		require.NotNil(t, failed.Error)
		require.Empty(t, failed.Result)
		var problem runtime.OperationError
		require.NoError(t, json.Unmarshal(failed.Error.Data, &problem))
		require.Equal(t, "failed_precondition", problem.Code)
		require.Equal(t, "legacy_load_incomplete", problem.Reason)
	}
	require.Zero(t, driver.opens.Load())
	require.Zero(t, driver.Calls.Load())
	after, err := reopened.api.GetSession(resource.SessionRef{NativeID: "original"})
	require.NoError(t, err)
	require.Equal(t, record.Metadata.UID, after.Metadata.UID)
	require.Equal(t, load, after.Status.HistoryLoad)
}
