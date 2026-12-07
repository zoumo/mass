package transport_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestRPCSessionAnnotationsRoundTrip(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, "1"))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "create", "session.create", `{"input":{
		"metadata":{"namespace":"demo","name":"one","annotations":{"session.title":"初始 标题","kept":"yes"}},
		"spec":{"runtimeRef":"agent","cwd":"/work"}
	}}`)
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	var created resource.Session
	require.NoError(t, json.Unmarshal(response.Result, &created))
	require.Equal(t, map[string]string{"session.title": "初始 标题", "kept": "yes"}, created.Metadata.Annotations)

	ref := fmt.Sprintf(`{"sessionId":%q}`, created.Status.SessionID)
	sendCall(t, conn, "replace", "session.patchAnnotations", `{"session":`+ref+`,"annotations":{"session.title":"新 标题"}}`)
	response = readRPC(t, conn)
	require.Nil(t, response.Error)
	require.Contains(t, string(response.Result), `"session.title":"新 标题"`)
	sendCall(t, conn, "delete", "session.patchAnnotations", `{"session":`+ref+`,"annotations":{"session.title":null}}`)
	response = readRPC(t, conn)
	require.Nil(t, response.Error)
	require.NotContains(t, string(response.Result), `"session.title"`)
	require.Contains(t, string(response.Result), `"kept":"yes"`)
	sendCall(t, conn, "get", "session.get", `{"session":`+ref+`}`)
	require.JSONEq(t, string(response.Result), string(readRPC(t, conn).Result))
	sendCall(t, conn, "list", "session.list", `{}`)
	require.Contains(t, string(readRPC(t, conn).Result), `"kept":"yes"`)
}

func TestRPCSessionAnnotationsRejectMalformedRequests(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, "1"))
	require.Nil(t, readRPC(t, conn).Error)
	for _, value := range []string{`null`, `[]`, `{"key":false}`, `{"session.title":""}`, `{"session.title":"\u0000"}`, `{"session.title":"\ud800"}`} {
		sendCall(t, conn, "patch", "session.patchAnnotations", `{"session":{"sessionId":"missing"},"annotations":`+value+`}`)
		require.Equal(t, int64(-32602), readRPC(t, conn).Error.Code, value)
	}
	for _, request := range []struct{ method, params string }{
		{"session.patchAnnotations", `{"session":{"sessionId":"missing"}}`},
		{"session.patchAnnotations", `{"session":{"sessionId":"missing"},"annotations":{},"title":"bad"}`},
		{"session.create", `{"input":{"metadata":{"namespace":"demo","name":"one","annotations":{"session.title":null}},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`},
		{"session.create", `{"input":{"metadata":{"namespace":"demo","name":"one"},"spec":{"runtimeRef":"agent","cwd":"/work"},"title":"bad"}}`},
		{"session.load", `{"input":{"metadata":{"namespace":"demo","name":"one","annotations":{}},"runtimeRef":"agent","cwd":"/work","sessionId":"other"}}`},
		{"session.list", `{"query":{"title":"unsupported"}}`},
		{"session.list", `{"query":{"annotations":{"session.title":"unsupported"}}}`},
	} {
		sendCall(t, conn, "bad-params", request.method, request.params)
		require.Equal(t, int64(-32602), readRPC(t, conn).Error.Code, request.params)
	}
}
