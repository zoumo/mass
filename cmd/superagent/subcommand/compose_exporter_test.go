package subcommand

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

const exporterTestTarget = "multica: {workspace: fixture-workspace, project: Sample Project}"

func TestComposeExporterConfig(t *testing.T) {
	const coreSection = "core: {}\n"
	omitted, err := decodeComposeConfig(strings.NewReader(coreSection))
	require.NoError(t, err)
	require.Nil(t, omitted.exporter)

	enabled, err := decodeComposeConfig(strings.NewReader(coreSection + "exporter: {" + exporterTestTarget + "}\n"))
	require.NoError(t, err)
	require.Empty(t, enabled.exporter.StateFile)
	require.Equal(t, "multica", enabled.exporter.Multica.Binary)
	require.Equal(t, "1m", enabled.exporter.Interval)
	require.Equal(t, 50, enabled.exporter.PageSize)
	require.Empty(t, enabled.exporter.CoreEndpoint)
	require.Empty(t, enabled.exporter.OperatorTokenFile)

	workspaceOnly, err := decodeComposeConfig(strings.NewReader(coreSection + "exporter: {multica: {workspace: fixture-workspace}}\n"))
	require.NoError(t, err)
	require.Equal(t, "fixture-workspace", workspaceOnly.exporter.Multica.Workspace)
	require.Empty(t, workspaceOnly.exporter.Multica.Project)

	const private = "PRIVATE-FIXTURE-CONFIG-VALUE"
	for _, tc := range []struct {
		input, failure string
	}{
		{"null", "exporter configuration must be a mapping"},
		{"{}", "multica.workspace is required"},
		{"{multica: null}", "exporter.multica must be a mapping"},
		{"{multica: {workspace: null}}", "non-null values"},
		{"{interval: null}", "must not contain null"},
		{"{interval: " + private + ", " + exporterTestTarget + "}", "interval must be a positive duration"},
		{"{pageSize: 201, " + exporterTestTarget + "}", "pageSize must be between"},
		{"{issueCreatedAtFrom: " + private + ", " + exporterTestTarget + "}", "issueCreatedAtFrom must be RFC 3339"},
		{"{coreEndpoint: " + private + "}", "Compose supplies coreEndpoint"},
		{"{OperatorTokenFile: " + private + "}", "Compose supplies coreEndpoint"},
		{"{coreId: " + private + "}", "unknown or invalid fields"},
		{"{multica: {serverUrl: " + private + "}}", "unknown or invalid fields"},
		{"{multica: {noteSupportVerified: " + private + "}}", "unknown or invalid fields"},
		{"{multica: {workspace: " + private + ", Workspace: duplicate}}", "duplicate key"},
	} {
		_, err := decodeComposeConfig(strings.NewReader(coreSection + "exporter: " + tc.input))
		require.ErrorContains(t, err, tc.failure)
		require.NotContains(t, err.Error(), private)
	}
}

func TestComposeExporterPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stack.yaml")
	source, err := coreserver.LoadComposeConfig(path, strings.NewReader(`dataDir: ./core-state
sessions:
  router: {workspace: ./work}
massd: {endpoint: ws://127.0.0.1:1/jsonrpc, tokenFile: ./external.token}
metricsQuery: {endpoint: http://127.0.0.1:1/, credentialFile: ./metrics.token}
`))
	require.NoError(t, err)
	stack, err := decodeComposeConfig(strings.NewReader(`core: {}
triggers:
  github:
    auth: {tokenFile: ./github.token}
exporter:
  stateFile: ./separate/custom.sqlite
  pageSize: 23
  issueCreatedAtFrom: 2026-01-01T00:00:00Z
  interval: 2s
  multica:
    binary: ./bin/fixture
    workspace: fixture-workspace
    project: Sample Project
    profile: fixture-profile
    noteSupportVerified: true
`))
	require.NoError(t, err)
	triggers, err := prepareComposeTriggers(path, stack.triggers, source)
	require.NoError(t, err)
	require.Len(t, triggers, 1)
	require.NoError(t, prepareComposeExporter(stack.exporter, path, source, triggers))
	require.Equal(t, filepath.Join(dir, "separate", "custom.sqlite"), stack.exporter.StateFile)
	require.Equal(t, filepath.Join(dir, "bin", "fixture"), stack.exporter.Multica.Binary)
	require.Equal(t, source.AdminTokenPath(), stack.exporter.OperatorTokenFile)
	require.Equal(t, 23, stack.exporter.PageSize)
	require.Equal(t, "2s", stack.exporter.Interval)
	require.Equal(t, "2026-01-01T00:00:00Z", stack.exporter.IssueCreatedAtFrom)
	require.Equal(t, "fixture-profile", stack.exporter.Multica.Profile)
	require.True(t, stack.exporter.Multica.NoteSupportVerified)

	require.NoError(t, os.Mkdir(source.DataDir, 0o700))
	require.NoError(t, os.Symlink(source.DataDir, filepath.Join(dir, "linked-core")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret"), nil, 0o600))
	require.NoError(t, os.Symlink("secret", filepath.Join(dir, "link.lock")))
	require.NoError(t, os.Link(filepath.Join(dir, "secret"), filepath.Join(dir, "hard-link")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "public"), nil, 0o644))
	require.NoError(t, os.Chmod(filepath.Join(dir, "public"), 0o644))
	for _, tc := range []struct{ path, owner string }{
		{"stack.yaml", "Compose configuration"},
		{"core-state/credentials/admin.token", "core dataDir"},
		{"linked-core/state.sqlite", "core dataDir"},
		{"work/state.sqlite", "core.sessions.router.workspace"},
		{"external.token", "core.massd.tokenFile"},
		{"metrics.token", "core.metricsQuery.credentialFile"},
		{"github.token", "triggers.github.auth.tokenFile"},
		{"trigger-state/" + filepath.Base(triggers[0].binding.DatabasePath) + "-wal", "triggers.github state database"},
		{"link", "private regular files without links"},
		{"hard-link", "private regular files without links"},
		{"public", "private regular files without links"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			config := *stack.exporter
			config.StateFile = tc.path
			require.ErrorContains(t, prepareComposeExporter(&config, path, source, triggers), tc.owner)
		})
	}
}
