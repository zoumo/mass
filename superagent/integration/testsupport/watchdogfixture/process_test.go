package watchdogfixture

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProcessReportsExitBeforeReadiness(t *testing.T) {
	process := StartProcess(t, exec.CommandContext(t.Context(), "/bin/sh", "-c",
		"printf 'startup fragment\\n'; printf 'startup diagnostic\\n' >&2; exit 17"))

	err := process.WaitReady(5*time.Second, time.Millisecond, func() bool { return false })
	require.ErrorContains(t, err, "exited before readiness")
	require.ErrorContains(t, err, "exit status 17")
	require.ErrorContains(t, err, "stdout (last 8 KiB):\nstartup fragment")
	require.ErrorContains(t, err, "stderr (last 8 KiB):\nstartup diagnostic")
	t.Log(err)
}

func TestProcessReportsReadinessAndShutdownTimeouts(t *testing.T) {
	process := StartProcess(t, exec.CommandContext(t.Context(), "/bin/sh", "-c",
		"trap '' TERM; printf 'shutdown diagnostic\\n' >&2; printf 'waiting\\n'; exec /bin/sleep 60"))
	require.NoError(t, process.WaitReady(5*time.Second, time.Millisecond, func() bool {
		output, _ := os.ReadFile(process.StdoutPath)
		return strings.TrimSpace(string(output)) == "waiting"
	}))

	startupErr := process.WaitReady(time.Millisecond, time.Millisecond, func() bool { return false })
	require.ErrorContains(t, startupErr, "startup timed out")
	require.ErrorContains(t, startupErr, "stdout (last 8 KiB):\nwaiting")
	require.ErrorContains(t, startupErr, "stderr (last 8 KiB):\nshutdown diagnostic")
	t.Log(startupErr)

	shutdownErr := process.stop(t, time.Millisecond, 5*time.Second)
	require.ErrorIs(t, shutdownErr, errFixtureWait)
	require.ErrorContains(t, shutdownErr, "waiting for SIGTERM")
	require.ErrorContains(t, shutdownErr, "wait after SIGKILL: signal: killed")
	require.ErrorContains(t, shutdownErr, "stdout (last 8 KiB):\nwaiting")
	require.ErrorContains(t, shutdownErr, "stderr (last 8 KiB):\nshutdown diagnostic")
	t.Log(shutdownErr)
}
