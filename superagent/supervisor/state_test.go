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

func TestInvalidDeploymentIntentDoesNotCreateLock(t *testing.T) {
	for _, test := range []struct {
		name, content string
		mode          os.FileMode
	}{
		{"malformed", `{"deploymentId":`, 0o600},
		{"missing-fields", `{"deploymentId":"fixture"}`, 0o600},
		{"invalid-bootstrap", `{"deploymentId":"fixture","revision":1,"restarts":{},"coreBootstrapPending":true,"running":true}`, 0o600},
		{"invalid-mode", `{"deploymentId":"fixture","revision":1,"restarts":{}}`, 0o644},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := initialStateTestDir(t)
			path := filepath.Join(dir, stateFile)
			require.NoError(t, os.WriteFile(path, []byte(test.content), 0o600))
			require.NoError(t, os.Chmod(path, test.mode))
			before, err := os.Lstat(path)
			require.NoError(t, err)
			for _, create := range []bool{true, false} {
				_, lock, err := openState(dir, create, nil, false, false)
				if lock != nil {
					require.NoError(t, lock.Close())
				}
				require.ErrorContains(t, err, "invalid deployment intent")
				require.NoFileExists(t, filepath.Join(dir, lockFile))
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Len(t, entries, 1)
				after, err := os.Lstat(path)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after))
				require.Equal(t, before.Mode(), after.Mode())
				require.Equal(t, before.ModTime(), after.ModTime())
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, test.content, string(data))
			}
		})
	}
}

func TestConcurrentInitialDeploymentRetainsOneIntent(t *testing.T) {
	dir := initialStateTestDir(t)
	type attempt struct {
		state intent
		lock  *os.File
		err   error
	}
	start, results := make(chan struct{}), make(chan attempt, 2)
	for range 2 {
		go func() {
			<-start
			state, lock, err := openState(dir, true, nil, false, false)
			results <- attempt{state, lock, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	for _, result := range []attempt{first, second} {
		if result.lock != nil {
			t.Cleanup(func() { _ = result.lock.Close() })
		}
	}
	if first.err != nil {
		first, second = second, first
	}
	require.NoError(t, first.err)
	require.ErrorIs(t, second.err, childproc.ErrLockHeld)
	require.NotEmpty(t, first.state.DeploymentID)
	require.NoError(t, first.lock.Close())
	saved, lock, err := openState(dir, true, nil, false, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	require.Equal(t, first.state, saved)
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
