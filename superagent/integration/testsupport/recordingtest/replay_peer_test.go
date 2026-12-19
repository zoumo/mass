package recordingtest

import (
	"context"
	"debug/buildinfo"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestReplayPeerRecordsAndExports(t *testing.T) {
	h := newHarness(t)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	plan := filepath.Join(root, "plan.json")
	session := filepath.Join(root, "session")
	const nativeVersion = "0.1.0"
	writeJSON(t, plan, map[string]any{
		"version": 1, "agentType": "codex", "caseId": "mass-test-record-peer",
		"driverProfile": "consumer", "project": project, "cliVersion": nativeVersion,
	})
	h.prepare(replay.PrepareOptions{FixtureDir: session, Plan: plan}, "record", project)

	native := filepath.Join(root, "native-codex")
	require.NoError(t, os.WriteFile(native, []byte(`#!/bin/sh
read -r request || exit 1
printf '%s\n' '{"id":1,"result":{}}'
cat >/dev/null
`), 0o700))
	launcher := h.recordLauncher(filepath.Join(root, "record-codex"), session, native)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, launcher, "app-server", "--listen", "stdio://")
	cmd.Stdin = strings.NewReader("{\"id\":1,\"method\":\"synthetic\"}\n")
	out, err := cmd.Output()
	require.NoError(t, err)
	require.JSONEq(t, `{"id":1,"result":{}}`, string(out))
	h.verifyRecordingSession(session, nativeVersion)

	output := filepath.Join(root, "material")
	h.export(session, output)
	fixture, err := replay.Open(session)
	require.NoError(t, err)
	require.NotNil(t, fixture.Current)
	require.Equal(t, fixture.Current.RecordingSHA256, hashFile(t, filepath.Join(output, "raw", "raw.jsonl")))
	module := linkedSDKModule(t)
	require.Equal(t, h.sdkVersion, fixture.Tool.Version)
	require.Equal(t, module.Version, fixture.Tool.Version)
	require.Equal(t, module.Sum, fixture.Tool.ModuleSum)
	require.Empty(t, fixture.Tool.ModuleRevision)
	require.Empty(t, fixture.Tool.ModuleTime)
}

func linkedSDKModule(t *testing.T) *debug.Module {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	info, err := buildinfo.ReadFile(executable)
	require.NoError(t, err)
	for _, module := range info.Deps {
		if module.Path == testpeer.SDKModulePath {
			require.Nil(t, module.Replace)
			return module
		}
	}
	t.Fatal("test binary does not link the Agent SDK")
	return nil
}
