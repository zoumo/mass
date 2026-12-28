package supervisor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
)

func TestLaunchAdmissionAndRecoveryUseSameSlotLock(t *testing.T) {
	const deployment = "fixture-deployment"
	const generation = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

	for _, slot := range []slotKey{{Role: "core"}, {Role: "trigger", ID: "alpha"}, {Role: "watchdog"}} {
		t.Run(slot.Role, func(t *testing.T) {
			for _, first := range []string{"admission", "recovery"} {
				t.Run(first, func(t *testing.T) {
					dir := privateAdmissionDir(t)
					record := componentIntent{Enabled: true, Unsettled: generation}
					state := intent{
						DeploymentID: deployment, Revision: 1, Restarts: map[string]uint64{}, Unsettled: generation, Watchdog: &record,
						Triggers: map[string]triggerIntent{"alpha": {componentIntent: record}},
					}
					require.NoError(t, prepareLaunch(dir, deployment, slot, generation))
					require.NoError(t, saveState(dir, state))
					name, path := slot.paths(dir)
					require.True(t, safeSlotLock(dir, path))

					if first == "recovery" {
						require.True(t, recoverLaunch(dir, deployment, slot, generation))
						require.True(t, recoverLaunch(dir, deployment, slot, generation), "a crash during intent update must not lose revocation")
					}
					lock, err := childproc.LockFile(path)
					require.NoError(t, err)
					t.Cleanup(func() { _ = lock.Close() })
					require.True(t, safeSlotLock(dir, path))
					contender, err := childproc.LockFile(path)
					if contender != nil {
						require.NoError(t, contender.Close())
					}
					require.ErrorIs(t, err, childproc.ErrLockHeld)
					require.False(t, recoverLaunch(dir, deployment, slot, generation))
					_, err = admitLaunch(dir, name, slot, generation, os.Getpid())
					if first == "admission" {
						require.NoError(t, err)
					} else {
						require.ErrorContains(t, err, "no pending admission", "the late child must lose even while old intent is still on disk")
					}
					require.NoError(t, lock.Close())
					if first == "admission" {
						require.False(t, recoverLaunch(dir, deployment, slot, generation), "released lock alone cannot retire an admitted generation")
					} else {
						require.True(t, recoverLaunch(dir, deployment, slot, generation), "revocation becomes recoverable again when lock contention ends")
					}
				})
			}
		})
	}
}

func TestLaunchRecoveryRejectsMissingDamagedOrMismatchedProof(t *testing.T) {
	const deployment = "fixture-deployment"
	const generation = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	slot := slotKey{Role: "core"}
	dir := privateAdmissionDir(t)
	name, path := slot.paths(dir)
	require.False(t, recoverLaunch(dir, deployment, slot, generation))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(`{"phase":"prepared"}`), 0o600))
	require.False(t, recoverLaunch(dir, deployment, slot, generation))
	require.NoError(t, prepareLaunch(dir, "old-deployment", slot, generation))
	require.False(t, recoverLaunch(dir, deployment, slot, generation))
	require.NoFileExists(t, path)
	require.NoError(t, saveJSON(dir, name, launchProof{Generation: generation, PID: os.Getpid()}))
	require.False(t, recoverLaunch(dir, deployment, slot, generation), "a live PID does not satisfy a legacy receipt")
}

func privateAdmissionDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o700))
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	return dir
}
