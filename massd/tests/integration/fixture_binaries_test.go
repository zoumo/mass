package integration_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/testpeer"
)

const parentFixtureDirEnv = "MASS_INTEGRATION_PARENT_FIXTURES"

// TestMain owns the executable cache. Cases own their processes and data.
var fixtureBuilds sync.Map // target -> func() (string, error)

func integrationBinary(ctx context.Context, name, target string) (string, error) {
	path := filepath.Join(root, name)
	parent := os.Getenv(parentFixtureDirEnv)
	if parent == "" {
		parent = testpeer.SharedBinary("mass-integration")
	}
	if parent != "" {
		if err := testpeer.InstallBinary(filepath.Join(parent, name), path); err != nil {
			return "", fmt.Errorf("install %s into suite: %w", name, err)
		}
		return path, nil
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", path, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", target, err, out)
	}
	fmt.Printf("built integration binary %s\n", target)
	return path, nil
}

func fixtureBinary(t *testing.T, name string) string {
	t.Helper()
	build, _ := fixtureBuilds.LoadOrStore(name, sync.OnceValues(func() (string, error) {
		if err := os.MkdirAll(filepath.Join(root, "fixtures"), 0o700); err != nil {
			return "", err
		}
		return integrationBinary(ctx(t), filepath.Join("fixtures", name), "./testdata/"+name)
	}))
	path, err := build.(func() (string, error))()
	require.NoError(t, err)
	return path
}

func linkFixture(t *testing.T, path, name string) {
	t.Helper()
	source := fixtureBinary(t, name)
	err := os.Link(source, path)
	if os.IsExist(err) {
		// A repeated case can reuse its fixed path within the suite root.
		original, sourceErr := os.Stat(source)
		existing, pathErr := os.Stat(path)
		if sourceErr == nil && pathErr == nil && os.SameFile(original, existing) {
			return
		}
	}
	require.NoError(t, err)
}
