package smoke_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/massdsmoke"
)

func TestControlledCandidateSmoke(t *testing.T) {
	candidate := os.Getenv("MASS_SMOKE_TEST_CANDIDATE")
	if candidate == "" {
		t.Skip("set MASS_SMOKE_TEST_CANDIDATE to a release-built massd")
	}
	self, err := os.Executable()
	require.NoError(t, err)
	for _, name := range []string{"completed", "disconnected", "daemon_exited"} {
		t.Run(name, func(t *testing.T) {
			peer := filepath.Join(t.TempDir(), "codex")
			trace := peer + ".methods"
			script := fmt.Sprintf("#!/bin/sh\nexport MASS_SMOKE_PEER_TRACE=%s\nexec %s -test.run '^TestSmokePeerProcess$' -- %s \"$@\"\n", shellQuote(trace), shellQuote(self), name)
			require.NoError(t, os.WriteFile(peer, []byte(script), 0o700))

			opts := massdsmoke.Options{
				Candidate: candidate, Provider: "codex", CLI: peer,
				Model: "smoke-fixture", Timeout: 12 * time.Second,
			}
			if name == "daemon_exited" {
				opts.Candidate = "/usr/bin/false"
				if _, err := os.Stat(opts.Candidate); err != nil {
					opts.Candidate = "/bin/false"
				}
			}
			result := massdsmoke.Run(t.Context(), opts, true)
			data, _ := os.ReadFile(trace)
			t.Logf("report: %+v\npeer methods: %s", result, data)
			require.Equal(t, "controlled", result.Mode)
			require.Len(t, result.CandidateSHA256, 64)
			require.Equal(t, "codex-cli 1.0.0", result.CLIVersion)
			require.True(t, result.WorkspaceRemoved)
			require.NotNil(t, result.DaemonCleanup)
			require.True(t, result.DaemonCleanup.ProcessGone)
			require.True(t, result.DaemonCleanup.GroupGone)
			require.True(t, result.NativeGroupsGone)
			require.Equal(t, "passed", result.Stages["cleanup"].Status)
			switch name {
			case "completed":
				require.Equal(t, "passed", result.Status)
				require.Equal(t, "passed", result.Stages["admission"].Status)
				require.Equal(t, "passed", result.Stages["completion"].Status)
				require.Equal(t, "passed", result.Stages["history"].Status)
				require.NotEmpty(t, result.AssistantEventID)
				require.True(t, result.RuntimeStopped)
				require.Positive(t, result.NativeProcesses)
			case "disconnected":
				require.Equal(t, "failed", result.Status)
				require.Equal(t, "failed", result.Stages["admission"].Status)
				require.Equal(t, "not_executed", result.Stages["completion"].Status)
				require.Positive(t, result.NativeProcesses)
			case "daemon_exited":
				require.Equal(t, "failed", result.Status)
				require.Equal(t, "failed", result.Stages["daemon"].Status)
				require.Zero(t, result.NativeProcesses)
			}
			if name != "daemon_exited" {
				require.True(t, result.DaemonCleanup.ListenerChecked)
				require.True(t, result.DaemonCleanup.ListenerClosed)
			}
		})
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// TestSmokePeerProcess is re-executed as an owned Codex protocol peer.
func TestSmokePeerProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(serveSmokePeer(os.Args[i+1:]))
		}
	}
	t.Skip("run as a controlled smoke child")
}

func serveSmokePeer(args []string) int {
	if len(args) == 2 && args[1] == "--version" {
		fmt.Println("codex-cli 1.0.0")
		return 0
	}
	if len(args) != 4 || args[1] != "app-server" || args[2] != "--enable" || args[3] != "mcp_2026_07_28" {
		return 2
	}

	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	var thread map[string]any
	for {
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cwd   string          `json:"cwd"`
				Model string          `json:"model"`
				Input json.RawMessage `json:"input"`
			} `json:"params"`
		}
		if err := dec.Decode(&message); err != nil {
			return 0
		}
		reply := func(result any) error {
			return enc.Encode(map[string]any{"id": message.ID, "result": result})
		}
		trace, _ := os.OpenFile(os.Getenv("MASS_SMOKE_PEER_TRACE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if trace != nil {
			_, _ = fmt.Fprintln(trace, message.Method, message.Params.Model, message.Params.Cwd)
			_ = trace.Close()
		}
		switch message.Method {
		case "initialize":
			if reply(map[string]any{"userAgent": "smoke-peer", "codexHome": os.Getenv("CODEX_HOME"), "platformFamily": "unix", "platformOs": "linux"}) != nil {
				return 3
			}
		case "initialized":
		case "config/read":
			if reply(testpeer.CodexConfigReadResult()) != nil {
				return 3
			}
		case "thread/start":
			if message.Params.Model != "smoke-fixture" || filepath.Base(message.Params.Cwd) != "work" {
				return 4
			}
			thread = map[string]any{
				"id": "smoke-session", "sessionId": "smoke-session", "turns": []any{},
				"cliVersion": "1.0.0", "createdAt": 1, "updatedAt": 1, "cwd": message.Params.Cwd,
				"modelProvider": "controlled", "source": "appServer", "status": map[string]string{"type": "idle"},
				"ephemeral": false, "preview": "", "projectId": nil,
			}
			if reply(map[string]any{
				"thread": thread, "cwd": message.Params.Cwd, "model": message.Params.Model, "modelProvider": "controlled",
				"sandbox": map[string]string{"type": "workspaceWrite"}, "approvalPolicy": "on-request", "approvalsReviewer": "user",
			}) != nil {
				return 3
			}
		case "thread/read":
			if reply(map[string]any{"thread": thread}) != nil {
				return 3
			}
		case "turn/start":
			if !strings.Contains(string(message.Params.Input), "Reply with exactly MASS_SMOKE_OK. Do not use any tools.") {
				return 4
			}
			if args[0] == "disconnected" {
				return 7
			}
			if reply(map[string]any{"turn": smokeTurn("inProgress")}) != nil || sendSmokeTurn(enc) != nil {
				return 3
			}
		case "thread/unsubscribe":
			if reply(map[string]string{"status": "unsubscribed"}) != nil {
				return 3
			}
			if err := enc.Encode(map[string]any{
				"method": "thread/closed", "params": map[string]string{"threadId": "smoke-session"},
			}); err != nil {
				return 3
			}
		default:
			return 4
		}
	}
}

func smokeTurn(status string) map[string]any {
	return map[string]any{"id": "smoke-turn", "status": status, "items": []any{}}
}

func sendSmokeTurn(enc *json.Encoder) error {
	active := map[string]any{"threadId": "smoke-session", "status": map[string]any{"type": "active", "activeFlags": []string{}}}
	idle := map[string]any{"threadId": "smoke-session", "status": map[string]string{"type": "idle"}}
	started := map[string]any{"threadId": "smoke-session", "turn": smokeTurn("inProgress")}
	item := map[string]any{
		"threadId": "smoke-session", "turnId": "smoke-turn", "completedAtMs": time.Now().UnixMilli(),
		"item": map[string]string{"type": "agentMessage", "id": "smoke-answer", "text": "MASS_SMOKE_OK"},
	}
	completed := map[string]any{"threadId": "smoke-session", "turn": smokeTurn("completed")}
	for _, event := range []struct {
		method string
		params map[string]any
	}{
		{"thread/status/changed", active},
		{"turn/started", started},
		{"item/completed", item},
		{"thread/status/changed", idle},
		{"turn/completed", completed},
	} {
		if err := enc.Encode(map[string]any{"method": event.method, "params": event.params}); err != nil {
			return err
		}
	}
	return nil
}

func TestSmokeMissingInputsNeverExecutes(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(key, "")
	}
	peer := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, os.WriteFile(peer, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 3\nprintf '%s\\n' 'codex-cli 1.0.0'\n"), 0o700))
	result := massdsmoke.Run(t.Context(), massdsmoke.Options{Candidate: peer, Provider: "codex", CLI: peer, Timeout: 5 * time.Second}, false)
	require.Equal(t, "not_executed", result.Status)
	require.Equal(t, []string{"explicit model required", "operator-provided provider authentication required"}, result.Blockers)
	require.Equal(t, "not_executed", result.Stages["daemon"].Status)
	require.True(t, result.WorkspaceRemoved)
}
