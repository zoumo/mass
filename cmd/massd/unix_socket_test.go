//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	massctl "github.com/zoumo/mass/cmd/massctl/subcommand"
)

func TestUnixSocketDaemonAndCLI(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")
	t.Setenv("MASS_TOKEN", "daemon-fixture-token")
	base, err := filepath.EvalSymlinks("/tmp")
	require.NoError(t, err)
	t.Setenv("GOTMPDIR", base)
	state, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", state)
	t.Setenv("PATH", state)
	require.NoError(t, os.Chmod(dir, 0o700))
	socket := filepath.Join(dir, "massd.sock")
	tokenFile := filepath.Join(state, "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(os.Getenv("MASS_TOKEN")), 0o600))
	config := filepath.Join(state, "massd.yaml")
	require.NoError(t, os.WriteFile(config, []byte("socket: "+socket+"\n"), 0o600))
	data := filepath.Join(state, "data")

	command := newCommand()
	command.SetArgs([]string{"--config", config, "--data", data})
	require.ErrorContains(t, command.ExecuteContext(t.Context()), "socket_token_required")
	_, err = os.Stat(data)
	require.ErrorIs(t, err, os.ErrNotExist)
	command = newCommand()
	command.SetArgs([]string{"--config", config, "--data", data, "--token-file", tokenFile, "--listen", "127.0.0.1:0"})
	require.ErrorContains(t, command.ExecuteContext(t.Context()), "socket_listen_conflict")

	ctx, stop := context.WithCancel(t.Context())
	command = newCommand()
	command.SetArgs([]string{"--config", config, "--data", data, "--token-file", tokenFile})
	done := make(chan error, 1)
	go func() { done <- command.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Error("massd did not shut down")
		}
		_, err := os.Lstat(socket)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	args := []string{"--socket", socket, "--url", "ws://mass.invalid", "--timeout", "250ms", "-o", "json", "runtime", "list"}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var output, stderr bytes.Buffer
		require.Zero(collect, massctl.Run(t.Context(), args, nil, &output, &stderr), stderr.String())
		require.JSONEq(collect, `{"items":[]}`, output.String())
	}, 10*time.Second, 50*time.Millisecond)
	t.Setenv("MASS_TOKEN", "wrong-token")
	require.Equal(t, 1, massctl.Run(t.Context(), args, nil, io.Discard, io.Discard))
}
