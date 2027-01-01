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

func TestSessionV7CLISequencesLifecycleAndPrompt(t *testing.T) {
	for _, scenario := range []struct {
		name, method, params string
		args                 []string
		prompt, rejected     bool
		waiting, changed     bool
	}{
		{
			name: "create alone", method: "session/create",
			args:   []string{"create", "review", "-n", "demo", "--runtime", "agent", "--cwd", "/remote"},
			params: `{"metadata":{"namespace":"demo","name":"review"},"spec":{"cwd":"/remote","runtimeRef":{"name":"agent"}}}`,
		},
		{
			name: "create then rejected prompt", method: "session/create", prompt: true, rejected: true,
			args:   []string{"create", "review", "-n", "demo", "--runtime", "agent", "--cwd", "/remote"},
			params: `{"metadata":{"namespace":"demo","name":"review"},"spec":{"cwd":"/remote","runtimeRef":{"name":"agent"}}}`,
		},
		{
			name: "resume alone", method: "session/resume",
			args:   []string{"resume", "review", "-n", "demo"},
			params: `{"sessionRef":{"namespace":"demo","name":"review"}}`,
		},
		{
			name: "resume by native ID then prompt by name", method: "session/resume", prompt: true,
			args:   []string{"resume", "original", "--system-prompt", ""},
			params: `{"sessionRef":{"sessionId":"original"},"systemPrompt":""}`,
		},
		{
			name: "resume then rejected prompt", method: "session/resume", prompt: true, rejected: true,
			args:   []string{"resume", "review", "-n", "demo"},
			params: `{"sessionRef":{"namespace":"demo","name":"review"}}`,
		},
		{
			name: "create waits for observed idle", method: "session/create", prompt: true, waiting: true,
			args:   []string{"create", "review", "-n", "demo", "--runtime", "agent", "--cwd", "/remote"},
			params: `{"metadata":{"namespace":"demo","name":"review"},"spec":{"cwd":"/remote","runtimeRef":{"name":"agent"}}}`,
		},
		{
			name: "create readiness detects target change", method: "session/create", prompt: true, waiting: true, changed: true, rejected: true,
			args:   []string{"create", "review", "-n", "demo", "--runtime", "agent", "--cwd", "/remote"},
			params: `{"metadata":{"namespace":"demo","name":"review"},"spec":{"cwd":"/remote","runtimeRef":{"name":"agent"}}}`,
		},
		{
			name: "handoff by native ID without prompt", method: "session/handoff",
			args:   []string{"handoff", "previous", "--to", "agent"},
			params: `{"sessionRef":{"sessionId":"previous"},"target":{"runtimeRef":{"name":"agent"}}}`,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			type request struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			const session = `{"metadata":{"namespace":"demo","name":"review","createdAt":"2027-01-01T00:00:00Z","resourceVersion":"ready","generation":1},"spec":{"cwd":"/remote","archived":false,"runtimeRef":{"name":"agent"}},"status":{"state":"idle","agent":{"sessionId":"original","runtimeRef":{"name":"agent"}}}}`
			const handoff = `{"session":` + session + `,"warnings":[{"code":"source_cleanup_unconfirmed","message":"Previous target remains reserved"}]}`
			initial := session
			if scenario.waiting {
				initial = strings.Replace(session, `"state":"idle"`, `"state":"unknown"`, 1)
			}
			requests := make(chan request, 8)
			peer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				upgrader := websocket.Upgrader{}
				socket, err := upgrader.Upgrade(writer, req, nil)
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
					reply := map[string]any{"jsonrpc": "2.0", "id": call.ID}
					if call.Method != "initialize" {
						requests <- call
					}
					switch call.Method {
					case "initialize":
						reply["result"] = rpcwire.Initialized{
							ProtocolVersion: rpcwire.Version,
							ServerInfo:      rpcwire.PeerInfo{Name: rpcwire.ServerName, Version: "test"},
						}
					case "session/create", "session/resume":
						reply["result"] = json.RawMessage(initial)
					case "session/get":
						current := session
						if scenario.changed {
							current = strings.Replace(session, `"sessionId":"original"`, `"sessionId":"replacement"`, 1)
						}
						reply["result"] = json.RawMessage(current)
					case "session/handoff":
						reply["result"] = json.RawMessage(handoff)
					case "session/prompt":
						if scenario.rejected {
							reply["error"] = rpcwire.RPCError{
								Code: rpcwire.CodeServiceError, Message: "Conflict",
								Data: json.RawMessage(`{"code":"conflict","reason":"prompt_precondition_failed","message":"Session target changed","receipt":{"promptId":"fixed","evidence":{"sent":"no","accepted":"unknown"}}}`),
							}
						} else {
							reply["result"] = json.RawMessage(`{"promptId":"fixed","evidence":{"sent":"yes","accepted":"yes"}}`)
						}
					}
					if err := socket.WriteJSON(reply); err != nil {
						t.Error(err)
						return
					}
				}
			}))
			t.Cleanup(peer.Close)
			t.Setenv("MASS_TOKEN", "")
			var out, diagnostics bytes.Buffer
			argv := append([]string{"--url", "ws" + strings.TrimPrefix(peer.URL, "http"), "--output", "json", "session"}, scenario.args...)
			if scenario.prompt {
				argv = append(argv, "--text", "hello", "--input-id", "fixed")
			}
			exit := (&options{}).run(t.Context(), argv, nil, &out, &diagnostics)
			wantExit, calls := 0, 1
			if scenario.prompt && !scenario.changed {
				calls++
			}
			if scenario.waiting {
				calls++
			}
			if scenario.rejected {
				wantExit = 1
				require.Contains(t, diagnostics.String(), "retrying only the prompt")
				require.Contains(t, diagnostics.String(), `"reason":"prompt_precondition_failed"`)
				require.Contains(t, diagnostics.String(), `"evidence":{"sent":"no","accepted":"unknown"}`)
			} else if scenario.prompt {
				require.Contains(t, diagnostics.String(), `"promptId":"fixed","evidence":{"sent":"yes","accepted":"yes"}`)
			} else if scenario.method == "session/handoff" {
				require.Contains(t, diagnostics.String(), "source_cleanup_unconfirmed")
			} else {
				require.Empty(t, diagnostics.String())
			}
			require.Equal(t, wantExit, exit, diagnostics.String())
			if scenario.method == "session/handoff" {
				require.JSONEq(t, handoff, out.String())
				for _, flags := range [][]string{{"--without-history"}, {"--text", "do not send"}, {"--input-id", "old"}} {
					require.NotZero(t, (&options{}).run(t.Context(), append(argv, flags...), nil, &bytes.Buffer{}, &bytes.Buffer{}))
				}
			} else {
				require.JSONEq(t, initial, out.String())
			}
			require.Len(t, requests, calls)
			lifecycle := <-requests
			require.Equal(t, scenario.method, lifecycle.Method)
			require.JSONEq(t, scenario.params, string(lifecycle.Params))
			if scenario.waiting {
				read := <-requests
				require.Equal(t, "session/get", read.Method)
				require.JSONEq(t, `{"sessionRef":{"namespace":"demo","name":"review"}}`, string(read.Params))
			}
			if scenario.prompt && !scenario.changed {
				prompt := <-requests
				require.Equal(t, "session/prompt", prompt.Method)
				require.JSONEq(t, `{"sessionRef":{"namespace":"demo","name":"review"},"promptId":"fixed","content":[{"type":"text","text":"hello"}],"precondition":{"namespace":"demo","name":"review","agent":{"runtimeRef":{"name":"agent"},"sessionId":"original"}}}`, string(prompt.Params))
			}
		})
	}
}
