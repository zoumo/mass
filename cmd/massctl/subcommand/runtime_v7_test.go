package subcommand

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
)

func TestRuntimeV7CLIRequests(t *testing.T) {
	type request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	requests := make(chan request, 16)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		socket, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.Close()
		for {
			var call request
			if err := socket.ReadJSON(&call); err != nil {
				return
			}
			var result any = json.RawMessage(`{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{"Old":true}}}`)
			switch call.Method {
			case "initialize":
				result = rpcwire.Initialized{
					ProtocolVersion: rpcwire.Version,
					ServerInfo:      rpcwire.PeerInfo{Name: rpcwire.ServerName, Version: "test"},
				}
			case "runtime/list":
				result = json.RawMessage(`{"items":[],"next":"fixture-next"}`)
			case "runtime/delete":
				result = nil
			}
			if call.Method != "initialize" {
				requests <- call
			}
			if err := socket.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result}); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(peer.Close)
	t.Setenv("MASS_TOKEN", "")
	for _, args := range [][]string{
		{"create", "agent", "--type", "fixture", "--config-json", `{"Provider.Big":9007199254740993}`},
		{"get", "agent"},
		{"update", "agent", "--config-json", `{"Provider.Big":9007199254740995}`},
		{"list"},
		{"start", "agent"},
		{"stop", "agent"},
		{"delete", "agent"},
	} {
		var out, diagnostics bytes.Buffer
		argv := append([]string{"--url", "ws" + strings.TrimPrefix(peer.URL, "http"), "--output", "json", "runtime"}, args...)
		require.Zero(t, (&options{runtimeV7: true}).run(t.Context(), argv, nil, &out, &diagnostics), "%s: %s", args[0], diagnostics.String())
		if args[0] == "list" {
			require.JSONEq(t, `{"items":[],"next":"fixture-next"}`, out.String())
		}
	}
	expected := []struct {
		method string
		params string
	}{
		{"runtime/create", `{"metadata":{"name":"agent"},"spec":{"type":"fixture","config":{"Provider.Big":9007199254740993}}}`},
		{"runtime/get", `{"runtimeRef":{"name":"agent"}}`},
		{"runtime/get", `{"runtimeRef":{"name":"agent"}}`},
		{"runtime/update", `{"runtimeRef":{"name":"agent"},"spec":{"type":"fixture","config":{"Provider.Big":9007199254740995}}}`},
		{"runtime/list", `{}`},
		{"runtime/start", `{"runtimeRef":{"name":"agent"}}`},
		{"runtime/stop", `{"runtimeRef":{"name":"agent"}}`},
		{"runtime/delete", `{"runtimeRef":{"name":"agent"}}`},
	}
	require.Len(t, requests, len(expected))
	for _, want := range expected {
		actual := <-requests
		require.Equal(t, want.method, actual.Method)
		require.Equal(t, want.params, string(actual.Params))
	}
}
