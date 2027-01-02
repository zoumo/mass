package transport_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
)

type liveConfigAPI struct {
	transport.API
	calls atomic.Int32
	err   error
}

func (a *liveConfigAPI) SetSessionConfig(_ context.Context, _ resource.SessionRef, change runtime.ConfigChange) (resource.ConfigUpdated, error) {
	a.calls.Add(1)
	return resource.ConfigUpdated{
		Session: resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: "name"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{NativeID: "native", State: events.Idle},
		},
		Receipt: runtime.ConfigReceipt{
			Change:      change,
			Acceptance:  runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)},
			Persistence: runtime.ConfigPersistenceNotAttempted,
		},
	}, a.err
}

func newLiveConfigRPCFixture(t *testing.T) (*liveConfigAPI, *httptest.Server) {
	t.Helper()
	api := &liveConfigAPI{}
	endpoint, err := transport.New(api, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	server := httptest.NewServer(endpoint)
	t.Cleanup(func() {
		endpoint.Shutdown()
		server.Close()
	})
	return api, server
}

func TestLiveSessionConfigurationRPCValidation(t *testing.T) {
	api, server := newLiveConfigRPCFixture(t)
	conn := dialRPC(t, server, nil)
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	cases := []struct {
		change string
		code   int64
	}{
		{`null`, -32602},
		{`[]`, -32602},
		{`{}`, -32602},
		{`{"id":"model"}`, -32602},
		{`{"id":"effort","value":null}`, -32602},
		{`{"id":"effort","value":42}`, -32602},
		{`{"id":"future","value":"x"}`, -32602},
		{`{"id":"model","value":""}`, -32602},
		{`{"id":"model","value":"x\u0000y"}`, -32602},
		{`{"id":"effort","value":"\ud800"}`, -32602},
		{`{"id":"model","value":"\udc00"}`, -32602},
		{`{"id":"model","value":"x","extra":true}`, -32602},
		{`{"id":"model","id":"effort","value":"x"}`, -32600},
	}
	for i, tc := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			id := fmt.Sprintf("invalid-%d", i)
			sendCall(t, conn, id, "session/setConfig", fmt.Sprintf(`{"sessionRef":{"sessionId":"native"},"change":%s}`, tc.change))
			response := readRPC(t, conn)
			require.NotNil(t, response.Error)
			require.Equal(t, tc.code, response.Error.Code)
			wantID := fmt.Sprintf("%q", id)
			if tc.code == -32600 {
				// Envelope-level rejection cannot safely trust the duplicated ID field.
				wantID = "null"
			}
			require.Equal(t, wantID, string(response.ID))
		})
	}

	invalidUTF8 := dialRPC(t, server, nil)
	sendText(t, invalidUTF8, initializeMessage(`"init-invalid-utf8"`, rpcwire.Version))
	require.Nil(t, readRPC(t, invalidUTF8).Error)
	sendText(t, invalidUTF8, `{"jsonrpc":"2.0","id":"invalid-utf8","method":"session/setConfig","params":{"sessionRef":{"sessionId":"native"},"change":{"id":"model","value":"`+string([]byte{0xff})+`"}}}`)
	_, _, err := invalidUTF8.ReadMessage()
	var closeErr *websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, websocket.CloseInvalidFramePayloadData, closeErr.Code)
	require.Zero(t, api.calls.Load())
}

func TestLiveSessionConfigurationRPCWireReceipt(t *testing.T) {
	api, server := newLiveConfigRPCFixture(t)
	for _, session := range []string{
		`{"sessionId":"native"}`,
		`{"namespace":"one","name":"name"}`,
	} {
		conn := dialRPC(t, server, nil)
		sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
		require.Nil(t, readRPC(t, conn).Error)
		sendCall(t, conn, "set", "session/setConfig", fmt.Sprintf(`{
			"sessionRef":%s,
			"change":{"id":"model","value":" Native Model "}
		}`, session))
		response := readRPC(t, conn)
		require.Nil(t, response.Error)
		var wire struct {
			Receipt json.RawMessage `json:"receipt"`
		}
		require.NoError(t, json.Unmarshal(response.Result, &wire))
		require.JSONEq(t, `{
			"change":{"id":"model","value":" Native Model "},
			"evidence":{"sent":"yes","accepted":"no"},
			"persistence":"not_attempted"
		}`, string(wire.Receipt))
		require.NotContains(t, string(wire.Receipt), `"ID"`)
		require.NotContains(t, string(wire.Receipt), `"NativeAccepted"`)
		var updated rpcwire.ConfigUpdatedV7
		require.NoError(t, json.Unmarshal(response.Result, &updated))
		require.Equal(t, "native", updated.Session.Status.Agent.SessionID)
		require.Equal(t, "model", string(updated.Receipt.Change.ID))
		require.Equal(t, " Native Model ", updated.Receipt.Change.Value)
		require.Equal(t, runtime.ConfigPersistenceNotAttempted, updated.Receipt.Persistence)
	}
	require.EqualValues(t, 2, api.calls.Load())
}

func TestLiveSessionConfigurationRPCErrorReceipt(t *testing.T) {
	api, server := newLiveConfigRPCFixture(t)
	api.err = &runtime.OperationError{Code: "outcome_unknown", Reason: "native_outcome_unknown", Message: "do not resend"}
	conn := dialRPC(t, server, nil)
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "set", "session/setConfig", `{
		"sessionRef":{"sessionId":"native"},
		"change":{"id":"effort","value":"high"}
	}`)
	response := readRPC(t, conn)
	require.NotNil(t, response.Error)
	require.Equal(t, int64(-32000), response.Error.Code)
	var data struct {
		Receipt json.RawMessage `json:"receipt"`
	}
	require.NoError(t, json.Unmarshal(response.Error.Data, &data))
	require.JSONEq(t, `{
		"change":{"id":"effort","value":"high"},
		"evidence":{"sent":"yes","accepted":"no"},
		"persistence":"not_attempted"
	}`, string(data.Receipt))
}

func TestRPCDottedMethodsAreMethodNotFound(t *testing.T) {
	_, server := newLiveConfigRPCFixture(t)
	conn := dialRPC(t, server, nil)
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	for _, method := range []string{
		"runtime.create", "runtime.get", "runtime.list", "runtime.update",
		"runtime.start", "runtime.stop", "runtime.delete", "session.create",
		"session.get", "session.list", "session.archive", "session.unarchive",
		"session.resume", "session.close", "session.inject", "session.prompt",
		"session.answer", "session.setConfig", "session.cancel", "session.history",
		"session.load", "session.cancelLoad", "session.subscribe", "session.unsubscribe",
	} {
		sendCall(t, conn, method, method, `{}`)
		requireRPCError(t, readRPC(t, conn), -32601, fmt.Sprintf("%q", method), "")
	}
}

func TestRemovedSessionMetadataMethodsAreMethodNotFound(t *testing.T) {
	_, server := newLiveConfigRPCFixture(t)
	conn := dialRPC(t, server, nil)
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	for i, method := range []string{"session.patchAnnotations", "session.update"} {
		sendCall(t, conn, fmt.Sprintf("removed-%d", i), method, `{"sessionRef":{"sessionId":"native"},"annotations":{"note":"x"}}`)
		response := readRPC(t, conn)
		require.NotNil(t, response.Error)
		require.Equal(t, int64(-32601), response.Error.Code, method)
	}
}
