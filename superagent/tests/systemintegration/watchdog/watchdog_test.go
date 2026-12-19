package watchdog_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/watchdogfixture"
)

// Opt in to a real model turn using the caller's existing Claude authentication.
func TestWatchdogRealClaude(t *testing.T) {
	claude := os.Getenv("SUPERAGENT_WATCHDOG_REAL_CLAUDE")
	if claude == "" {
		t.Skip("set SUPERAGENT_WATCHDOG_REAL_CLAUDE to the real Claude Code executable")
	}
	binary := watchdogfixture.BuildSuperagent(t)
	peerDir := t.TempDir()
	executable, err := filepath.Abs(claude)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(executable, filepath.Join(peerDir, "claude")))
	t.Setenv("PATH", peerDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	endpoint, token, db := watchdogfixture.StartCore(t, false)
	watchdogfixture.SeedReplies(t, db)
	result := watchdogfixture.RunCLI(t, binary, endpoint, token)
	require.False(t, result.ReleaseUnconfirmed)
	require.Contains(t, []string{"suspected_missed_acceptance", "normal_waiting", "insufficient_evidence"}, result.Reason)
	require.Equal(t, "evt-9", result.EventID)
	t.Logf("real Claude produced %s (%s) for %s", result.Status, result.Reason, result.EventID)
}
