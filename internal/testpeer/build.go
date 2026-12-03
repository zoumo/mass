// Package testpeer builds MASS's test-only strict offline protocol peer.
package testpeer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// SDKVersion pins the SDK revision verified by the protocol probe.
const SDKVersion = "v0.2.1-0.20261203163935-d54ebc39913e"

// Build binds a provider to MASS's owned strict scenario peer. The scenario is
// an explicit test-launch environment input, never a default or a real-agent
// fallback.
func Build(ctx context.Context, dir, provider string) (string, error) {
	if source := SharedBinary("mass-integration/mass-testpeer-codex"); source != "" {
		return Link(dir, provider, source)
	}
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
	if err := InstallBinary(executable, tool); err != nil {
		return "", fmt.Errorf("link MASS protocol peer: %w", err)
	}
	return writeLauncher(dir, provider, tool)
}

// SharedBinary returns the prebuilt fixture path when the offline jobs supply one.
func SharedBinary(name string) string {
	if dir := os.Getenv("MASS_OFFLINE_FIXTURES"); dir != "" {
		return filepath.Join(dir, name)
	}
	return ""
}

// InstallBinary gives a case its own executable path for process cleanup checks.
func InstallBinary(source, destination string) error {
	if err := os.Link(source, destination); !errors.Is(err, syscall.EXDEV) {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	closeErr := output.Close()
	if err = errors.Join(err, closeErr); err != nil {
		_ = os.Remove(destination)
	}
	return err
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
