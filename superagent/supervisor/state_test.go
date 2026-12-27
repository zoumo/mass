package supervisor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/childproc"
)

func TestInitialDeploymentRetriesInterruptedStatePublish(t *testing.T) {
	dir := initialStateTestDir(t)
	lock, err := childproc.LockFile(filepath.Join(dir, lockFile))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	temp, err := reserveInitialStateTemp(dir, lock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = temp.Close() })
	_, err = temp.WriteString(`{"deploymentId":`)
	require.NoError(t, err)
	require.NoError(t, temp.Close())
	require.NoError(t, lock.Close())
	require.NoFileExists(t, filepath.Join(dir, stateFile))

	state, reopened, err := openState(dir, true, nil, false, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NotEmpty(t, state.DeploymentID)
	require.False(t, state.Running)
	require.True(t, state.CoreBootstrapPending)
	require.NoFileExists(t, temp.Name())
	require.NoError(t, reopened.Close())

	saved, reopened, err := openState(dir, true, nil, false, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.Equal(t, state, saved, "restart must retain the published pending intent")
}

func TestInitialDeploymentRefusesUnownedStateTemp(t *testing.T) {
	for _, variant := range []string{"legacy", "different-reservation", "matching-symlink", "matching-hardlink"} {
		t.Run(variant, func(t *testing.T) {
			dir := initialStateTestDir(t)
			lock, err := childproc.LockFile(filepath.Join(dir, lockFile))
			require.NoError(t, err)
			t.Cleanup(func() { _ = lock.Close() })
			reservation, err := reserveInitialStateTemp(dir, lock)
			require.NoError(t, err)
			require.NoError(t, reservation.Close())
			require.NoError(t, os.Remove(reservation.Name()))
			require.NoError(t, lock.Close())

			const content = "unrelated private data"
			var foreign string
			switch variant {
			case "legacy":
				foreign = filepath.Join(dir, ".deployment-1234")
				require.NoError(t, os.WriteFile(foreign, []byte(content), 0o600))
			case "different-reservation":
				foreign = filepath.Join(dir, initialStateTempPrefix+"ABCDEFGHIJKLMNOPQRSTUVWXYZ")
				require.NoError(t, os.WriteFile(foreign, []byte(content), 0o600))
			default:
				foreign = reservation.Name()
				source := filepath.Join(filepath.Dir(dir), "foreign")
				require.NoError(t, os.WriteFile(source, []byte(content), 0o600))
				if variant == "matching-symlink" {
					require.NoError(t, os.Symlink(source, foreign))
				} else {
					require.NoError(t, os.Link(source, foreign))
				}
			}
			before, err := os.Lstat(foreign)
			require.NoError(t, err)
			_, opened, err := openState(dir, true, nil, false, true)
			if opened != nil {
				require.NoError(t, opened.Close())
			}
			require.ErrorContains(t, err, "refusing nonempty unowned deployment directory")
			require.NoFileExists(t, filepath.Join(dir, stateFile))
			after, err := os.Lstat(foreign)
			require.NoError(t, err)
			require.True(t, os.SameFile(before, after))
			data, err := os.ReadFile(foreign)
			require.NoError(t, err)
			require.Equal(t, content, string(data))
		})
	}
}

func TestInitialDeploymentRetriesInterruptedTempReservation(t *testing.T) {
	dir := initialStateTestDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, lockFile), []byte(initialStateTempPrefix+"ABC"), 0o600))

	state, lock, err := openState(dir, true, nil, false, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	require.NotEmpty(t, state.DeploymentID)
	require.False(t, state.Running)
	require.True(t, state.CoreBootstrapPending)
	require.FileExists(t, filepath.Join(dir, stateFile))
}

func initialStateTestDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", root)
	dir := filepath.Join(root, "deployment")
	require.NoError(t, os.Mkdir(dir, 0o700))
	return dir
}
