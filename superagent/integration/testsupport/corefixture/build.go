// Package corefixture contains the process and protocol fixtures used by Superagent tests.
package corefixture

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/web"
)

const module = "github.com/zoumo/mass/"

var buildDir string

// Run scopes fallback builds to one test binary. Call it from TestMain.
func Run(m *testing.M) {
	dir, err := os.MkdirTemp("", "superagent-build-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	buildDir = dir
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

type artifact struct {
	once sync.Once
	path string
	err  error
}

func (a *artifact) executable(t *testing.T, name, pkg string, flags ...string) string {
	t.Helper()
	if path := testpeer.SharedBinary(name); path != "" {
		return path
	}
	require.NotEmpty(t, buildDir, "call corefixture.Run from TestMain before building fixtures")
	a.once.Do(func() {
		a.path = filepath.Join(buildDir, filepath.Base(name))
		args := []string{"build"}
		if a == &coreGatesBuild {
			args = []string{"run", module + "superagent/tests/testdata/corebuild"}
		}
		args = append(args, "-o", a.path)
		args = append(args, flags...)
		cmd := exec.CommandContext(context.Background(), "go", append(args, module+pkg)...)
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			a.err = fmt.Errorf("build %s: %w\n%s", name, err, out)
		}
	})
	require.NoError(t, a.err)
	return a.path
}

var (
	coreBuild      artifact
	coreGatesBuild artifact
	massdBuild     artifact
	relayBuild     artifact
	claudeBuild    artifact
	lifecycleBuild artifact
)

// BuildCore returns the race-built Core without test gates.
func BuildCore(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("SUPERAGENT_CORE"); path != "" {
		return path
	}
	return coreBuild.executable(t, "superagent", "cmd/superagent", "-race")
}

func PrebuiltCore(t *testing.T) string {
	t.Helper()
	path := os.Getenv("SUPERAGENT_CORE")
	if path == "" {
		path = testpeer.SharedBinary("superagent")
	}
	require.NotEmpty(t, path, "provide a revision-matched SUPERAGENT_CORE or MASS_OFFLINE_FIXTURES")
	path, err := filepath.Abs(path)
	require.NoError(t, err)
	require.FileExists(t, path)
	return path
}

// BuildCoreWithGates returns the race-built Core with test clocks and commit gates.
func BuildCoreWithGates(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("SUPERAGENT_CORE_CLOCK"); path != "" {
		return path
	}
	if web.Assets() != nil {
		return coreGatesBuild.executable(t, "superagent-web", "cmd/superagent", "-tags", "superagentweb")
	}
	return coreGatesBuild.executable(t, "superagent-instrumented", "cmd/superagent")
}

func BuildMASSD(t *testing.T) string {
	t.Helper()
	return massdBuild.executable(t, "massd-race", "cmd/massd", "-race", "-ldflags", "-X main.fixtureV7Methods=enabled")
}

// BuildCodexRelay returns the native CLI relay used by the controlled Codex peer.
func BuildCodexRelay(t *testing.T) string {
	t.Helper()
	return relayBuild.executable(t, "live-config-peer-race", "massd/tests/testdata/integration/live-config-peer", "-race")
}

func BuildNativeLifecyclePeer(t *testing.T) string {
	t.Helper()
	return lifecycleBuild.executable(t, "mass-integration/fixtures/lifecycle-peer", "massd/tests/testdata/integration/lifecycle-peer")
}

// BuildClaudeMCPPeer installs the fake Claude executable at a case-owned path.
func BuildClaudeMCPPeer(t *testing.T, dir string) string {
	t.Helper()
	launcher := filepath.Join(dir, "claude-with-mcp")
	source := claudeBuild.executable(t, "claude-mcp-peer", "superagent/tests/testdata/claude-mcp-peer")
	require.NoError(t, testpeer.InstallBinary(source, launcher))
	return launcher
}
