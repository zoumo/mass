package watchdog_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/watchdogfixture"
)

// Opt in to a real model turn using the caller's existing Codex authentication.
func TestWatchdogRealCodex(t *testing.T) {
	codex := os.Getenv("SUPERAGENT_WATCHDOG_REAL_CODEX")
	if codex == "" {
		t.Skip("set SUPERAGENT_WATCHDOG_REAL_CODEX to the real Codex executable")
	}
	binary := watchdogfixture.BuildSuperagent(t)
	endpoint, db := watchdogfixture.StartCore(t)
	watchdogfixture.SeedReports(t, db)
	result := watchdogfixture.RunCLI(t, binary, endpoint, codex)
	require.False(t, result.ReleaseUnconfirmed)
	require.Contains(t, []string{"suspected_missed_acceptance", "normal_waiting", "insufficient_evidence"}, result.Reason)
	require.Equal(t, "evt-9", result.EventID)
	t.Logf("real Codex produced %s (%s) for %s", result.Status, result.Reason, result.ReportID)
}
