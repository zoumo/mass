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

func TestSessionReceiptV7CLI(t *testing.T) {
	type request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	for _, test := range []struct {
		name        string
		args        []string
		input       string
		method      string
		params      string
		receipt     string
		code        string
		disconnect  bool
		invalidFile bool
	}{
		{
			name: "inject context only", args: []string{"inject", "review", "-n", "demo", "--input-file", "-"},
			input:  `{"content":[{"type":"text","text":"context"}]}`,
			method: "session/inject", params: `{"sessionRef":{"namespace":"demo","name":"review"},"content":[{"type":"text","text":"context"}]}`,
			receipt: `{"evidence":{"sent":"yes","accepted":"unknown"}}`,
		},
		{
			name: "reject hidden inject purpose", args: []string{"inject", "native", "--input-file", "-"},
			input: `{"content":[{"type":"text","text":"context"}],"purpose":"user"}`, invalidFile: true,
		},
		{
			name: "answer stale", args: []string{"answer", "native", "--interaction", "old", "--answer-file", "-"},
			input: "null", method: "session/answer", params: `{"sessionRef":{"sessionId":"native"},"interaction":"old","answer":null}`,
			receipt: `{"interaction":"old","evidence":{"sent":"no","accepted":"unknown"}}`, code: "conflict",
		},
		{
			name: "cancel lost reply", args: []string{"cancel", "native"},
			method: "session/cancel", params: `{"sessionRef":{"sessionId":"native"}}`, code: "outcome_unknown", disconnect: true,
		},
		{
			name: "config persistence fails", args: []string{"set-config", "native", "--id", "model", "--value", "next"},
			method: "session/setConfig", params: `{"sessionRef":{"sessionId":"native"},"change":{"id":"model","value":"next"}}`,
			receipt: `{"change":{"id":"model","value":"next"},"evidence":{"sent":"yes","accepted":"yes"},"persistence":"failed"}`, code: "unavailable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := make(chan request, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				upgrader := websocket.Upgrader{}
				socket, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer socket.Close()
				for {
					var call request
					if socket.ReadJSON(&call) != nil {
						return
					}
					response := map[string]any{"jsonrpc": "2.0", "id": call.ID}
					if call.Method == "initialize" {
						response["result"] = rpcwire.Initialized{
							ProtocolVersion: rpcwire.Version,
							ServerInfo:      rpcwire.PeerInfo{Name: rpcwire.ServerName, Version: "test"},
						}
					} else {
						requests <- call
						switch {
						case test.disconnect:
							return
						case test.code == "":
							response["result"] = json.RawMessage(test.receipt)
						default:
							response["error"] = map[string]any{
								"code": rpcwire.CodeServiceError, "message": "Synthetic outcome",
								"data": map[string]any{
									"code": test.code, "reason": "synthetic", "message": "Synthetic outcome",
									"receipt": json.RawMessage(test.receipt),
								},
							}
						}
					}
					if err := socket.WriteJSON(response); err != nil {
						t.Error(err)
						return
					}
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("MASS_TOKEN", "")
			var out, diagnostics bytes.Buffer
			args := append([]string{"--url", "ws" + strings.TrimPrefix(server.URL, "http"), "-o", "json", "session"}, test.args...)
			exit := (&options{sessionV7: true}).run(t.Context(), args, strings.NewReader(test.input), &out, &diagnostics)
			if test.invalidFile {
				require.Equal(t, 2, exit)
				require.Empty(t, requests)
				return
			}
			require.Len(t, requests, 1, diagnostics.String())
			call := <-requests
			require.Equal(t, test.method, call.Method)
			require.JSONEq(t, test.params, string(call.Params))
			if test.receipt != "" {
				require.JSONEq(t, test.receipt, out.String())
			} else {
				require.Empty(t, out.String())
			}
			if test.code == "" {
				require.Zero(t, exit, diagnostics.String())
				require.Empty(t, diagnostics.String())
			} else {
				require.Equal(t, 1, exit)
				require.Contains(t, diagnostics.String(), `"code":"`+test.code+`"`)
			}
		})
	}
}
