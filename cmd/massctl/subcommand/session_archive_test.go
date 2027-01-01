package subcommand_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/cmd/massctl/subcommand"
)

func TestSessionArchiveHumanOutput(t *testing.T) {
	endpoint := newRPCService(t, "", func(call *rpcTestCall) {
		// The running state remains visible alongside the archive flag.
		call.respond(json.RawMessage(`{"metadata":{"name":"demo","namespace":"one"},"spec":{"runtimeRef":{"name":"agent"},"archived":true},"status":{"agent":{"runtimeRef":{"name":"agent"},"sessionId":"native"},"state":"running"}}`))
	})
	var stdout, stderr bytes.Buffer
	code := subcommand.Run(t.Context(), []string{"--url", endpoint, "session", "archive", "native"}, nil, &stdout, &stderr)
	require.Equal(t, 0, code, stderr.String())
	lines := strings.Split(stdout.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	require.Equal(t, []string{"NAME", "NAMESPACE", "ID", "RUNTIME/TYPE", "STATE", "ARCHIVED"}, strings.Fields(lines[0]))
	require.Equal(t, []string{"demo", "one", "native", "agent", "running", "true"}, strings.Fields(lines[1]))
}
