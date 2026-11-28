// Package testpeer builds MASS's test-only strict offline protocol peer.
package testpeer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// SDKVersion pins the SDK revision verified by the protocol probe.
const SDKVersion = "v0.1.1-0.20261125192924-ce14f6d74053"

// Build binds a provider to MASS's owned strict scenario peer. The scenario is
// an explicit test-launch environment input, never a default or a real-agent
// fallback.
func Build(ctx context.Context, dir, provider string) (string, error) {
	if provider != "codex" && provider != "claude" {
		return "", fmt.Errorf("unsupported test provider %q", provider)
	}
	tool := filepath.Join(dir, "mass-testpeer-"+provider)
	cmd := exec.CommandContext(ctx, "go", "build", "-o", tool, "github.com/zoumo/mass/internal/testpeer/cmd/testpeer")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build MASS protocol peer: %w\n%s", err, out)
	}
	return writeLauncher(dir, provider, tool)
}

// Link binds a provider to an existing protocol peer binary. The caller owns
// both directories. The linked executable keeps each suite's process path local.
func Link(dir, provider, executable string) (string, error) {
	if provider != "codex" && provider != "claude" {
		return "", fmt.Errorf("unsupported test provider %q", provider)
	}
	tool := filepath.Join(dir, "mass-testpeer-"+provider)
	if err := os.Link(executable, tool); err != nil {
		return "", fmt.Errorf("link MASS protocol peer: %w", err)
	}
	return writeLauncher(dir, provider, tool)
}

func writeLauncher(dir, provider, tool string) (string, error) {
	quote := "'" + strings.ReplaceAll(tool, "'", "'\"'\"'") + "'"
	path := filepath.Join(dir, "mock-"+provider)
	script := "#!/bin/sh\nexec " + quote + " --provider " + provider + " --scenario \"${" + strings.ToUpper(provider) + "_MOCK_SCENARIO:?explicit synthetic scenario required}\" -- \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return "", err
	}
	return path, nil
}
