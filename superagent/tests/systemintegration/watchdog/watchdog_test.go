package watchdog_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/runtime"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/watchdogfixture"
)

// Opt in to a real model turn using the caller's existing Claude authentication.
func TestWatchdogRealClaude(t *testing.T) {
	claude := os.Getenv("SUPERAGENT_WATCHDOG_REAL_CLAUDE")
	if claude == "" {
		t.Skip("set SUPERAGENT_WATCHDOG_REAL_CLAUDE to the real Claude Code executable")
	}
	executable, err := filepath.Abs(claude)
	require.NoError(t, err)
	mass := watchdogfixture.StartDedicatedMASS(t, massd.RuntimeDeclaration{
		Name: "claude", Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": executable}},
	})
	core := watchdogfixture.StartEvidenceCore(t, mass.Endpoint, mass.TokenFile)
	watchdogfixture.SeedReplies(t, core.DB)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	component := watchdogfixture.StartIndependent(t, filepath.Join(root, "watchdog"), core, mass.Endpoint, mass.TokenFile, 0)
	result := component.RunOnce(t, 20*time.Second)
	require.False(t, result.ReleaseUnconfirmed)
	require.Contains(t, []string{"suspected_missed_acceptance", "normal_waiting", "insufficient_evidence"}, result.Reason)
	require.Equal(t, "evt-9", result.EventID)
	t.Logf("real Claude produced %s (%s) for %s", result.Status, result.Reason, result.EventID)
}
