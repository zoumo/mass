//go:build darwin || linux

package massd

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func TestRuntimeDiscoveryProcessFailures(t *testing.T) {
	for _, scenario := range []struct {
		name, reason, output string
		mode                 os.FileMode
		timeout              bool
	}{
		{name: "untrusted first entry", reason: "discovery_untrusted_path", mode: 0o777},
		{name: "malformed version", reason: "discovery_invalid_version", mode: 0o700, output: "not a codex version"},
		{name: "below minimum", reason: "discovery_unsupported_version", mode: 0o700, output: "codex-cli 0.1.0"},
		{name: "timed out", reason: "discovery_timeout", mode: 0o700, timeout: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			opts, path := discoveryProcessFixture(t)
			fallback := t.TempDir()
			t.Setenv("PATH", path+":"+fallback)
			fallbackPID := writeVersionProcess(t, fallback, "codex", "codex-cli 99.0.0", 0o700, false)
			pidPath := writeVersionProcess(t, path, "codex", scenario.output, scenario.mode, scenario.timeout)
			claudePID := writeVersionProcess(t, path, "claude", "99.0.0 (Claude Code)", 0o700, false)
			var log bytes.Buffer
			logger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(logger) })
			instance, err := Start(t.Context(), opts)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
			_, err = instance.service.GetRuntime("codex")
			require.ErrorIs(t, err, store.ErrNotFound)
			_, err = instance.service.GetRuntime("claude")
			require.NoError(t, err)
			require.FileExists(t, claudePID)
			require.NoFileExists(t, fallbackPID)
			require.Contains(t, log.String(), "reason="+scenario.reason)
			require.NotContains(t, log.String(), path)
			if scenario.mode == 0o777 {
				require.NoFileExists(t, pidPath)
			}
			if scenario.timeout {
				requireProbeReaped(t, pidPath)
			}
			writeVersionProcess(t, path, "codex", "codex-cli 99.0.0", 0o700, false)
			require.NoError(t, discoverRuntimes(t.Context(), instance.service, undeclaredDiscoverers(nil)))
			_, err = instance.service.GetRuntime("codex")
			require.NoError(t, err)
			require.NoFileExists(t, fallbackPID)
		})
	}
}

func TestRuntimeDiscoveryCanceledStartupReleasesStore(t *testing.T) {
	opts, path := discoveryProcessFixture(t)
	pidPath := writeVersionProcess(t, path, "codex", "ignored", 0o700, true)
	writeVersionProcess(t, path, "claude", "99.0.0 (Claude Code)", 0o700, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		instance, err := Start(ctx, opts)
		if instance != nil {
			err = instance.Shutdown(context.WithoutCancel(ctx))
		}
		finished <- err
	}()
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidPath)
		return err == nil && len(data) != 0
	}, time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not stop after cancellation")
	}
	requireProbeReaped(t, pidPath)
	opts.ExplicitRuntimesOnly = true
	reopened, err := Start(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Shutdown(context.Background())) })
	for _, name := range []string{"claude", "codex"} {
		_, err := reopened.service.GetRuntime(name)
		require.ErrorIs(t, err, store.ErrNotFound)
	}
}

func discoveryProcessFixture(t *testing.T) (Options, string) {
	t.Helper()
	path := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", path)
	return Options{
		DataDir: t.TempDir(), MetaStore: metastore.Config{Backend: "file"}, Transport: transport.Options{WriteTimeout: time.Second},
	}, path
}

func writeVersionProcess(t *testing.T, path, name, output string, mode os.FileMode, timeout bool) string {
	t.Helper()
	pid := filepath.Join(path, name+".pid")
	body := fmt.Sprintf("printf '%%s\\n' '%s'\n", output)
	if timeout {
		body = "exec /bin/sleep 30\n"
	}
	source := fmt.Sprintf("#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = --version ] || exit 79\nprintf '%%s\\n' \"$$\" > '%s'\n%s", pid, body)
	file := filepath.Join(path, name)
	require.NoError(t, os.WriteFile(file, []byte(source), 0o700))
	require.NoError(t, os.Chmod(file, mode))
	return pid
}

func requireProbeReaped(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	require.Positive(t, pid)
	require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
	require.ErrorIs(t, syscall.Kill(-pid, 0), syscall.ESRCH)
}
