package subcommand_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/cmd/massctl/subcommand"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestSessionImportCLIPrintsOfflineSnapshotWithoutLocalPathAccessOrFollowup(t *testing.T) {
	var calls atomic.Int32
	endpoint := newRPCService(t, "", func(call *rpcTestCall) {
		calls.Add(1)
		assert.Equal(t, "session/import", call.Method)
		assert.JSONEq(t, `{"metadata":{"namespace":"demo","name":"imported"},"spec":{"runtimeRef":{"name":"agent"},"cwd":"/agent/does-not-exist-locally"},"sessionId":"a/b%2F"}`, string(call.Params))
		call.respond(json.RawMessage(`{"metadata":{"namespace":"demo","name":"imported"},"spec":{"runtimeRef":{"name":"agent"},"cwd":"/agent/does-not-exist-locally"},"status":{"agent":{"runtimeRef":{"name":"agent"},"sessionId":"a/b%2F"},"state":"offline"}}`))
	})
	for _, output := range [][]string{nil, {"-o", "json"}} {
		var out, stderr bytes.Buffer
		args := append([]string{"--url", endpoint}, output...)
		args = append(args, "session", "import", "imported", "-n", "demo", "--runtime", "agent", "--cwd", "/agent/does-not-exist-locally", "--session-id", "a/b%2F")
		assert.Equal(t, 0, subcommand.Run(t.Context(), args, strings.NewReader(""), &out, &stderr), stderr.String())
		require.Contains(t, out.String(), "offline")
		require.Contains(t, out.String(), "a/b%2F")
		require.NotContains(t, out.String(), `"loadId"`)
		require.NotContains(t, out.String(), `"historyLoad"`)
		assert.Empty(t, stderr.String())
	}
	assert.Equal(t, int32(2), calls.Load())
}

func TestImportCLIInvalidFlagsNeverDispatch(t *testing.T) {
	var dispatched atomic.Int32
	endpoint := newRPCService(t, "", func(*rpcTestCall) { dispatched.Add(1) })
	valid := []string{"session", "import", "imported", "-n", "demo", "--runtime", "agent", "--cwd", "/remote", "--session-id", "native"}
	for _, extra := range [][]string{{"--system-prompt", "x"}, {"--additional-dir", "/x"}, {"--wait"}, {"--session-id", "other"}} {
		var out, stderr bytes.Buffer
		args := append([]string{"--url", endpoint}, valid...)
		args = append(args, extra...)
		assert.Equal(t, 2, subcommand.Run(t.Context(), args, strings.NewReader(""), &out, &stderr), stderr.String())
	}
	for _, args := range [][]string{
		{"session", "import", "imported"},
		{"session", "import", "imported", "-n", "demo", "--runtime", "agent", "--cwd", "/remote", "--session-id", ""},
		{"session", "import", "imported", "-n", "demo", "--runtime", "agent", "--cwd", "/remote", "--session-id", ".."},
		{"session", "load", "imported", "-n", "demo", "--runtime", "agent", "--cwd", "/remote", "--session-id", "native"},
		{"session", "cancel-load", "task"},
		{"session", "cancel-load", "task", "--load-id", ""},
	} {
		var out, stderr bytes.Buffer
		assert.Equal(t, 2, subcommand.Run(t.Context(), append([]string{"--url", endpoint}, args...), strings.NewReader(""), &out, &stderr), stderr.String())
	}
	assert.Zero(t, dispatched.Load())
}

func TestImportCLIUnconfirmedResponseNeverRetriesOrImplicitlyResumes(t *testing.T) {
	for _, mode := range []string{"timeout", "interrupt", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				calls.Add(1)
				assert.Equal(t, "session/import", call.Method)
				switch mode {
				case "uncertain":
					call.fail(runtime.OperationError{Code: "outcome_unknown", Reason: "import_unconfirmed", Message: "Inspect status"})
				case "interrupt":
					cancel()
				}
			})
			var out, stderr bytes.Buffer
			args := []string{"--url", endpoint, "-o", "json", "--timeout", "100ms", "session", "import", "imported", "-n", "demo", "--runtime", "agent", "--cwd", "/remote", "--session-id", "native"}
			exit := subcommand.Run(ctx, args, strings.NewReader(""), &out, &stderr)
			if mode == "interrupt" {
				assert.Equal(t, 130, exit, stderr.String())
			} else {
				assert.Equal(t, 1, exit, stderr.String())
			}
			assert.Empty(t, out.String())
			var got map[string]any
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &got))
			assert.Equal(t, "outcome_unknown", got["code"])
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}
