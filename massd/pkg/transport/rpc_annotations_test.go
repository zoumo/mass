package transport_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestRPCSessionMetadataRoundTrip(t *testing.T) {
	fixture := newSessionRPCFixture(t)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	annotations := map[string]string{
		"session.title": "初始 标题",
		"kept":          "任意文本 with spaces\nand lines",
		"":              "\x00",
	}
	labels := map[string]string{
		"app":              "demo",
		"example.com/tier": "gold",
	}
	metadata, err := json.Marshal(map[string]any{
		"namespace":   "demo",
		"name":        "one",
		"annotations": annotations,
		"labels":      labels,
	})
	require.NoError(t, err)
	sendCall(t, conn, "create", "session/create", fmt.Sprintf(`{
		"metadata":%s,
		"spec":{"runtimeRef":{"name":"agent"},"cwd":"/work"}
	}`, metadata))
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	var created rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(response.Result, &created))
	require.Equal(t, annotations, created.Metadata.Annotations)
	require.Equal(t, labels, created.Metadata.Labels)

	ref := fmt.Sprintf(`{"sessionId":%q}`, created.Status.Agent.SessionID)
	sendCall(t, conn, "get", "session/get", `{"sessionRef":`+ref+`}`)
	var read rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(readRPC(t, conn).Result, &read))
	require.Equal(t, created, read)

	sendCall(t, conn, "list", "session/list", `{}`)
	response = readRPC(t, conn)
	require.Nil(t, response.Error)
	var page struct{ Items []rpcwire.SessionV7 }
	require.NoError(t, json.Unmarshal(response.Result, &page))
	require.Len(t, page.Items, 1)
	require.Equal(t, annotations, page.Items[0].Metadata.Annotations)
	require.Equal(t, labels, page.Items[0].Metadata.Labels)
}

func TestRPCRuntimeMetadataRoundTrip(t *testing.T) {
	server := newRPCRuntimeFixture(t, &rpcRuntimeDriver{})
	conn := dialRPC(t, server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "create", "runtime/create", `{
		"metadata":{"name":"tagged","annotations":{"note":" arbitrary\ntext "},"labels":{"example.org/team":"Runtime_A"}},
		"spec":{"type":"fixture","config":{}}
	}`)
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	var created resource.Runtime
	require.NoError(t, json.Unmarshal(response.Result, &created))
	require.Equal(t, map[string]string{"note": " arbitrary\ntext "}, created.Metadata.Annotations)
	require.Equal(t, map[string]string{"example.org/team": "Runtime_A"}, created.Metadata.Labels)

	sendCall(t, conn, "update", "runtime/update", `{"runtimeRef":{"name":"tagged"},"spec":{"type":"fixture","config":{"changed":true}}}`)
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "get", "runtime/get", `{"runtimeRef":{"name":"tagged"}}`)
	response = readRPC(t, conn)
	require.Nil(t, response.Error)
	var updated resource.Runtime
	require.NoError(t, json.Unmarshal(response.Result, &updated))
	require.Equal(t, created.Metadata.Annotations, updated.Metadata.Annotations)
	require.Equal(t, created.Metadata.Labels, updated.Metadata.Labels)

	sendCall(t, conn, "list", "runtime/list", `{}`)
	response = readRPC(t, conn)
	require.Nil(t, response.Error)
	var listed resource.RuntimePage
	require.NoError(t, json.Unmarshal(response.Result, &listed))
	require.Contains(t, listed.Items, updated)
}

func TestRPCSessionMetadataRejectsMalformedRequests(t *testing.T) {
	fixture := newSessionRPCFixture(t)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	for i, metadata := range []string{
		`{"namespace":"demo","name":"one","annotations":null}`,
		`{"namespace":"demo","name":"one","annotations":[]}`,
		`{"namespace":"demo","name":"one","annotations":{"note":false}}`,
		`{"namespace":"demo","name":"one","annotations":{"note":"\ud800"}}`,
		`{"namespace":"demo","name":"one","annotations":{"\ud800":"note"}}`,
		`{"namespace":"demo","name":"one","labels":[]}`,
		`{"namespace":"demo","name":"one","labels":{"Bad Key":"value"}}`,
		`{"namespace":"demo","name":"one","labels":{"app":"bad value"}}`,
		`{"namespace":"demo","name":"one","labels":{"app":false}}`,
		`{"namespace":"demo","name":"one","labels":{"app":"demo"},"title":"unknown"}`,
		`{"namespace":"demo","name":"one","generation":1}`,
	} {
		sendCall(t, conn, fmt.Sprintf("bad-metadata-%d", i), "session/create", `{"metadata":`+metadata+`,"spec":{"runtimeRef":{"name":"agent"},"cwd":"/work"}}`)
		require.Equal(t, int64(-32602), readRPC(t, conn).Error.Code, metadata)
	}
}
